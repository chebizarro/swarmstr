#include "metiq-node.h"

G_DEFINE_AUTOPTR_CLEANUP_FUNC(json_t, json_decref)

typedef struct {
    gchar *run, *mime, *digest, *artifact;
    json_t *args;
    GCancellable *cancel;
    GSource *deadline_source;
    gint64 deadline;
    gsize size;
    MetiqNodeCapture capture;
} Invocation;

struct _MetiqNode {
    GObject parent_instance;
    MetiqClient *client;
    MetiqSubscription *sub;
    GMainContext *context;
    GHashTable *adapters, *seen;
    gchar *id;
    guint64 generation;
    MetiqNodeConsent consent;
    gpointer data;
    GDestroyNotify destroy;
    Invocation *active;
    GTask *quit;
    GError *failure;
    gboolean starting, stopping;
};

G_DEFINE_FINAL_TYPE(MetiqNode, metiq_node, G_TYPE_OBJECT)

static const char *str(const json_t *obj, const char *key)
{
    return json_string_value(json_object_get(obj, key));
}

static void invocation_free(Invocation *inv)
{
    if (!inv) return;
    if (inv->deadline_source) {
        g_source_destroy(inv->deadline_source);
        g_source_unref(inv->deadline_source);
    }
    g_object_unref(inv->cancel);
    json_decref(inv->args);
    g_free(inv->run);
    g_free(inv->mime);
    g_free(inv->digest);
    g_free(inv->artifact);
    g_free(inv);
}

static void metiq_node_finalize(GObject *object)
{
    MetiqNode *self = METIQ_NODE(object);
    if (self->client) {
        g_signal_handlers_disconnect_by_data(self->client, self);
        metiq_client_close(self->client);
    }
    g_clear_object(&self->sub);
    g_clear_object(&self->client);
    g_main_context_unref(self->context);
    g_hash_table_unref(self->adapters);
    g_hash_table_unref(self->seen);
    invocation_free(self->active);
    g_clear_error(&self->failure);
    if (self->destroy) self->destroy(self->data);
    g_free(self->id);
    G_OBJECT_CLASS(metiq_node_parent_class)->finalize(object);
}

static void metiq_node_class_init(MetiqNodeClass *klass)
{
    G_OBJECT_CLASS(klass)->finalize = metiq_node_finalize;
}

static void metiq_node_init(MetiqNode *self)
{
    self->context = g_main_context_ref_thread_default();
    self->adapters = g_hash_table_new_full(g_str_hash, g_str_equal, g_free, g_free);
    self->seen = g_hash_table_new_full(g_str_hash, g_str_equal, g_free, NULL);
}

static void closed(MetiqClient *client, guint64 generation, const GError *reason, MetiqNode *self)
{
    (void)client;
    if (generation != self->generation) return;
    if (!self->stopping && !self->failure) self->failure = g_error_copy(reason);
    self->stopping = TRUE;
    if (self->active) g_cancellable_cancel(self->active->cancel);
}

MetiqNode *metiq_node_new(const MetiqClientOptions *options, MetiqVault *vault, const gchar *node_id,
    const MetiqNodeAdapter *adapters, gsize count, const gchar * const *allowlist,
    MetiqNodeConsent consent, gpointer data, GDestroyNotify destroy, GError **error)
{
    g_return_val_if_fail(options && vault && consent && node_id && *node_id && allowlist, NULL);
    g_autoptr(MetiqNode) self = g_object_new(METIQ_TYPE_NODE, NULL);
    g_autoptr(GPtrArray) caps = g_ptr_array_new(), commands = g_ptr_array_new();
    for (gsize i = 0; i < count; i++) {
        const MetiqNodeAdapter *a = &adapters[i];
        if (!a->command || !g_strv_contains(allowlist, a->command)) continue;
        if (!*a->command || !a->capability || !*a->capability || !a->capture ||
            g_hash_table_contains(self->adapters, a->command)) {
            g_set_error_literal(error, METIQ_ERROR, METIQ_ERROR_PROTOCOL, "invalid or duplicate adapter");
            return NULL;
        }
        MetiqNodeCapture *capture = g_new(MetiqNodeCapture, 1);
        *capture = a->capture;
        g_hash_table_insert(self->adapters, g_strdup(a->command), capture);
        if (!g_ptr_array_find_with_equal_func(caps, a->capability, g_str_equal, NULL))
            g_ptr_array_add(caps, (gpointer)a->capability);
        g_ptr_array_add(commands, (gpointer)a->command);
    }
    if (!commands->len) {
        g_set_error_literal(error, METIQ_ERROR, METIQ_ERROR_UNSUPPORTED, "no enabled adapters");
        return NULL;
    }
    g_ptr_array_add(caps, NULL);
    g_ptr_array_add(commands, NULL);
    MetiqClientOptions node = *options;
    node.role = "node";
    node.scopes = NULL;
    node.caps = (const gchar * const *)caps->pdata;
    node.commands = (const gchar * const *)commands->pdata;
    self->client = metiq_client_new(&node, vault, error);
    if (!self->client) return NULL;
    self->id = g_strdup(node_id);
    self->consent = consent;
    self->data = data;
    self->destroy = destroy;
    g_signal_connect(self->client, "closed", G_CALLBACK(closed), self);
    return g_steal_pointer(&self);
}

static gboolean expired(Invocation *inv)
{
    return g_cancellable_is_cancelled(inv->cancel) || g_get_real_time() / 1000 >= inv->deadline;
}

static gboolean deadline(gpointer data)
{
    MetiqNode *self = data;
    g_cancellable_cancel(self->active->cancel);
    return G_SOURCE_REMOVE;
}

static void finish_quit(MetiqNode *self)
{
    if (!self->quit || self->active || self->starting) return;
    g_autoptr(GTask) task = g_steal_pointer(&self->quit);
    metiq_client_close(self->client);
    if (self->failure) g_task_return_error(task, g_error_copy(self->failure));
    else g_task_return_boolean(task, TRUE);
}

typedef struct {
    MetiqNode *node;
    const char *status;
} ResultWait;

static void result_done(GObject *src, GAsyncResult *async, gpointer data)
{
    g_autofree ResultWait *wait = data;
    g_autoptr(MetiqNode) self = wait->node;
    g_autoptr(GError) error = NULL;
    g_autoptr(json_t) frame = metiq_client_call_finish(METIQ_CLIENT(src), async, &error);
    const json_t *receipt = json_object_get(frame, "payload");
    const char *status = wait->status;
    if (!self->failure && (!json_is_true(json_object_get(frame, "ok")) ||
        !json_is_true(json_object_get(receipt, "ok")) ||
        g_strcmp0(self->id, str(receipt, "node_id")) ||
        g_strcmp0(self->active->run, str(receipt, "run_id")) ||
        g_strcmp0(status, str(receipt, "status"))))
        self->failure = error ? g_steal_pointer(&error) : g_error_new_literal(
            METIQ_ERROR, METIQ_ERROR_PROTOCOL, "invalid node result receipt");
    g_clear_pointer(&self->active, invocation_free);
    finish_quit(self);
}

static void report(MetiqNode *self, const char *error)
{
    Invocation *inv = self->active;
    gboolean cancelled = expired(inv);
    const char *status = cancelled ? "cancelled" : error ? "error" : "ok";
    g_autoptr(json_t) params = json_pack("{s:s,s:s,s:s}", "node_id", self->id,
        "run_id", inv->run, "status", status);
    if (cancelled || error) json_object_set_new(params, "error", json_string(cancelled ? "cancelled" : error));
    else if (inv->artifact) json_object_set_new(params, "result", json_pack("{s:s}", "artifact_id", inv->artifact));
    ResultWait *wait = g_new(ResultWait, 1);
    *wait = (ResultWait){g_object_ref(self), status};
    metiq_client_call_async(self->client, self->generation, "node.invoke.result", params,
        NULL, result_done, wait);
}

static void uploaded(GObject *src, GAsyncResult *async, gpointer data)
{
    g_autoptr(MetiqNode) self = data;
    Invocation *inv = self->active;
    g_autoptr(json_t) frame = metiq_client_call_finish(METIQ_CLIENT(src), async, NULL);
    const json_t *receipt = json_object_get(frame, "payload");
    const char *id = str(receipt, "artifact_id");
    if (!json_is_true(json_object_get(frame, "ok")) || !id || !*id ||
        g_strcmp0(str(receipt, "node_id"), self->id) ||
        g_strcmp0(str(receipt, "run_id"), inv->run) ||
        g_strcmp0(str(receipt, "sha256"), inv->digest) ||
        json_integer_value(json_object_get(receipt, "size_bytes")) != (json_int_t)inv->size) report(self, "artifact upload failed");
    else {
        inv->artifact = g_strdup(id);
        report(self, NULL);
    }
}

#define ARTIFACT_LIMIT (512u << 10)

static void capture_thread(GTask *task, gpointer src, gpointer data, GCancellable *cancel)
{
    MetiqNode *self = src;
    Invocation *inv = data;
    if (g_task_return_error_if_cancelled(task)) return;
    g_autoptr(GError) error = NULL;
    g_autofree gchar *tmp = g_dir_make_tmp("metiq-node-XXXXXX", &error);
    if (!tmp) { g_task_return_error(task, g_steal_pointer(&error)); return; }
    g_autoptr(GFile) dir = g_file_new_for_path(tmp);
    g_autoptr(GFile) file = g_file_get_child(dir, "capture");
    g_autofree gchar *path = g_file_get_path(file);
    inv->mime = inv->capture(inv->args, path, cancel, self->data, &error);
    g_autoptr(GBytes) bytes = NULL;
    if (inv->mime && !error) {
        g_autoptr(GFileInputStream) reader = g_file_read(file, cancel, &error);
        if (reader) {
            g_autofree guint8 *buffer = g_malloc(ARTIFACT_LIMIT + 1);
            gsize len = 0;
            if (g_input_stream_read_all(G_INPUT_STREAM(reader), buffer, ARTIFACT_LIMIT + 1, &len, cancel, &error)) {
                if (!len || len > ARTIFACT_LIMIT) error = g_error_new_literal(
                    METIQ_ERROR, METIQ_ERROR_LIMIT, "capture exceeds artifact size");
                else bytes = g_bytes_new_take(g_steal_pointer(&buffer), len);
            }
        }
    }
    g_file_delete(file, NULL, NULL);
    g_file_delete(dir, NULL, NULL);
    if (error) g_task_return_error(task, g_steal_pointer(&error));
    else g_task_return_pointer(task, g_steal_pointer(&bytes), (GDestroyNotify)g_bytes_unref);
}

static void captured(GObject *src, GAsyncResult *async, gpointer data)
{
    (void)data;
    MetiqNode *self = METIQ_NODE(src);
    Invocation *inv = self->active;
    g_autoptr(GError) error = NULL;
    g_autoptr(GBytes) bytes = g_task_propagate_pointer(G_TASK(async), &error);
    if (expired(inv) || error || !bytes) {
        report(self, error ? "capture failed" : NULL);
        return;
    }
    inv->size = g_bytes_get_size(bytes);
    inv->digest = g_compute_checksum_for_bytes(G_CHECKSUM_SHA256, bytes);
    g_autoptr(json_t) params = json_pack("{s:s,s:s,s:s,s:s}", "node_id", self->id,
        "run_id", inv->run, "mime_type", inv->mime, "sha256", inv->digest);
    metiq_client_upload_node_artifact_async(self->client, self->generation, params, bytes,
        inv->cancel, uploaded, g_object_ref(self));
}

static void progressed(GObject *src, GAsyncResult *async, gpointer data)
{
    g_autoptr(MetiqNode) self = data;
    g_autoptr(json_t) frame = metiq_client_call_finish(METIQ_CLIENT(src), async, NULL);
    if (expired(self->active) || !json_is_true(json_object_get(frame, "ok"))) {
        report(self, "progress rejected");
        return;
    }
    g_autoptr(GTask) capture = g_task_new(self, self->active->cancel, captured, NULL);
    g_task_set_task_data(capture, self->active, NULL);
    g_task_run_in_thread(capture, capture_thread);
}

static void busy_reported(GObject *src, GAsyncResult *async, gpointer data)
{
    g_autoptr(MetiqNode) self = data;
    g_autoptr(json_t) frame = metiq_client_call_finish(METIQ_CLIENT(src), async, NULL);
    if (!self->failure && !json_is_true(json_object_get(frame, "ok")))
        self->failure = g_error_new_literal(METIQ_ERROR, METIQ_ERROR_PROTOCOL, "busy result rejected");
}

static void available(MetiqSubscription *sub, MetiqNode *self)
{
    json_t *next;
    while (!self->stopping && (next = metiq_subscription_pop(sub))) {
        g_autoptr(json_t) event = next;
        const json_t *body = json_object_get(event, "payload");
        const char *name = str(event, "event"), *run = str(body, "run_id");
        if (!run || !*run || strlen(run) > 128 || g_strcmp0(self->id, str(body, "node_id"))) continue;
        if (!g_strcmp0(name, "node.invoke.cancel")) {
            if (self->active && !strcmp(run, self->active->run)) g_cancellable_cancel(self->active->cancel);
            continue;
        }
        if (g_strcmp0(name, "node.invoke.request") || g_hash_table_contains(self->seen, run)) continue;
        const char *command = str(body, "command");
        json_t *at = json_object_get(body, "deadline_ms"), *args = json_object_get(body, "args");
        gint64 now = g_get_real_time() / 1000, end = json_integer_value(at);
        if (!command || !json_is_integer(at) || end > now + 300000 || !json_is_object(args)) continue;
        if (g_hash_table_size(self->seen) >= 1000) {
            self->failure = g_error_new_literal(METIQ_ERROR, METIQ_ERROR_LIMIT, "node invocation capacity reached");
            metiq_client_close(self->client);
            return;
        }
        g_hash_table_add(self->seen, g_strdup(run));
        if (self->active) {
            g_autoptr(json_t) params = json_pack("{s:s,s:s,s:s,s:s}", "node_id", self->id,
                "run_id", run, "status", end <= now ? "cancelled" : "error",
                "error", end <= now ? "cancelled" : "node busy");
            metiq_client_call_async(self->client, self->generation, "node.invoke.result", params, NULL,
                busy_reported, g_object_ref(self));
            continue;
        }
        self->active = g_new0(Invocation, 1);
        Invocation *inv = self->active;
        inv->run = g_strdup(run);
        inv->deadline = end;
        inv->args = json_incref(args);
        inv->cancel = g_cancellable_new();
        MetiqNodeCapture *capture = g_hash_table_lookup(self->adapters, command);
        if (end <= now || !capture || !self->consent(command, self->data)) {
            report(self, "command unavailable or not consented");
            continue;
        }
        inv->capture = *capture;
        inv->deadline_source = g_timeout_source_new((guint)(end - now));
        g_source_set_callback(inv->deadline_source, deadline, self, NULL);
        g_source_attach(inv->deadline_source, self->context);
        g_autoptr(json_t) params = json_pack("{s:s,s:s,s:i,s:s}", "node_id", self->id,
            "invoke_id", run, "seq", 0, "chunk", "started");
        metiq_client_call_async(self->client, self->generation, "node.invoke.progress", params, inv->cancel,
            progressed, g_object_ref(self));
    }
}

static void started(GTask *task, GError *error)
{
    MetiqNode *self = g_task_get_source_object(task);
    self->starting = FALSE;
    if (error) {
        metiq_client_close(self->client);
        g_task_return_error(task, error);
    } else g_task_return_boolean(task, TRUE);
    finish_quit(self);
}

static void subscribed(GObject *src, GAsyncResult *async, gpointer data)
{
    g_autoptr(GTask) task = data;
    MetiqNode *self = g_task_get_source_object(task);
    GError *error = NULL;
    self->sub = metiq_client_subscribe_finish(METIQ_CLIENT(src), async, &error);
    if (self->sub && !self->stopping) {
        g_signal_connect_object(self->sub, "available", G_CALLBACK(available), self, 0);
        available(self->sub, self);
    }
    started(task, error);
}

static void opened(GObject *src, GAsyncResult *async, gpointer data)
{
    g_autoptr(GTask) task = data;
    MetiqNode *self = g_task_get_source_object(task);
    GError *error = NULL;
    if (!metiq_client_open_finish(METIQ_CLIENT(src), async, &error)) {
        started(task, error);
        return;
    }
    self->generation = metiq_client_generation(self->client);
    const json_t *features = json_object_get(metiq_client_hello(self->client), "features");
    const json_t *methods = json_object_get(features, "methods");
    size_t i;
    json_t *method;
    unsigned supported = 0;
    json_array_foreach(methods, i, method) {
        const char *name = json_string_value(method);
        if (!g_strcmp0(name, "node.invoke.progress")) supported |= 1;
        if (!g_strcmp0(name, "node.invoke.result")) supported |= 2;
        if (!g_strcmp0(name, "node.artifact.upload")) supported |= 4;
    }
    if (self->stopping || supported != 7) {
        started(task, g_error_new_literal(METIQ_ERROR, METIQ_ERROR_UNSUPPORTED, "node wire contract unavailable"));
        return;
    }
    const char *events[] = {"node.invoke.request", "node.invoke.cancel", NULL};
    metiq_client_subscribe_async(self->client, self->generation, events, 32, g_task_get_cancellable(task),
        subscribed, g_object_ref(task));
}

void metiq_node_start_async(MetiqNode *self, GCancellable *cancel, GAsyncReadyCallback cb, gpointer data)
{
    GTask *task = g_task_new(self, cancel, cb, data);
    if (self->starting || self->generation || self->stopping) {
        g_task_return_new_error(task, METIQ_ERROR, METIQ_ERROR_BUSY, "node already started or stopped");
        g_object_unref(task);
        return;
    }
    self->starting = TRUE;
    metiq_client_open_async(self->client, NULL, cancel, opened, task);
}

gboolean metiq_node_start_finish(MetiqNode *self, GAsyncResult *async, GError **error)
{
    g_return_val_if_fail(g_task_is_valid(async, self), FALSE);
    return g_task_propagate_boolean(G_TASK(async), error);
}

void metiq_node_quit_async(MetiqNode *self, GAsyncReadyCallback cb, gpointer data)
{
    GTask *task = g_task_new(self, NULL, cb, data);
    if (self->quit) {
        g_task_return_new_error(task, METIQ_ERROR, METIQ_ERROR_BUSY, "node quit already pending");
        g_object_unref(task);
        return;
    }
    self->quit = task;
    self->stopping = TRUE;
    if (self->active) g_cancellable_cancel(self->active->cancel);
    finish_quit(self);
}

gboolean metiq_node_quit_finish(MetiqNode *self, GAsyncResult *async, GError **error)
{
    return metiq_node_start_finish(self, async, error);
}
