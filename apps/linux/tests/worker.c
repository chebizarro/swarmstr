/* Test-only control pipe. All gateway traffic goes through the native client. */
#include "private.h"
#include "metiq-node.h"
#include <gio/gunixinputstream.h>
#include <stdio.h>
#include <stdlib.h>

typedef struct {
    GMutex lock;
    gchar *seed, *token;
} MemoryVault;

typedef struct {
    GMainLoop *loop;
    MetiqClient *client;
    MetiqNode *node;
    gint node_calls;
    MetiqSubscription *sub;
    MetiqVault *vault;
    MemoryVault *secrets;
    MetiqProfileStore *profiles;
    GCancellable *capture;
    json_t *capture_ids;
    guint64 capture_generation;
    gchar *closed;
    guint64 first;
    json_t *await_event, *await_close, *history;
    GHashTable *cancellables;
    MetiqChatPreview preview;
    guint inflight;
    gboolean ending;
} Worker;

typedef struct { Worker *worker; json_t *cmd; } Operation;

static const char *error_name(const GError *error)
{
    if (error->domain != METIQ_ERROR) return "cancelled";
    switch ((MetiqError)error->code) {
    case METIQ_ERROR_PROTOCOL: return "protocol";
    case METIQ_ERROR_TRANSPORT: return "transport";
    case METIQ_ERROR_OVERFLOW: return "overflow";
    case METIQ_ERROR_INDETERMINATE: return "indeterminate";
    case METIQ_ERROR_LIMIT: return "read-limit";
    case METIQ_ERROR_CLOSED: return "closed";
    case METIQ_ERROR_SCOPE: return "scope";
    case METIQ_ERROR_AUTH: return error->message;
    case METIQ_ERROR_UNSUPPORTED: return "unsupported";
    case METIQ_ERROR_VAULT: return "vault";
    default: return "client-error";
    }
}

static void emit(const json_t *cmd, json_t *value, const char *error)
{
    g_autoptr(json_t) reply = json_pack("{s:O,s:O,s:s}", "serial", get(cmd, "serial"),
                                       "value", value ? value : json_null(), "error", error ? error : "");
    if (json_dumpf(reply, stdout, JSON_COMPACT) < 0 || putchar('\n') == EOF || fflush(stdout))
        exit(EXIT_FAILURE);
}

static gchar *load(gpointer data, const gchar *profile G_GNUC_UNUSED, const gchar *slot,
                   GCancellable *cancel, GError **error)
{
    MemoryVault *w = data;
    if (cancel && g_cancellable_set_error_if_cancelled(cancel, error)) return NULL;
    g_mutex_lock(&w->lock);
    gchar *s = g_strdup(!strcmp(slot, "seed") ? w->seed : w->token);
    g_mutex_unlock(&w->lock);
    return s;
}

static gboolean store(gpointer data, const gchar *profile G_GNUC_UNUSED, const gchar *slot,
                      const gchar *value, GCancellable *cancel, GError **error)
{
    MemoryVault *w = data;
    if (cancel && g_cancellable_set_error_if_cancelled(cancel, error)) return FALSE;
    g_mutex_lock(&w->lock);
    gchar **where = !strcmp(slot, "seed") ? &w->seed : &w->token;
    wipe_free(*where);
    *where = g_strdup(value);
    g_mutex_unlock(&w->lock);
    return TRUE;
}

static void vault_free(gpointer data)
{
    MemoryVault *vault = data;
    g_mutex_clear(&vault->lock);
    wipe_free(vault->seed);
    wipe_free(vault->token);
    g_free(vault);
}

static void maybe_event(Worker *w)
{
    if (!w->await_event) return;
    g_autoptr(json_t) frame = w->sub ? metiq_subscription_pop(w->sub) : NULL;
    if (frame) {
        if (!g_strcmp0(str(frame, "event"), "chat") && metiq_client_is_current(
                w->client, metiq_subscription_generation(w->sub))) {
            const json_t *payload = get(frame, "payload");
            if (w->preview.terminal && g_strcmp0(w->preview.run, str(payload, "runId")))
                metiq_chat_preview_clear(&w->preview);
            metiq_chat_preview_apply(&w->preview, metiq_subscription_generation(w->sub), payload);
        }
        g_autoptr(json_t) out = json_pack("{s:O,s:s,s:s,s:b}", "frame", frame,
            "text", w->preview.text ? w->preview.text : "",
            "state", w->preview.state ? w->preview.state : "", "terminal", w->preview.terminal);
        emit(w->await_event, out, NULL);
    } else if (w->closed) {
        emit(w->await_event, NULL, w->closed);
    } else {
        return;
    }
    g_clear_pointer(&w->await_event, json_decref);
}

static void available(MetiqSubscription *sub G_GNUC_UNUSED, Worker *w) { maybe_event(w); }

static void closed(MetiqClient *client G_GNUC_UNUSED, guint64 generation G_GNUC_UNUSED,
                   const GError *error, Worker *w)
{
    g_free(w->closed);
    w->closed = g_strdup(error_name(error));
    if (w->await_close) {
        g_autoptr(json_t) state = json_string(w->closed);
        emit(w->await_close, state, NULL);
        g_clear_pointer(&w->await_close, json_decref);
    }
    maybe_event(w);
}

static Operation *operation(Worker *w, json_t *cmd)
{
    Operation *op = g_new(Operation, 1);
    *op = (Operation){w, json_incref(cmd)};
    w->inflight++;
    return op;
}

static void done(Operation *op)
{
    Worker *w = op->worker;
    const char *key = str(op->cmd, "cancelKey");
    if (key) g_hash_table_remove(w->cancellables, key);
    json_decref(op->cmd);
    g_free(op);
    if (--w->inflight == 0 && w->ending) g_main_loop_quit(w->loop);
}

static void opened(GObject *src, GAsyncResult *result, gpointer data)
{
    Operation *op = data;
    MetiqClient *c = METIQ_CLIENT(src);
    g_autoptr(GError) error = NULL;
    gboolean ok = metiq_client_open_finish(c, result, &error);
    if (error) g_printerr("native open: %s\n", error->message);
    if (ok && !op->worker->first) op->worker->first = metiq_client_generation(c);
    const json_t *hello = ok ? metiq_client_hello(c) : NULL;
    /* Return only the assertion fields, not padding/snapshots/credentials. */
    g_autoptr(json_t) out = hello ? json_pack("{s:O,s:O}", "protocol", get(hello, "protocol"),
                                              "auth", get(hello, "auth")) : NULL;
    emit(op->cmd, out, error ? error_name(error) : NULL);
    done(op);
}

static void called(GObject *src, GAsyncResult *result, gpointer data)
{
    Operation *op = data;
    g_autoptr(GError) error = NULL;
    g_autoptr(json_t) frame = metiq_client_call_finish(METIQ_CLIENT(src), result, &error);
    if (frame && json_is_true(get(frame, "ok")) && !g_strcmp0(str(op->cmd, "op"), "history")) {
        json_t *reply = get(frame, "payload");
        g_clear_pointer(&op->worker->history, json_decref);
        op->worker->history = json_deep_copy(reply);
        if (!get(reply, "sessionKey"))
            json_object_set_new(op->worker->history, "sessionKey", json_string(str(op->cmd, "session")));
    }
    emit(op->cmd, frame, error ? error_name(error) : NULL);
    done(op);
}

static void capture_reported(GObject *src, GAsyncResult *result, gpointer data)
{
    Operation *op = data;
    Worker *w = op->worker;
    g_autoptr(GError) error = NULL;
    g_autoptr(json_t) frame = metiq_client_call_finish(METIQ_CLIENT(src), result, &error);
    const json_t *receipt = get(frame, "payload");
    gboolean ok = json_is_true(get(frame, "ok")) && json_is_true(get(receipt, "ok")) &&
        !g_strcmp0(str(receipt, "node_id"), str(w->capture_ids, "node_id")) &&
        !g_strcmp0(str(receipt, "run_id"), str(w->capture_ids, "run_id")) &&
        !g_strcmp0(str(receipt, "status"), "cancelled") && !g_strcmp0(str(receipt, "error"), "cancelled");
    g_clear_pointer(&w->capture_ids, json_decref);
    g_clear_object(&w->capture);
    metiq_client_close(w->client);
    emit(op->cmd, NULL, error ? error_name(error) : ok ? NULL : "invalid cancellation receipt");
    done(op);
}

static void subscribed(GObject *src, GAsyncResult *result, gpointer data)
{
    Operation *op = data;
    Worker *w = op->worker;
    g_autoptr(GError) error = NULL;
    g_clear_object(&w->sub);
    w->sub = metiq_client_subscribe_finish(METIQ_CLIENT(src), result, &error);
    if (w->sub) g_signal_connect(w->sub, "available", G_CALLBACK(available), w);
    emit(op->cmd, NULL, error ? error_name(error) : NULL);
    maybe_event(w);
    done(op);
}

static gchar **strings(const json_t *array)
{
    gchar **out = g_new0(gchar *, json_array_size(array) + 1);
    for (size_t i = 0; i < json_array_size(array); i++)
        out[i] = g_strdup(json_string_value(json_array_get(array, i)));
    return out;
}

static gchar *fixture_capture(const json_t *args, const gchar *staging,
    GCancellable *cancel, gpointer data, GError **error)
{
    Worker *w = data;
    g_atomic_int_inc(&w->node_calls);
    if (json_is_true(get(args, "hold"))) {
        GPollFD fd;
        if (!g_cancellable_make_pollfd(cancel, &fd)) {
            g_set_error_literal(error, G_IO_ERROR, G_IO_ERROR_FAILED, "cancel pollfd unavailable");
            return NULL;
        }
        g_poll(&fd, 1, -1);
        g_cancellable_release_fd(cancel);
        g_cancellable_set_error_if_cancelled(cancel, error);
        return NULL;
    }
    return g_file_set_contents(staging, "fixture\0capture", 15, error)
        ? g_strdup("application/octet-stream") : NULL;
}

static gboolean fixture_consent(const gchar *command, gpointer data)
{
    (void)data;
    return !strcmp(command, "fixture.capture");
}

static void node_started(GObject *src, GAsyncResult *result, gpointer data)
{
    Operation *op = data;
    g_autoptr(GError) error = NULL;
    if (!metiq_node_start_finish(METIQ_NODE(src), result, &error)) g_clear_object(&op->worker->node);
    emit(op->cmd, NULL, error ? error_name(error) : NULL);
    done(op);
}

static void node_stopped(GObject *src, GAsyncResult *result, gpointer data)
{
    Operation *op = data;
    g_autoptr(GError) error = NULL;
    metiq_node_quit_finish(METIQ_NODE(src), result, &error);
    g_autoptr(json_t) count = json_integer(g_atomic_int_get(&op->worker->node_calls));
    if (!op->worker->ending) emit(op->cmd, count, error ? error_name(error) : NULL);
    g_clear_object(&op->worker->node);
    done(op);
}

static void command(Worker *w, json_t *cmd)
{
    const char *op = str(cmd, "op");
    if (!g_strcmp0(op, "profileSave") || !g_strcmp0(op, "profileLoad") || !g_strcmp0(op, "profileRemove")) {
        g_autoptr(GError) error = NULL;
        g_autoptr(json_t) row = NULL;
        if (!g_strcmp0(op, "profileSave")) metiq_profile_store_save(w->profiles, get(cmd, "params"), &error);
        else if (!g_strcmp0(op, "profileLoad")) row = metiq_profile_store_load(w->profiles, str(cmd, "id"), &error);
        else metiq_profile_store_remove(w->profiles, str(cmd, "id"), &error);
        emit(cmd, row, !error ? NULL : g_error_matches(error, G_IO_ERROR, G_IO_ERROR_NOT_FOUND)
            ? "profile-not-found" : "profile");
        return;
    }
    if (!g_strcmp0(op, "nodeStart")) {
        MetiqClientOptions opts = {
            .endpoint = str(cmd, "endpoint"), .profile = "fixture-node",
            .client_id = "contract-node-c", .version = "test", .platform = "test", .mode = "node",
        };
        const MetiqNodeAdapter adapter = {"fixture", "fixture.capture", fixture_capture};
        const char *allow[] = {"fixture.capture", NULL};
        if (w->node || !str(cmd, "token")) { emit(cmd, NULL, "invalid node start"); return; }
        // Reuse the process-private vault API, not a persistent secret store.
        store(w->secrets, "fixture-node", "device-token", str(cmd, "token"), NULL, NULL);
        g_autoptr(GError) error = NULL;
        w->node = metiq_node_new(&opts, w->vault, str(cmd, "node_id"), &adapter, 1, allow,
            fixture_consent, w, NULL, &error);
        if (!w->node) { emit(cmd, NULL, error_name(error)); return; }
        metiq_node_start_async(w->node, NULL, node_started, operation(w, cmd));
        return;
    }
    if (!g_strcmp0(op, "nodeQuit")) {
        if (!w->node) { emit(cmd, NULL, "node not running"); return; }
        metiq_node_quit_async(w->node, node_stopped, operation(w, cmd));
        return;
    }
    if (!g_strcmp0(op, "dial")) {
        g_clear_object(&w->sub);
        g_clear_pointer(&w->closed, g_free);
        if (!w->client) {
            g_auto(GStrv) scopes = strings(get(cmd, "scopes"));
            MetiqClientOptions opts = {
                .endpoint = str(cmd, "endpoint"), .profile = "conformance-only",
                .client_id = "contract-live-c", .version = "test", .platform = "test", .mode = "cli",
                .role = str(cmd, "role"), .scopes = (const gchar * const *)scopes,
            };
            w->client = metiq_client_new(&opts, w->vault, NULL);
            if (!w->client) { emit(cmd, NULL, "invalid client configuration"); return; }
            g_signal_connect(w->client, "closed", G_CALLBACK(closed), w);
        }
        metiq_client_open_async(w->client, get(cmd, "auth"), NULL, opened, operation(w, cmd));
        return;
    }
    if (!w->client) { emit(cmd, NULL, "not dialed"); return; }
    guint64 gen = metiq_client_generation(w->client);
    if (!g_strcmp0(op, "capture")) {
        const json_t *ids = get(cmd, "params");
        if (w->capture || !str(ids, "node_id") || !str(ids, "run_id")) {
            emit(cmd, NULL, "invalid fixture capture");
            return;
        }
        w->capture = g_cancellable_new();
        w->capture_ids = json_incref((json_t *)ids);
        w->capture_generation = gen;
        emit(cmd, NULL, NULL);
    } else if (!g_strcmp0(op, "quitCapture") && w->capture && !g_cancellable_is_cancelled(w->capture)) {
        /* Synthetic platform adapter: cancellation completes synchronously,
         * then the report uses its own, uncancelled RPC lifetime. */
        g_cancellable_cancel(w->capture);
        metiq_client_report_cancelled_capture_async(w->client, w->capture_generation, str(w->capture_ids, "node_id"),
            str(w->capture_ids, "run_id"), NULL, capture_reported, operation(w, cmd));
    } else if (!g_strcmp0(op, "subscribe")) {
        g_auto(GStrv) events = strings(get(cmd, "events"));
        metiq_client_subscribe_async(w->client, gen, (const gchar * const *)events,
            json_integer_value(get(cmd, "buffer")), NULL, subscribed, operation(w, cmd));
    } else if (!g_strcmp0(op, "call") || !g_strcmp0(op, "stale") || !g_strcmp0(op, "history")) {
        g_autoptr(json_t) params = NULL;
        const char *method = str(cmd, "method");
        if (!g_strcmp0(op, "stale")) { gen = w->first; method = "sessions.list"; }
        else if (!g_strcmp0(op, "history")) {
            method = "chat.history";
            params = metiq_history_params(w->client, str(cmd, "session"), w->history);
        }
        const char *key = str(cmd, "cancelKey");
        GCancellable *cancel = NULL;
        if (key) {
            if (g_hash_table_contains(w->cancellables, key)) {
                emit(cmd, NULL, "duplicate cancellation key");
                return;
            }
            cancel = g_cancellable_new();
            g_hash_table_insert(w->cancellables, g_strdup(key), cancel);
        }
        const json_t *binary = get(cmd, "binary");
        if (json_is_string(binary)) {
            g_autoptr(GBytes) bytes = g_bytes_new(json_string_value(binary), json_string_length(binary));
            metiq_client_upload_node_artifact_async(w->client, gen, get(cmd, "params"), bytes, cancel, called, operation(w, cmd));
        } else metiq_client_call_async(w->client, gen, method, params ? params : get(cmd, "params"),
                                cancel, called, operation(w, cmd));
    } else if (!g_strcmp0(op, "cancel")) {
        const char *key = str(cmd, "key");
        GCancellable *cancel = key ? g_hash_table_lookup(w->cancellables, key) : NULL;
        if (cancel) g_cancellable_cancel(cancel);
        emit(cmd, NULL, cancel ? NULL : "no waiter to cancel");
    } else if (!g_strcmp0(op, "event") && !w->await_event) {
        w->await_event = json_incref(cmd);
        maybe_event(w);
    } else if (!g_strcmp0(op, "closed") && !w->await_close) {
        if (w->closed) {
            g_autoptr(json_t) state = json_string(w->closed);
            emit(cmd, state, NULL);
        } else w->await_close = json_incref(cmd);
    } else if (!g_strcmp0(op, "interrupt")) {
        metiq_chat_preview_interrupt(&w->preview);
        emit(cmd, json_boolean(w->preview.interrupted), NULL);
    } else if (!g_strcmp0(op, "close")) {
        metiq_client_close(w->client);
        metiq_client_close(w->client);
        emit(cmd, NULL, NULL);
    } else {
        emit(cmd, NULL, "unknown or overlapping test command");
    }
}

static void input(GObject *object, GAsyncResult *result, gpointer data)
{
    Worker *w = data;
    GDataInputStream *stream = G_DATA_INPUT_STREAM(object);
    g_autofree gchar *line = g_data_input_stream_read_line_finish(stream, result, NULL, NULL);
    if (!line) {
        w->ending = TRUE;
        if (w->client) metiq_client_close(w->client);
        if (w->node && !w->inflight) {
            g_autoptr(json_t) stop = json_object();
            metiq_node_quit_async(w->node, node_stopped, operation(w, stop));
        }
        if (!w->inflight) g_main_loop_quit(w->loop);
        return;
    }
    g_autoptr(json_t) cmd = json_loads(line, JSON_REJECT_DUPLICATES | JSON_ALLOW_NUL, NULL);
    if (!cmd || !json_is_integer(get(cmd, "serial"))) exit(EXIT_FAILURE);
    command(w, cmd);
    g_data_input_stream_read_line_async(stream, G_PRIORITY_DEFAULT, NULL, input, w);
}

int main(void)
{
    Worker state = {0};
    Worker *w = &state;
    /* Each fixture supplies its own process and synthetic seed; no OS vault. */
    if (!g_getenv("METIQ_FIXTURE_SEED")) return EXIT_FAILURE;
    MemoryVault *vault = g_new0(MemoryVault, 1);
    vault->seed = g_strdup(g_getenv("METIQ_FIXTURE_SEED"));
    g_mutex_init(&vault->lock);
    w->loop = g_main_loop_new(NULL, FALSE);
    w->cancellables = g_hash_table_new_full(g_str_hash, g_str_equal, g_free, g_object_unref);
    w->secrets = vault;
    w->vault = metiq_vault_new(load, store, vault, vault_free);
    w->profiles = metiq_profile_store_new_memory();
    g_autoptr(GInputStream) fd = g_unix_input_stream_new(0, FALSE);
    g_autoptr(GDataInputStream) stream = g_data_input_stream_new(fd);
    g_data_input_stream_read_line_async(stream, G_PRIORITY_DEFAULT, NULL, input, w);
    g_main_loop_run(w->loop);
    g_clear_object(&w->sub);
    if (w->client) g_signal_handlers_disconnect_by_data(w->client, w);
    g_clear_object(&w->client);
    metiq_vault_unref(w->vault);
    metiq_profile_store_free(w->profiles);
    g_clear_object(&w->capture);
    json_decref(w->capture_ids);
    g_main_loop_unref(w->loop);
    g_hash_table_unref(w->cancellables);
    metiq_chat_preview_clear(&w->preview);
    json_decref(w->history);
    json_decref(w->await_event);
    json_decref(w->await_close);
    g_free(w->closed);
    return EXIT_SUCCESS;
}
