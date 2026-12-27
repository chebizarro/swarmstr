#include "private.h"
#include <libsoup/soup.h>
#include <sodium.h>
#include <string.h>

typedef enum { CLOSED, DIALING, CHALLENGE, SIGNING, HELLO, STORING, READY } Phase;

struct _MetiqSubscription {
    GObject parent;
    guint64 generation;
    guint capacity;
    gsize bytes;
    GQueue queue;
    json_t *names;
    gboolean active;
};

typedef struct { json_t *frame; gsize bytes; } Push;
typedef struct {
    GTask *task;
    MetiqClient *client; /* owned by the live task */
    MetiqSubscription *sub;
    GSource *cancel;
    gsize bytes;
} Pending;

struct _MetiqClient {
    GObject parent;
    GMainContext *context;
    SoupSession *session;
    SoupWebsocketConnection *ws;
    MetiqVault *vault;
    gchar *url, *profile;
    json_t *metadata, *scopes, *caps, *commands, *hello, *override;
    gchar *role, *paired_device_id;
    gboolean create_device, redeeming, require_device_token;
    GHashTable *pending;
    gsize pending_bytes;
    MetiqSubscription *sub;
    GTask *opening;
    GQueue closing;
    guint io_pending;
    GCancellable *attempt;
    GSource *dial, *watchdog, *open_cancel;
    Phase phase;
    guint64 generation, next_id;
    guint retry_ms;
    gint64 retry_at;
};

G_DEFINE_TYPE(MetiqSubscription, metiq_subscription, G_TYPE_OBJECT)
G_DEFINE_TYPE(MetiqClient, metiq_client, G_TYPE_OBJECT)
static guint available_signal, closed_signal;

static void push_free(Push *push)
{
    json_decref(push->frame);
    g_free(push);
}

static void subscription_reset(MetiqSubscription *sub)
{
    sub->active = FALSE;
    g_queue_clear_full(&sub->queue, (GDestroyNotify)push_free);
    sub->bytes = 0;
}

static void metiq_subscription_finalize(GObject *object)
{
    MetiqSubscription *sub = METIQ_SUBSCRIPTION(object);
    subscription_reset(sub);
    json_decref(sub->names);
    G_OBJECT_CLASS(metiq_subscription_parent_class)->finalize(object);
}

static void metiq_subscription_class_init(MetiqSubscriptionClass *klass)
{
    G_OBJECT_CLASS(klass)->finalize = metiq_subscription_finalize;
    available_signal = g_signal_new("available", G_TYPE_FROM_CLASS(klass),
        G_SIGNAL_RUN_LAST, 0, NULL, NULL, NULL, G_TYPE_NONE, 0);
}

static void metiq_subscription_init(MetiqSubscription *sub)
{
    g_queue_init(&sub->queue);
}

json_t *metiq_subscription_pop(MetiqSubscription *sub)
{
    if (!sub->active) return NULL;
    Push *push = g_queue_pop_head(&sub->queue);
    if (!push) return NULL;
    sub->bytes -= push->bytes;
    json_t *frame = json_incref(push->frame);
    push_free(push);
    return frame;
}

guint64 metiq_subscription_generation(MetiqSubscription *sub)
{
    return sub->generation;
}

static void drop_source(GSource **source)
{
    if (*source) {
        g_source_destroy(*source);
        g_clear_pointer(source, g_source_unref);
    }
}

static void pending_free(Pending *p)
{
    drop_source(&p->cancel);
    g_clear_object(&p->task);
    g_clear_object(&p->sub);
    g_free(p);
}
G_DEFINE_AUTOPTR_CLEANUP_FUNC(Pending, pending_free)

static void metiq_client_init(MetiqClient *self)
{
    self->context = g_main_context_ref_thread_default();
    self->pending = g_hash_table_new_full(g_str_hash, g_str_equal, g_free,
                                          (GDestroyNotify)pending_free);
    g_autoptr(GProxyResolver) direct = g_simple_proxy_resolver_new(NULL, NULL);
    self->session = g_object_new(SOUP_TYPE_SESSION, "proxy-resolver", direct, NULL);
    soup_session_remove_feature_by_type(self->session, SOUP_TYPE_WEBSOCKET_EXTENSION_MANAGER);
}

/* Signal-driven drain: counting transport/vault completions separately from
 * RPC waiters lets the owner wait for I/O as well as generation invalidation. */
static void complete_close(MetiqClient *self)
{
    if (self->io_pending || self->phase != CLOSED) return;
    GQueue tasks = self->closing;
    g_queue_init(&self->closing);
    GTask *task;
    while ((task = g_queue_pop_head(&tasks))) {
        g_task_return_boolean(task, TRUE);
        g_object_unref(task);
    }
}

static void io_done(MetiqClient *self)
{
    g_assert(self->io_pending > 0);
    self->io_pending--;
    complete_close(self);
}

static void close_unref(gpointer data, GClosure *closure G_GNUC_UNUSED)
{
    g_object_unref(data);
}

static void transport_drained(SoupWebsocketConnection *ws, MetiqClient *self)
{
    g_autoptr(MetiqClient) keep = g_object_ref(self);
    g_signal_handlers_disconnect_by_func(ws, transport_drained, self);
    io_done(keep);
    g_object_unref(ws);
}

static void close_transport(MetiqClient *self, SoupWebsocketConnection *ws)
{
    SoupWebsocketState ws_state = soup_websocket_connection_get_state(ws);
    if (ws_state == SOUP_WEBSOCKET_STATE_CLOSED) return;
    self->io_pending++;
    g_object_ref(ws); /* retain the transport until its closed signal */
    g_signal_connect_data(ws, "closed", G_CALLBACK(transport_drained), g_object_ref(self), close_unref, 0);
    if (ws_state == SOUP_WEBSOCKET_STATE_OPEN)
        soup_websocket_connection_close(ws, SOUP_WEBSOCKET_CLOSE_NORMAL, NULL);
}

static void end_generation(MetiqClient *self, GError *error, gboolean notify)
{
    if (self->phase == CLOSED) return;
    guint64 generation = self->generation;
    self->phase = CLOSED;
    g_clear_pointer(&self->paired_device_id, g_free);
    drop_source(&self->dial);
    drop_source(&self->watchdog);
    drop_source(&self->open_cancel);
    g_cancellable_cancel(self->attempt);
    g_clear_object(&self->attempt);
    if (self->ws) {
        g_signal_handlers_disconnect_by_data(self->ws, self);
        g_autoptr(SoupWebsocketConnection) ws = g_steal_pointer(&self->ws);
        if (notify) close_transport(self, ws);
        else if (soup_websocket_connection_get_state(ws) == SOUP_WEBSOCKET_STATE_OPEN)
            soup_websocket_connection_close(ws, SOUP_WEBSOCKET_CLOSE_NORMAL, NULL);
    }
    if (self->sub) subscription_reset(self->sub);
    g_clear_object(&self->sub);
    g_clear_pointer(&self->hello, json_decref);
    g_clear_pointer(&self->override, json_decref);
    GHashTableIter iter;
    gpointer value;
    g_hash_table_iter_init(&iter, self->pending);
    while (g_hash_table_iter_next(&iter, NULL, &value)) {
        Pending *p = value;
        if (p->task && !g_task_return_error_if_cancelled(p->task))
            g_task_return_new_error(p->task, METIQ_ERROR, METIQ_ERROR_INDETERMINATE,
                                    "request sent; outcome indeterminate");
        g_hash_table_iter_remove(&iter);
    }
    self->pending_bytes = 0;
    if (self->opening) {
        g_autoptr(GTask) opening = g_steal_pointer(&self->opening);
        g_task_return_error(opening, g_error_copy(error));
    }
    if (g_error_matches(error, METIQ_ERROR, METIQ_ERROR_TRANSPORT) ||
        g_error_matches(error, METIQ_ERROR, METIQ_ERROR_OVERFLOW)) {
        self->retry_ms = self->retry_ms ? MIN(30000, 2 * self->retry_ms) : 250;
        self->retry_at = g_get_monotonic_time() + self->retry_ms * G_TIME_SPAN_MILLISECOND;
    } else {
        self->retry_ms = 0;
        self->retry_at = 0;
    }
    if (notify) g_signal_emit(self, closed_signal, 0, generation, error);
}

static void fail(MetiqClient *self, MetiqError code, const char *message)
{
    g_autoptr(GError) error = g_error_new_literal(METIQ_ERROR, code, message);
    end_generation(self, error, TRUE);
}

static void metiq_client_dispose(GObject *object)
{
    MetiqClient *self = METIQ_CLIENT(object);
    g_autoptr(GError) error = g_error_new_literal(METIQ_ERROR, METIQ_ERROR_CLOSED, "closed");
    end_generation(self, error, FALSE);
    g_clear_object(&self->session);
    G_OBJECT_CLASS(metiq_client_parent_class)->dispose(object);
}

static void metiq_client_finalize(GObject *object)
{
    MetiqClient *self = METIQ_CLIENT(object);
    g_main_context_unref(self->context);
    metiq_vault_unref(self->vault);
    json_decref(self->metadata);
    json_decref(self->scopes);
    json_decref(self->caps);
    json_decref(self->commands);
    g_hash_table_unref(self->pending);
    g_free(self->url);
    g_free(self->profile);
    g_free(self->role);
    G_OBJECT_CLASS(metiq_client_parent_class)->finalize(object);
}

static void metiq_client_class_init(MetiqClientClass *klass)
{
    G_OBJECT_CLASS(klass)->dispose = metiq_client_dispose;
    G_OBJECT_CLASS(klass)->finalize = metiq_client_finalize;
    closed_signal = g_signal_new("closed", G_TYPE_FROM_CLASS(klass), G_SIGNAL_RUN_LAST,
        0, NULL, NULL, NULL, G_TYPE_NONE, 2, G_TYPE_UINT64, G_TYPE_ERROR);
}

gboolean metiq_client_wss_supported(void)
{
    gpointer ws_type = g_type_class_ref(SOUP_TYPE_WEBSOCKET_CONNECTION);
    gboolean bounded = g_object_class_find_property(ws_type, "max-total-message-size") != NULL;
    g_type_class_unref(ws_type);
    return bounded;
}

MetiqClient *metiq_client_new(const MetiqClientOptions *opt, MetiqVault *vault, GError **error)
{
    g_autoptr(GUri) uri = opt && opt->endpoint ? g_uri_parse(opt->endpoint, G_URI_FLAGS_NONE, NULL) : NULL;
    const char *host = uri ? g_uri_get_host(uri) : NULL;
    const char *scheme = uri ? g_uri_get_scheme(uri) : NULL;
    g_autoptr(GInetAddress) addr = host ? g_inet_address_new_from_string(host) : NULL;
    if (!host || !*host || g_uri_get_port(uri) == 0 || g_uri_get_userinfo(uri) || g_uri_get_query(uri) || g_uri_get_fragment(uri) ||
        (g_strcmp0(scheme, "wss") && (g_strcmp0(scheme, "ws") || !addr || !g_inet_address_get_is_loopback(addr)))) {
        g_set_error_literal(error, METIQ_ERROR, METIQ_ERROR_TRUST, "requires WSS or literal loopback WS without URL credentials");
        return NULL;
    }
    if (!g_strcmp0(scheme, "wss")) {
        const char *path = strchr(opt->endpoint + strlen("wss://"), '/');
        // GLib removes dot segments when parsing; never dial a different path.
        if (!metiq_valid_wss_endpoint(opt->endpoint) || g_strcmp0(path ? path : "", g_uri_get_path(uri))) {
            g_set_error_literal(error, METIQ_ERROR, METIQ_ERROR_TRUST, "invalid WSS gateway endpoint");
            return NULL;
        }
        if (!metiq_client_wss_supported()) {
            g_set_error_literal(error, METIQ_ERROR, METIQ_ERROR_UNSUPPORTED,
                                "Remote WSS requires libsoup with aggregate WebSocket message limits");
            return NULL;
        }
    }
    const char *role = opt->role ? opt->role : "operator";
    if (!vault || !opt->profile || !*opt->profile || !opt->client_id || !opt->version ||
        !opt->platform || !opt->mode || (strcmp(role, "operator") && strcmp(role, "node")) ||
        sodium_init() < 0) {
        g_set_error_literal(error, METIQ_ERROR, METIQ_ERROR_PROTOCOL, "invalid client configuration");
        return NULL;
    }
    g_autoptr(json_t) metadata = json_pack("{s:s,s:s,s:s,s:s,s:s}", "id", opt->client_id,
        "version", opt->version, "platform", opt->platform, "mode", opt->mode,
        "deviceFamily", opt->device_family ? opt->device_family : "");
    g_autoptr(json_t) scopes = json_array();
    for (guint i = 0; opt->scopes && opt->scopes[i]; i++)
        if (json_array_append_new(scopes, json_string(opt->scopes[i])) < 0)
            g_clear_pointer(&metadata, json_decref);
    if (!metadata) {
        g_set_error_literal(error, METIQ_ERROR, METIQ_ERROR_PROTOCOL, "invalid metadata UTF-8");
        return NULL;
    }
    MetiqClient *self = g_object_new(METIQ_TYPE_CLIENT, NULL);
    self->url = g_strdup(opt->endpoint);
    self->profile = g_strdup(opt->profile);
    self->role = g_strdup(role);
    self->create_device = opt->create_device;
    self->require_device_token = opt->require_device_token;
    self->metadata = g_steal_pointer(&metadata);
    self->scopes = g_steal_pointer(&scopes);
    self->caps = json_array();
    self->commands = json_array();
    for (guint i = 0; opt->caps && opt->caps[i]; i++)
        json_array_append_new(self->caps, json_string(opt->caps[i]));
    for (guint i = 0; opt->commands && opt->commands[i]; i++)
        json_array_append_new(self->commands, json_string(opt->commands[i]));
    self->vault = metiq_vault_ref(vault);
    return self;
}

typedef struct {
    guint64 generation;
    json_t *connect;
    gchar *token, *paired_device_id;
} VaultJob;

static void job_free(VaultJob *job)
{
    json_decref(job->connect);
    wipe_free(job->token);
    g_free(job->paired_device_id);
    g_free(job);
}

static void vault_job(GTask *task, gpointer source, gpointer data, GCancellable *cancel)
{
    MetiqClient *self = source;
    VaultJob *job = data;
    g_autoptr(GError) error = NULL;
    if (g_task_return_error_if_cancelled(task)) return;
    if (job->token) {
        if (vault_store(self->vault, self->profile, "device-token", job->token, cancel, &error))
            g_task_return_boolean(task, TRUE);
        else
            g_task_return_new_error(task, METIQ_ERROR, METIQ_ERROR_VAULT, "device token was not persisted");
        return;
    }
    json_t *auth = get(job->connect, "auth");
    if (json_object_size(auth) == 1) {
        gchar *token = vault_load(self->vault, self->profile, "device-token", cancel, &error);
        if (token && *token) json_object_set_new(auth, "deviceToken", json_string(token));
        else if (!error && self->require_device_token) {
            wipe_free(token);
            g_task_return_new_error(task, METIQ_ERROR, METIQ_ERROR_UNPAIRED, "device token is missing");
            return;
        }
        wipe_free(token);
    }
    unsigned char seed[32] = {0};
    gboolean ok = !error && vault_seed(self->vault, self->profile, self->create_device,
                                       seed, cancel, &error) && sign_device(job->connect, seed);
    sodium_memzero(seed, sizeof seed);
    if (!ok) {
        g_task_return_new_error(task, METIQ_ERROR, METIQ_ERROR_VAULT, "device key unavailable or signing failed");
        return;
    }
    if (str(auth, "deviceToken")) job->paired_device_id = g_strdup(str(get(job->connect, "device"), "id"));
    gchar *encoded = encode_request("connect", "connect", job->connect, &error);
    g_clear_pointer(&job->connect, json_decref);
    if (encoded)
        g_task_return_pointer(task, encoded, wipe_free);
    else
        g_task_return_error(task, g_steal_pointer(&error));
}

static void ready(MetiqClient *self)
{
    GCancellable *cancel = g_task_get_cancellable(self->opening);
    if (cancel && g_cancellable_is_cancelled(cancel)) {
        g_autoptr(GError) error = g_error_new_literal(G_IO_ERROR, G_IO_ERROR_CANCELLED, "open cancelled");
        end_generation(self, error, TRUE);
        return;
    }
    drop_source(&self->watchdog);
    drop_source(&self->open_cancel);
    self->phase = READY;
    self->retry_at = self->retry_ms = 0;
    /* A completion on the owning context can close this client immediately. */
    g_autoptr(GTask) opening = g_steal_pointer(&self->opening);
    g_task_return_boolean(opening, TRUE);
}

static void vault_result(GObject *source, GAsyncResult *result)
{
    MetiqClient *self = METIQ_CLIENT(source);
    GTask *task = G_TASK(result);
    VaultJob *job = g_task_get_task_data(task);
    if (job->generation != self->generation || (self->phase != SIGNING && self->phase != STORING))
        return;
    g_autoptr(GError) error = NULL;
    if (self->phase == STORING) {
        if (g_task_propagate_boolean(task, &error)) ready(self);
        else end_generation(self, error, TRUE);
        return;
    }
    gchar *encoded = g_task_propagate_pointer(task, &error);
    if (!encoded) {
        end_generation(self, error, TRUE);
        return;
    }
    if (strlen(encoded) > FRAME_MAX) fail(self, METIQ_ERROR_LIMIT, "connect payload too large");
    else if (soup_websocket_connection_get_state(self->ws) != SOUP_WEBSOCKET_STATE_OPEN)
        fail(self, METIQ_ERROR_TRANSPORT, "socket closed before connect");
    else {
        self->phase = HELLO;
        self->paired_device_id = g_steal_pointer(&job->paired_device_id);
        soup_websocket_connection_send_text(self->ws, encoded);
    }
    wipe_free(encoded);
}

static void vault_done(GObject *source, GAsyncResult *result, gpointer unused G_GNUC_UNUSED)
{
    vault_result(source, result);
    io_done(METIQ_CLIENT(source));
}

static void run_vault(MetiqClient *self, VaultJob *job)
{
    job->generation = self->generation;
    g_autoptr(GTask) task = g_task_new(self, self->attempt, vault_done, NULL);
    g_task_set_task_data(task, job, (GDestroyNotify)job_free);
    self->io_pending++;
    g_task_run_in_thread(task, vault_job);
}

static void challenge(MetiqClient *self, json_t *frame)
{
    if (strcmp(str(frame, "type"), "event") ||
        g_strcmp0(str(frame, "event"), "connect.challenge")) {
        fail(self, METIQ_ERROR_PROTOCOL, "expected connect.challenge");
        return;
    }
    const char *nonce = str(get(frame, "payload"), "nonce");
    g_autoptr(json_t) auth = self->override ? g_steal_pointer(&self->override) : json_object();
    json_object_set_new(auth, "nonce", json_string(nonce));
    self->redeeming = get(auth, "bootstrapToken") != NULL;
    VaultJob *job = g_new0(VaultJob, 1);
    job->connect = json_pack("{s:i,s:i,s:O,s:s,s:O,s:O,s:{s:I,s:s}}",
        "minProtocol", 4, "maxProtocol", 4, "client", self->metadata, "role", self->role,
        "scopes", self->scopes, "auth", auth, "device", "signedAt",
        (json_int_t)(g_get_real_time() / G_TIME_SPAN_MILLISECOND), "nonce", nonce);
    if (json_array_size(self->caps)) json_object_set(job->connect, "caps", self->caps);
    if (json_array_size(self->commands)) json_object_set(job->connect, "commands", self->commands);

    self->phase = SIGNING;
    run_vault(self, job);
}

static void receive_hello(MetiqClient *self, json_t *frame)
{
    json_t *hello = get(frame, "payload");
    if (strcmp(str(frame, "type"), "res") || g_strcmp0(str(frame, "id"), "connect")) {
        fail(self, METIQ_ERROR_PROTOCOL, "unexpected handshake response");
        return;
    }
    if (!json_is_true(get(frame, "ok"))) {
        /* The server message may embed credential material. Expose only its code,
         * bounded to the gateway's symbolic spelling. */
        const json_t *shape = get(frame, "error");
        if (!g_strcmp0(str(get(shape, "details"), "reason"), "protocol_mismatch")) {
            fail(self, METIQ_ERROR_UNSUPPORTED, "gateway does not negotiate protocol v4");
            return;
        }
        const char *code = str(shape, "code");
        if (!strcmp(self->role, "node") && !g_strcmp0(str(get(shape, "details"), "code"), "DEVICE_AUTH_NOT_PAIRED"))
            code = "DEVICE_AUTH_NOT_PAIRED";
        fail(self, METIQ_ERROR_AUTH,
            code && strlen(code) <= 80 && strspn(code, "ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_") == strlen(code)
                ? code : "gateway denied connect");
        return;
    }
    json_t *auth = get(hello, "auth");
    if (!valid("HelloOK", hello) || json_integer_value(get(hello, "protocol")) != 4 ||
        g_strcmp0(str(auth, "role"), self->role)) {
        fail(self, METIQ_ERROR_PROTOCOL, "invalid v4 hello or role");
        return;
    }
    self->hello = json_incref(hello);
    const char *token = str(auth, "deviceToken");
    if (self->redeeming && (!token || !*token)) {
        fail(self, METIQ_ERROR_VAULT, "bootstrap hello omitted device token");
    } else if (token && *token) {
        VaultJob *job = g_new0(VaultJob, 1);
        job->token = g_strdup(token);
        json_object_del(auth, "deviceToken");
        self->phase = STORING;
        run_vault(self, job);
    } else {
        ready(self);
    }
}

static const char *result_schema(const char *method)
{
    static const char *schemas[][2] = {
        {"chat.history", "HistoryResult"}, {"chat.send", "ChatSendResult"}, {"chat.abort", "ChatAbortResult"},
        {"sessions.list", "SessionsListResult"}, {"exec.approval.list", "ApprovalListResult"},
        {"exec.approval.resolve", "ApprovalResolveResult"}, {"device.pair.code", "PairCodeResult"},
        {"events.subscribe", "EventSubscriptions"}, {"events.unsubscribe", "EventSubscriptions"},
        {"node.artifact.upload", "NodeArtifactReceipt"},
        {"node.invoke.result", "NodeResultReceipt"},
        {"node.invoke.cancel", "NodeCancelReceipt"},
        {"node.pending.pull", "NodePullResult"}, {"node.pending.ack", "NodePendingReceipt"},
    };
    for (guint i = 0; i < G_N_ELEMENTS(schemas); i++)
        if (!strcmp(method, schemas[i][0])) return schemas[i][1];
    return NULL;
}

static gboolean subscription_ack(MetiqSubscription *sub, const json_t *ack)
{
    if (json_array_size(ack) != json_array_size(sub->names)) return FALSE;
    size_t i;
    json_t *name;
    json_array_foreach(sub->names, i, name)
        if (!has_string(ack, json_string_value(name))) return FALSE;
    return TRUE;
}

static gboolean history_legacy(const char *method, const json_t *payload)
{
    return !strcmp(method, "chat.history") && json_is_array(get(payload, "entries")) &&
           !get(payload, "kind") && !get(payload, "messages");
}

static void response(MetiqClient *self, json_t *frame)
{
    const char *id = str(frame, "id");
    gpointer key = NULL, entry = NULL;
    if (!g_hash_table_steal_extended(self->pending, id, &key, &entry)) {
        fail(self, METIQ_ERROR_PROTOCOL, "unexpected response ID; resync required");
        return;
    }
    g_free(key);
    g_autoptr(Pending) pending = entry;
    self->pending_bytes -= pending->bytes;
    drop_source(&pending->cancel);
    guint64 generation = self->generation;
    /* GTask may run the completion on this context immediately. In
     * particular, Quit closes from a result callback: do not leave its
     * completed task in the generation's table for close to fail again. */
    if (pending->task && g_task_return_error_if_cancelled(pending->task)) {
        if (pending->sub && metiq_client_is_current(self, generation)) {
            fail(self, METIQ_ERROR_PROTOCOL, "subscription outcome unknown; resync required");
        }
        return;
    }
    if (pending->task) {
        const char *method = g_task_get_task_data(pending->task);
        const char *schema = result_schema(method);
        gboolean ok = json_is_true(get(frame, "ok"));
        const json_t *payload = get(frame, "payload");
        if (ok && schema && !valid(schema, payload) && !history_legacy(method, payload)) {
            fail(self, METIQ_ERROR_PROTOCOL, "invalid response payload; resync required");
            g_task_return_new_error(pending->task, METIQ_ERROR, METIQ_ERROR_INDETERMINATE,
                                    "request sent; outcome indeterminate");
            return;
        }
        if (!pending->sub) {
            g_task_return_pointer(pending->task, json_incref(frame), (GDestroyNotify)json_decref);
        } else if (!ok) {
            g_clear_object(&self->sub);
            const char *code = str(get(frame, "error"), "code");
            const char *message = str(get(frame, "error"), "message");
            gboolean memory_denial = (!g_strcmp0(code, "INVALID_REQUEST") && !g_strcmp0(message, "memory subscription not allowed")) ||
                (!g_strcmp0(code, "UNAVAILABLE") && !g_strcmp0(message, "memory subscription unavailable"));
            g_task_return_new_error(pending->task, METIQ_ERROR, memory_denial ? METIQ_ERROR_SCOPE : METIQ_ERROR_AUTH,
                                    "%s", memory_denial ? "gateway rejected optional memory subscription" : "gateway rejected subscription");
        } else if (!subscription_ack(pending->sub, get(payload, "events"))) {
            fail(self, METIQ_ERROR_PROTOCOL, "subscription acknowledgement mismatch; resync required");
            g_task_return_new_error(pending->task, METIQ_ERROR, METIQ_ERROR_INDETERMINATE,
                                    "subscription sent; outcome indeterminate");
            return;
        } else {
            /* Record the ACK on receipt, before another push can invalidate
             * this generation. An already queued completion has its old ID. */
            pending->sub->active = TRUE;
            g_task_return_pointer(pending->task, g_object_ref(pending->sub), g_object_unref);
        }
    }
}

static void event(MetiqClient *self, json_t *frame, gsize bytes)
{
    const char *name = str(frame, "event");
    if (!strcmp(name, "connect.challenge")) {
        fail(self, METIQ_ERROR_PROTOCOL, "duplicate challenge");
        return;
    }
    MetiqSubscription *sub = self->sub;
    if (!sub || !has_string(sub->names, name)) return;
    if (sub->queue.length >= sub->capacity || bytes > FRAME_MAX - sub->bytes) {
        fail(self, METIQ_ERROR_OVERFLOW, "subscription overflow; resync required");
        return;
    }
    Push *push = g_new(Push, 1);
    *push = (Push){json_incref(frame), bytes};
    g_queue_push_tail(&sub->queue, push);
    sub->bytes += bytes;
    if (sub->active) {
        g_autoptr(MetiqSubscription) hold = g_object_ref(sub);
        g_signal_emit(hold, available_signal, 0);
    }
}

static void message(SoupWebsocketConnection *ws, gint type, GBytes *data, MetiqClient *self)
{
    if (self->ws != ws) return;
    if (type != SOUP_WEBSOCKET_DATA_TEXT) {
        fail(self, METIQ_ERROR_PROTOCOL, "expected text frame");
        return;
    }
    gsize size;
    const void *bytes = g_bytes_get_data(data, &size);
    g_autoptr(GError) error = NULL;
    g_autoptr(json_t) frame = decode_frame(bytes, size, &error);
    if (!frame) end_generation(self, error, TRUE);
    else if (self->phase == CHALLENGE) challenge(self, frame);
    else if (self->phase == HELLO) receive_hello(self, frame);
    else if (self->phase == READY || self->phase == STORING) {
        if (!strcmp(str(frame, "type"), "event")) event(self, frame, size);
        else response(self, frame);
    } else {
        fail(self, METIQ_ERROR_PROTOCOL, "unexpected frame during handshake");
    }
}

static void socket_closed(SoupWebsocketConnection *ws, MetiqClient *self)
{
    if (self->ws != ws) return;
    guint code = soup_websocket_connection_get_close_code(ws);
    if (code == SOUP_WEBSOCKET_CLOSE_TOO_BIG) fail(self, METIQ_ERROR_LIMIT, "read-limit");
    else if (code == SOUP_WEBSOCKET_CLOSE_POLICY_VIOLATION) {
        if (!g_strcmp0(soup_websocket_connection_get_close_data(ws), "repeated unauthorized requests"))
            fail(self, METIQ_ERROR_REQUESTS_DENIED, "gateway denied requests on the paired connection");
        else fail(self, METIQ_ERROR_AUTH, "gateway policy closed socket");
    }
    else if (code == SOUP_WEBSOCKET_CLOSE_PROTOCOL_ERROR || code == SOUP_WEBSOCKET_CLOSE_BAD_DATA ||
             code == SOUP_WEBSOCKET_CLOSE_UNSUPPORTED_DATA)
        fail(self, METIQ_ERROR_PROTOCOL, "WebSocket protocol failure");
    else fail(self, METIQ_ERROR_TRANSPORT, "gateway socket closed");
}

static void socket_error(SoupWebsocketConnection *ws, const GError *error, MetiqClient *self)
{
    if (self->ws != ws) return;
    if (g_error_matches(error, SOUP_WEBSOCKET_ERROR, SOUP_WEBSOCKET_CLOSE_TOO_BIG))
        fail(self, METIQ_ERROR_LIMIT, "read-limit");
    else if (error->domain == SOUP_WEBSOCKET_ERROR)
        fail(self, METIQ_ERROR_PROTOCOL, "WebSocket protocol failure");
    else if (error->domain == G_TLS_ERROR)
        fail(self, METIQ_ERROR_TRUST, "WebSocket TLS failure");
    else
        fail(self, METIQ_ERROR_TRANSPORT, "WebSocket transport failure");
}

typedef struct { MetiqClient *client; guint64 generation; } Dial;
static void dial_done(GObject *source, GAsyncResult *result, gpointer data)
{
    Dial *d = data;
    g_autoptr(MetiqClient) self = d->client;
    g_autoptr(GError) error = NULL;
    g_autoptr(SoupWebsocketConnection) ws =
        soup_session_websocket_connect_finish(SOUP_SESSION(source), result, &error);
    guint64 generation = d->generation;
    g_free(d);
    if (self->generation != generation || self->phase != DIALING) {
        if (ws) close_transport(self, ws);
        io_done(self);
        return;
    }
    if (!ws) {
        if (error->domain == G_TLS_ERROR) fail(self, METIQ_ERROR_TRUST, "gateway TLS verification failed");
        else if (error->domain == SOUP_WEBSOCKET_ERROR) fail(self, METIQ_ERROR_PROTOCOL, "gateway rejected WebSocket upgrade");
        else fail(self, METIQ_ERROR_TRANSPORT, "gateway dial failed");
        io_done(self);
        return;
    }
    self->ws = g_steal_pointer(&ws);
    self->phase = CHALLENGE;
    soup_websocket_connection_set_max_incoming_payload_size(self->ws, FRAME_MAX);
    if (g_object_class_find_property(G_OBJECT_GET_CLASS(self->ws), "max-total-message-size"))
        g_object_set(self->ws, "max-total-message-size", (guint64)FRAME_MAX, NULL);
    g_signal_connect_object(self->ws, "message", G_CALLBACK(message), self, 0);
    g_signal_connect_object(self->ws, "closed", G_CALLBACK(socket_closed), self, 0);
    g_signal_connect_object(self->ws, "error", G_CALLBACK(socket_error), self, 0);
    io_done(self);
}

static gboolean begin_dial(gpointer data)
{
    MetiqClient *self = data;
    drop_source(&self->dial);
    g_autoptr(SoupMessage) req = soup_message_new("GET", self->url);
    if (!req) {
        fail(self, METIQ_ERROR_PROTOCOL, "invalid WebSocket endpoint");
        return G_SOURCE_REMOVE;
    }
    soup_message_add_flags(req, SOUP_MESSAGE_NO_REDIRECT);
    Dial *d = g_new(Dial, 1);
    *d = (Dial){g_object_ref(self), self->generation};
    self->io_pending++;
    soup_session_websocket_connect_async(self->session, req, NULL, NULL,
        G_PRIORITY_DEFAULT, self->attempt, dial_done, d);
    return G_SOURCE_REMOVE;
}

static gboolean handshake_expired(gpointer data)
{
    fail(data, METIQ_ERROR_TRANSPORT, "handshake deadline expired");
    return G_SOURCE_REMOVE;
}

static gboolean open_cancelled(GCancellable *cancel G_GNUC_UNUSED, gpointer data)
{
    MetiqClient *self = data;
    g_autoptr(GError) error = g_error_new_literal(G_IO_ERROR, G_IO_ERROR_CANCELLED, "open cancelled");
    end_generation(self, error, TRUE);
    return G_SOURCE_REMOVE;
}

static gboolean valid_override(const json_t *auth)
{
    if (!auth) return TRUE;
    if (!json_is_object(auth) || json_object_size(auth) != 1) return FALSE;
    const char *key;
    json_t *value;
    json_object_foreach((json_t *)auth, key, value)
        return (!strcmp(key, "token") || !strcmp(key, "password") || !strcmp(key, "bootstrapToken")) &&
               json_is_string(value) && json_string_length(value) > 0;
    return FALSE;
}

void metiq_client_open_async(MetiqClient *self, const json_t *auth, GCancellable *cancel,
                             GAsyncReadyCallback callback, gpointer data)
{
    g_autoptr(GTask) task = g_task_new(self, cancel, callback, data);
    if (g_task_return_error_if_cancelled(task)) return;
    if (!valid_override(auth) || self->phase != CLOSED || !g_queue_is_empty(&self->closing)) {
        g_task_return_new_error(task, METIQ_ERROR, METIQ_ERROR_BUSY, "active connection or invalid credential override");
        return;
    }
    g_task_set_check_cancellable(task, FALSE);
    self->phase = DIALING;
    self->generation++;
    self->next_id = 0;
    self->opening = g_object_ref(task);
    self->override = auth ? json_deep_copy(auth) : NULL;
    self->attempt = g_cancellable_new();
    if (cancel) {
        self->open_cancel = g_cancellable_source_new(cancel);
        g_source_set_callback(self->open_cancel, G_SOURCE_FUNC(open_cancelled), self, NULL);
        g_source_attach(self->open_cancel, self->context);
    }
    guint wait_ms = metiq_client_retry_delay_ms(self);
    self->watchdog = g_timeout_source_new(wait_ms + 15000);
    g_source_set_callback(self->watchdog, handshake_expired, self, NULL);
    g_source_attach(self->watchdog, self->context);
    self->dial = g_timeout_source_new(wait_ms);
    g_source_set_callback(self->dial, begin_dial, self, NULL);
    g_source_attach(self->dial, self->context);
}

gboolean metiq_client_open_finish(MetiqClient *self, GAsyncResult *result, GError **error)
{
    g_return_val_if_fail(g_task_is_valid(result, self), FALSE);
    return g_task_propagate_boolean(G_TASK(result), error);
}

void metiq_client_close(MetiqClient *self)
{
    fail(self, METIQ_ERROR_CLOSED, "closed");
}

void metiq_client_close_async(MetiqClient *self, GAsyncReadyCallback cb, gpointer data)
{
    GTask *task = g_task_new(self, NULL, cb, data);
    g_queue_push_tail(&self->closing, task);
    metiq_client_close(self);
    complete_close(self);
}

gboolean metiq_client_close_finish(MetiqClient *self, GAsyncResult *result, GError **error)
{
    g_return_val_if_fail(g_task_is_valid(result, self), FALSE);
    return g_task_propagate_boolean(G_TASK(result), error);
}

void metiq_client_report_cancelled_capture_async(MetiqClient *self, guint64 generation,
    const gchar *node_id, const gchar *run_id, GCancellable *cancel, GAsyncReadyCallback cb, gpointer data)
{
    if (!node_id || !*node_id || !run_id || !*run_id) {
        g_autoptr(GTask) task = g_task_new(self, cancel, cb, data);
        g_task_return_new_error(task, METIQ_ERROR, METIQ_ERROR_PROTOCOL, "capture result requires node and run IDs");
        return;
    }
    g_autoptr(json_t) params = json_pack("{s:s,s:s,s:s,s:s}", "node_id", node_id,
                                        "run_id", run_id, "status", "cancelled", "error", "cancelled");
    metiq_client_call_async(self, generation, "node.invoke.result", params, cancel, cb, data);
}

void metiq_client_reset_backoff(MetiqClient *self)
{
    self->retry_at = self->retry_ms = 0;
    if (self->dial) {
        gint64 now = g_get_monotonic_time();
        g_source_set_ready_time(self->dial, now);
        g_source_set_ready_time(self->watchdog, now + 15 * G_TIME_SPAN_SECOND);
    }
}

guint metiq_client_retry_delay_ms(MetiqClient *self)
{
    return (guint)MAX(0, (self->retry_at - g_get_monotonic_time() + 999) / 1000);
}

guint64 metiq_client_generation(MetiqClient *self) { return self->generation; }
gboolean metiq_client_is_current(MetiqClient *self, guint64 generation)
{
    return self->phase == READY && self->generation == generation;
}
const char *metiq_client_paired_device_id(MetiqClient *self)
{
    return self->phase == READY ? self->paired_device_id : NULL;
}

const json_t *metiq_client_hello(MetiqClient *self)
{
    return self->phase == READY ? self->hello : NULL;
}

static gboolean pending_cancelled(GCancellable *cancel G_GNUC_UNUSED, gpointer data)
{
    Pending *p = data;
    drop_source(&p->cancel);
    if (p->task) {
        g_autoptr(MetiqClient) self = g_object_ref(p->client);
        guint64 generation = self->generation;
        gboolean subscription = p->sub != NULL;
        g_autoptr(GTask) task = g_steal_pointer(&p->task);
        g_task_return_new_error(task, G_IO_ERROR, G_IO_ERROR_CANCELLED, "waiter cancelled after send");
        if (subscription && metiq_client_is_current(self, generation))
            fail(self, METIQ_ERROR_PROTOCOL, "subscription outcome unknown; resync required");
    }
    /* Keep a bounded tombstone until the server answers. */
    return G_SOURCE_REMOVE;
}

static gboolean scope_granted(MetiqClient *self, const char *method)
{
    if (!strcmp(self->role, "node") &&
        (!strcmp(method, "events.subscribe") || !strcmp(method, "events.unsubscribe"))) return TRUE;
    const json_t *features = get(self->hello, "features"), *auth = get(self->hello, "auth");
    const json_t *scopes = get(auth, "scopes");
    size_t i;
    json_t *descriptor;
    json_array_foreach(get(features, "methodDescriptors"), i, descriptor) {
        if (strcmp(str(descriptor, "name"), method)) continue;
        const char *required = str(descriptor, "scope");
        if (!strcmp(required, "node")) return !strcmp(self->role, "node");
        if (strcmp(self->role, "operator")) return FALSE;
        return !strcmp(required, "dynamic") || has_string(scopes, required) ||
               (!strcmp(required, "operator.read") && has_string(scopes, "operator.write"));
    }
    /* Absent policy metadata is not a grant for a callable method. */
    return FALSE;
}

static gboolean send_call(MetiqClient *self, guint64 generation, const char *method,
    const json_t *params, MetiqSubscription *sub, GBytes *artifact, GCancellable *cancel, GAsyncReadyCallback callback, gpointer data)
{
    g_autoptr(GTask) task = g_task_new(self, cancel, callback, data);
    if (g_task_return_error_if_cancelled(task)) return FALSE;
    g_task_set_check_cancellable(task, FALSE);
    if (!metiq_client_is_current(self, generation)) {
        g_task_return_new_error(task, METIQ_ERROR, METIQ_ERROR_CLOSED, "stale or closed generation");
        return FALSE;
    }
    if (!method || !has_string(get(get(self->hello, "features"), "methods"), method)) {
        g_task_return_new_error(task, METIQ_ERROR, METIQ_ERROR_UNSUPPORTED, "method not advertised");
        return FALSE;
    }
    if (!scope_granted(self, method)) {
        g_task_return_new_error(task, METIQ_ERROR, METIQ_ERROR_SCOPE, "method scope not granted");
        return FALSE;
    }
    if (g_hash_table_size(self->pending) >= 64) {
        g_task_return_new_error(task, METIQ_ERROR, METIQ_ERROR_BUSY, "request buffer full");
        return FALSE;
    }
    g_autofree gchar *id = g_strdup_printf("%" G_GUINT64_FORMAT, ++self->next_id);
    g_autoptr(GError) error = NULL;
    g_autofree gchar *wire = encode_request(id, method, params, &error);
    if (!wire) {
        g_task_return_error(task, g_steal_pointer(&error));
        return FALSE;
    }
    gsize header = strlen(wire), size = header;
    gsize bytes = artifact ? g_bytes_get_size(artifact) : 0;
    if (artifact) {
        if (!bytes || bytes > (512u << 10) || header > 4096) {
            g_task_return_new_error(task, METIQ_ERROR, METIQ_ERROR_LIMIT, "invalid artifact frame size");
            return FALSE;
        }
        size += bytes + 1;
    }
    json_int_t max = json_integer_value(get(get(self->hello, "policy"), "maxPayload"));
    if ((max > 0 && (guint64)max < size) || size > FRAME_MAX - self->pending_bytes) {
        g_task_return_new_error(task, METIQ_ERROR, METIQ_ERROR_LIMIT, "outbound payload limit");
        return FALSE;
    }
    if (soup_websocket_connection_get_state(self->ws) != SOUP_WEBSOCKET_STATE_OPEN) {
        g_task_return_new_error(task, METIQ_ERROR, METIQ_ERROR_CLOSED, "socket already closed");
        return FALSE;
    }
    Pending *pending = g_new0(Pending, 1);
    pending->task = g_object_ref(task);
    pending->client = self;
    pending->sub = sub ? g_object_ref(sub) : NULL;
    pending->bytes = size;
    self->pending_bytes += size;
    g_task_set_task_data(task, g_strdup(method), g_free);
    if (cancel) {
        pending->cancel = g_cancellable_source_new(cancel);
        g_source_set_callback(pending->cancel, G_SOURCE_FUNC(pending_cancelled), pending, NULL);
        g_source_attach(pending->cancel, self->context);
    }
    g_hash_table_insert(self->pending, g_steal_pointer(&id), pending);
    if (artifact) {
        g_autofree guint8 *binary = g_malloc(size);
        memcpy(binary, wire, header);
        binary[header] = '\n';
        memcpy(binary + header + 1, g_bytes_get_data(artifact, NULL), bytes);
        soup_websocket_connection_send_binary(self->ws, binary, size);
    } else soup_websocket_connection_send_text(self->ws, wire);
    return TRUE;
}

void metiq_client_call_async(MetiqClient *self, guint64 generation, const gchar *method,
                             const json_t *params, GCancellable *cancel,
                             GAsyncReadyCallback callback, gpointer data)
{
    if (!g_strcmp0(method, "events.subscribe") || !g_strcmp0(method, "events.unsubscribe") ||
        !g_strcmp0(method, "connect")) {
        g_autoptr(GTask) task = g_task_new(self, cancel, callback, data);
        g_task_return_new_error(task, METIQ_ERROR, METIQ_ERROR_PROTOCOL,
                                "use the dedicated handshake/subscription API");
        return;
    }
    send_call(self, generation, method, params, NULL, NULL, cancel, callback, data);
}

void metiq_client_upload_node_artifact_async(MetiqClient *self, guint64 generation, const json_t *params,
    GBytes *artifact, GCancellable *cancel, GAsyncReadyCallback cb, gpointer data)
{
    g_return_if_fail(artifact != NULL);
    send_call(self, generation, "node.artifact.upload", params, NULL, artifact, cancel, cb, data);
}

json_t *metiq_client_call_finish(MetiqClient *self, GAsyncResult *result, GError **error)
{
    g_return_val_if_fail(g_task_is_valid(result, self), NULL);
    return g_task_propagate_pointer(G_TASK(result), error);
}

void metiq_client_subscribe_async(MetiqClient *self, guint64 generation, const gchar * const *events,
                                  guint buffer, GCancellable *cancel,
                                  GAsyncReadyCallback callback, gpointer data)
{
    MetiqError code = METIQ_ERROR_BUSY;
    const char *reason = "invalid or active subscription";
    g_autoptr(json_t) names = json_array();
    if (!metiq_client_is_current(self, generation)) {
        code = METIQ_ERROR_CLOSED;
        reason = "stale or closed generation";
    } else if (!self->sub && events && events[0] && buffer <= 32) {
        const json_t *advertised = get(get(self->hello, "features"), "events");
        reason = NULL;
        for (guint i = 0; events[i]; i++) {
            if (!has_string(advertised, events[i]) || has_string(names, events[i])) {
                code = METIQ_ERROR_UNSUPPORTED;
                reason = "unsupported or duplicate event name";
                break;
            }
            json_array_append_new(names, json_string(events[i]));
        }
    }
    if (reason) {
        g_autoptr(GTask) task = g_task_new(self, cancel, callback, data);
        g_task_return_new_error(task, METIQ_ERROR, code, "%s", reason);
        return;
    }
    self->sub = g_object_new(METIQ_TYPE_SUBSCRIPTION, NULL);
    self->sub->generation = generation;
    self->sub->capacity = buffer ? buffer : 32;
    self->sub->names = json_incref(names);
    g_autoptr(json_t) params = json_pack("{s:O}", "events", names);
    if (!send_call(self, generation, "events.subscribe", params, self->sub, NULL, cancel, callback, data))
        g_clear_object(&self->sub);
}

MetiqSubscription *metiq_client_subscribe_finish(MetiqClient *self, GAsyncResult *result, GError **error)
{
    g_return_val_if_fail(g_task_is_valid(result, self), NULL);
    return g_task_propagate_pointer(G_TASK(result), error);
}
