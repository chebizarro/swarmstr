#include "remote-signer.h"
#include "wire.h"
#include <libsoup/soup.h>
#include <nostr-keys.h>
#include <nostr/nip44/nip44.h>
#include <sodium.h>
#include <string.h>

#define KIND 24133
#define RESPONSE_WINDOW 300

typedef struct {
    MetiqRemote *remote;
    const char *method, *a, *b;
    GCancellable *cancel;
    MetiqSignerAuth auth;
    gpointer data;
    char *id, *published, *result;
    gboolean ok, terminal, done, auth_reported;
    GError *error;
    GCond ready;
} Request;

struct MetiqRemote {
    char *relay, *secret, *client, *peer, *token, *sub, *auth_id;
    guint8 key[32];
    gboolean invite, eose, auth_needed, authenticated, auth_resubscribed;
    gint64 since, retry_at;
    guint failures;
    GMainContext *context;
    GMainLoop *loop;
    GThread *thread;
    GMutex call_lock, done_lock;
    SoupSession *session;
    SoupWebsocketConnection *ws;
    GHashTable *seen;
    Request *active;
};

static void wipe(char *s)
{
    if (s) { sodium_memzero(s, strlen(s)); g_free(s); }
}

static gboolean valid_uri(GUri *u, const char *scheme)
{
    return u && !g_strcmp0(g_uri_get_scheme(u), scheme) &&
        g_uri_get_host(u) && *g_uri_get_host(u) && !g_uri_get_userinfo(u) &&
        !g_uri_get_fragment(u) && g_uri_get_port(u) != 0 && g_uri_get_port(u) <= 65535;
}

static gboolean valid_relay(const char *relay)
{
    if (!relay || strlen(relay) > 2048) return FALSE;
    g_autoptr(GUri) u = g_uri_parse(relay, G_URI_FLAGS_NONE, NULL);
    if (valid_uri(u, "wss")) return TRUE;
    return valid_uri(u, "ws") && (!strcmp(g_uri_get_host(u), "127.0.0.1") ||
                                    !strcmp(g_uri_get_host(u), "::1"));
}

static void fail(Request *q, GIOErrorEnum code, const char *message)
{
    if (q && !q->error) q->error = g_error_new_literal(G_IO_ERROR, code, message);
}

static void frame(MetiqRemote *r, json_t *node)
{
    g_autoptr(json_t) owned = node;
    g_autofree char *text = json_dumps(node, JSON_COMPACT);
    if (r->ws && text && soup_websocket_connection_get_state(r->ws) == SOUP_WEBSOCKET_STATE_OPEN)
        soup_websocket_connection_send_text(r->ws, text);
}

static void unsubscribe(MetiqRemote *r)
{
    if (r->sub) frame(r, json_pack("[s,s]", "CLOSE", r->sub));
    g_clear_pointer(&r->sub, g_free);
    r->eose = FALSE;
}

static void subscribe(MetiqRemote *r)
{
    unsubscribe(r);
    r->sub = g_uuid_string_random();
    json_t *filter = json_pack("{s:[i],s:[s],s:I,s:i}", "kinds", KIND, "#p", r->client,
                               "since", (json_int_t)MAX(r->since, chat_now() - RESPONSE_WINDOW),
                               "limit", 64);
    if (r->peer) json_object_set_new(filter, "authors", json_pack("[s]", r->peer));
    frame(r, json_pack("[s,s,o]", "REQ", r->sub, filter));
}

static void drop_socket(MetiqRemote *r)
{
    unsubscribe(r);
    if (r->ws) {
        g_signal_handlers_disconnect_by_data(r->ws, r);
        if (soup_websocket_connection_get_state(r->ws) == SOUP_WEBSOCKET_STATE_OPEN)
            soup_websocket_connection_close(r->ws, SOUP_WEBSOCKET_CLOSE_NORMAL, NULL);
        g_clear_object(&r->ws);
    }
    r->auth_needed = r->authenticated = r->auth_resubscribed = FALSE;
    g_clear_pointer(&r->auth_id, g_free);
}

static void offline(MetiqRemote *r)
{
    fail(r->active, G_IO_ERROR_CONNECTION_CLOSED, "Signer relay disconnected; request was not replayed");
    drop_socket(r);
    r->retry_at = g_get_monotonic_time() + (G_USEC_PER_SEC << r->failures);
    r->failures = MIN(r->failures + 1, 5u);
}

static void closed(SoupWebsocketConnection *ws G_GNUC_UNUSED, gpointer data) { offline(data); }

static char *signed_json(MetiqRemote *r, int kind, NostrTags *tags, const char *content, char **id)
{
    g_autoptr(NostrEvent) e = chat_event(kind, r->client, chat_now(), tags, content);
    if (nostr_event_sign(e, r->secret)) return NULL;
    *id = g_strdup(e->id);
    return nostr_event_serialize_compact(e);
}

static void answer_auth(MetiqRemote *r, const char *challenge)
{
    if (!challenge || !*challenge || strlen(challenge) > 1024 || r->auth_id || r->authenticated) return;
    NostrTags *tags = nostr_tags_new(2, nostr_tag_new("relay", r->relay, NULL),
                                      nostr_tag_new("challenge", challenge, NULL));
    g_autofree char *text = signed_json(r, 22242, tags, "", &r->auth_id);
    if (!text) return;
    frame(r, json_pack("[s,o]", "AUTH", json_loads(text, 0, NULL)));
}

static const char *string(json_t *o, const char *key) { return json_string_value(json_object_get(o, key)); }

static void response_event(MetiqRemote *r, Request *q, json_t *node)
{
    if (!q || q->terminal || q->error || (!q->id && q->method)) return;
    g_autoptr(NostrEvent) e = chat_parse_event(node, TRUE);
    if (!e || e->kind != KIND || !chat_recipient(e, r->client) ||
        (r->peer && strcmp(e->pubkey, r->peer)) || e->created_at < r->since ||
        e->created_at < chat_now() - RESPONSE_WINDOW || e->created_at > chat_now() + 60 ||
        g_hash_table_contains(r->seen, e->id)) return;
    if (g_hash_table_size(r->seen) == 512) g_hash_table_remove_all(r->seen);
    g_hash_table_add(r->seen, g_strdup(e->id));
    guint8 *plain = NULL;
    gsize n = 0;
    guint8 pk[32];
    if (sodium_hex2bin(pk, sizeof pk, e->pubkey, 64, NULL, NULL, NULL) ||
        nostr_nip44_decrypt_v2(r->key, pk, e->content, &plain, &n)) return;
    g_autoptr(json_t) response = json_loadb((char *)plain, n, JSON_REJECT_DUPLICATES, NULL);
    sodium_memzero(plain, n);
    free(plain);
    const char *id = string(response, "id"), *result = string(response, "result");
    const char *error = string(response, "error");
    if (!chat_id(id)) return;
    if (!q->method) {
        if (error && *error) return;
        if (!result || strlen(result) != strlen(r->token) ||
            sodium_memcmp(result, r->token, strlen(r->token))) return;
        r->peer = g_strdup(e->pubkey);
        q->terminal = TRUE;
        q->result = g_strdup(r->peer);
    } else if (!strcmp(id, q->id)) {
        if (!g_strcmp0(result, "auth_url")) {
            if (q->auth_reported) return;
            q->auth_reported = TRUE;
            g_autoptr(GUri) url = error && strlen(error) <= 2048 ? g_uri_parse(error, 0, NULL) : NULL;
            if (!valid_uri(url, "https") || !q->auth)
                fail(q, G_IO_ERROR_PERMISSION_DENIED, "Signer requires browser authorization");
            else q->auth(error, q->data);
        } else if (error && *error) {
            fail(q, G_IO_ERROR_PERMISSION_DENIED, "Remote signer denied the request");
        } else if (result) {
            q->terminal = TRUE;
            q->result = g_strdup(result);
        }
    }
}

static void message(SoupWebsocketConnection *ws G_GNUC_UNUSED, gint type, GBytes *bytes, gpointer data)
{
    MetiqRemote *r = data;
    Request *q = r->active;
    gsize n;
    const char *text = g_bytes_get_data(bytes, &n);
    if (type != SOUP_WEBSOCKET_DATA_TEXT || n > CHAT_MAX_FRAME) return;
    g_autoptr(json_t) a = json_loadb(text, n, JSON_REJECT_DUPLICATES, NULL);
    const char *op = chat_str(json_array_get(a, 0)), *id = chat_str(json_array_get(a, 1));
    if (!op || !id) return;
    if (!strcmp(op, "AUTH") && json_array_size(a) == 2) {
        answer_auth(r, id);
    } else if (!strcmp(op, "OK") && json_array_size(a) == 4) {
        json_t *accepted = json_array_get(a, 2);
        const char *reason = chat_str(json_array_get(a, 3));
        if (!json_is_boolean(accepted) || !reason) return;
        if (!g_strcmp0(id, r->auth_id)) {
            r->authenticated = json_is_true(accepted);
            if (!r->authenticated) {
                fail(q, G_IO_ERROR_PERMISSION_DENIED, "Relay rejected signer-channel authentication");
                if (!q) offline(r);
            } else if (r->auth_needed) {
                r->auth_needed = FALSE;
                r->auth_resubscribed = TRUE;
                subscribe(r);
            }
        } else if (q && !g_strcmp0(id, q->published)) {
            q->ok = json_is_true(accepted);
            if (!q->ok) fail(q, G_IO_ERROR_PERMISSION_DENIED,
                g_str_has_prefix(reason, "auth-required:") ? "Relay requires authentication; request was not replayed" :
                                                            "Relay rejected the signer request");
        }
    } else if (r->sub && !strcmp(id, r->sub)) {
        if (!strcmp(op, "EOSE") && json_array_size(a) == 2) {
            r->eose = TRUE;
            r->failures = 0;
        } else if (!strcmp(op, "EVENT") && json_array_size(a) == 3) {
            response_event(r, q, json_array_get(a, 2));
        } else if (!strcmp(op, "CLOSED") && json_array_size(a) == 3) {
            const char *reason = chat_str(json_array_get(a, 2));
            r->eose = FALSE;
            if (reason && g_str_has_prefix(reason, "auth-required:") && (!q || !q->published)) {
                if (r->auth_resubscribed) { offline(r); return; }
                if (r->authenticated) { r->auth_resubscribed = TRUE; subscribe(r); }
                else r->auth_needed = TRUE;
            } else {
                fail(q, G_IO_ERROR_PERMISSION_DENIED, "Signer relay closed the subscription");
                offline(r);
            }
        }
    }
}

/* Relay AUTH and socket events are dispatched on a private context, never
 * the relay-chat or GTK context. Each request has one terminal outcome. */
typedef struct { SoupWebsocketConnection *ws; GError *error; gboolean done; } Dial;
static void dialed(GObject *source, GAsyncResult *result, gpointer data)
{
    Dial *d = data;
    d->ws = soup_session_websocket_connect_finish(SOUP_SESSION(source), result, &d->error);
    d->done = TRUE;
}

static gboolean expired(gpointer data)
{
    Request *q = data;
    fail(q, G_IO_ERROR_TIMED_OUT, "Signer did not answer before the deadline");
    return G_SOURCE_REMOVE;
}

static gboolean cancelled(GCancellable *cancel G_GNUC_UNUSED, gpointer data)
{
    fail(data, G_IO_ERROR_CANCELLED, "Signer operation cancelled");
    return G_SOURCE_REMOVE;
}

static void request_wait(Request *q)
{
    MetiqRemote *r = q->remote;
    if (!r->ws && r->retry_at > g_get_monotonic_time()) {
        fail(q, G_IO_ERROR_WOULD_BLOCK, "Signer relay is backing off; try again shortly");
        return;
    }
    if (q->cancel && g_cancellable_is_cancelled(q->cancel)) { cancelled(q->cancel, q); return; }
    GSource *deadline = g_timeout_source_new_seconds(q->method ? 30 : 120);
    GSource *cancel = g_cancellable_source_new(q->cancel);
    g_source_set_callback(deadline, expired, q, NULL);
    g_source_set_callback(cancel, G_SOURCE_FUNC(cancelled), q, NULL);
    g_source_attach(deadline, r->context);
    g_source_attach(cancel, r->context);
    r->active = q;
    if (!r->ws) {
        g_autoptr(SoupMessage) m = soup_message_new("GET", r->relay);
        g_autoptr(GCancellable) dial_cancel = g_cancellable_new();
        Dial d = {0};
        soup_message_set_flags(m, SOUP_MESSAGE_NO_REDIRECT);
        soup_session_websocket_connect_async(r->session, m, NULL, NULL, G_PRIORITY_DEFAULT, dial_cancel, dialed, &d);
        while (!d.done) {
            g_main_context_iteration(r->context, TRUE);
            if (q->error) g_cancellable_cancel(dial_cancel);
        }
        if (!d.ws || q->error) {
            if (d.ws) { r->ws = d.ws; drop_socket(r); }
            g_clear_error(&d.error);
            offline(r);
            goto out;
        }
        r->ws = d.ws;
        soup_websocket_connection_set_max_incoming_payload_size(r->ws, CHAT_MAX_FRAME);
        g_signal_connect(r->ws, "message", G_CALLBACK(message), r);
        g_signal_connect(r->ws, "closed", G_CALLBACK(closed), r);
        subscribe(r);
    }
    while (!q->error && (!r->eose || (r->auth_id && !r->authenticated)))
        g_main_context_iteration(r->context, TRUE);
    if (!q->error && q->method) {
        q->id = g_uuid_string_random();
        g_autoptr(json_t) params = json_array();
        if (q->a) json_array_append_new(params, json_string(q->a));
        if (q->b) json_array_append_new(params, json_string(q->b));
        if (!strcmp(q->method, "connect")) json_array_append_new(params, json_string(METIQ_SIGNER_PERMISSIONS));
        g_autoptr(json_t) rpc = json_pack("{s:s,s:s,s:O}", "id", q->id, "method", q->method, "params", params);
        char *plain = json_dumps(rpc, JSON_COMPACT);
        g_autofree char *cipher = NULL;
        guint8 pk[32];
        if (!plain || sodium_hex2bin(pk, sizeof pk, r->peer, 64, NULL, NULL, NULL) ||
            nostr_nip44_encrypt_v2(r->key, pk, (guint8 *)plain, strlen(plain), &cipher))
            fail(q, G_IO_ERROR_INVALID_DATA, "Could not encrypt signer request");
        wipe(plain);
        if (!q->error) {
            g_autofree char *serialized = signed_json(r, KIND, nostr_tags_new(1, nostr_tag_new("p", r->peer, NULL)),
                                                        cipher, &q->published);
            if (serialized) frame(r, json_pack("[s,o]", "EVENT", json_loads(serialized, 0, NULL)));
            else fail(q, G_IO_ERROR_FAILED, "Could not sign signer-channel event");
        }
    }
    while (!q->error && !(q->terminal && (!q->method || q->ok))) g_main_context_iteration(r->context, TRUE);
    if (!q->error && !q->method) subscribe(r); /* Replace invitation REQ with a pinned author. */
out:
    r->active = NULL;
    g_source_destroy(deadline);
    g_source_unref(deadline);
    g_source_destroy(cancel);
    g_source_unref(cancel);
}

static gboolean dispatch(gpointer data)
{
    Request *q = data;
    MetiqRemote *r = q->remote;
    request_wait(q);
    g_mutex_lock(&r->done_lock);
    q->done = TRUE;
    g_cond_signal(&q->ready);
    g_mutex_unlock(&r->done_lock);
    return G_SOURCE_REMOVE;
}

static char *call(MetiqRemote *r, const char *method, const char *a, const char *b,
                  GCancellable *cancel, MetiqSignerAuth auth, gpointer data, GError **error)
{
    Request q = {.remote = r, .method = method, .a = a, .b = b, .cancel = cancel, .auth = auth, .data = data};
    g_cond_init(&q.ready);
    g_mutex_lock(&r->call_lock);
    GSource *source = g_idle_source_new();
    g_source_set_callback(source, dispatch, &q, NULL);
    g_source_attach(source, r->context);
    g_source_unref(source);
    g_mutex_lock(&r->done_lock);
    while (!q.done) g_cond_wait(&q.ready, &r->done_lock);
    g_mutex_unlock(&r->done_lock);
    g_mutex_unlock(&r->call_lock);
    g_cond_clear(&q.ready);
    g_free(q.id);
    g_free(q.published);
    if (q.error) {
        wipe(q.result);
        g_propagate_error(error, q.error);
        return NULL;
    }
    return q.result;
}

static gpointer run(gpointer data)
{
    MetiqRemote *r = data;
    g_main_context_push_thread_default(r->context);
    r->session = soup_session_new();
    soup_session_set_proxy_resolver(r->session, NULL);
    g_main_loop_run(r->loop);
    drop_socket(r);
    soup_session_abort(r->session);
    g_clear_object(&r->session);
    g_main_context_pop_thread_default(r->context);
    return NULL;
}

MetiqRemote *remote_new(const char *input, gboolean invite, char **uri, GError **error)
{
    if (uri) *uri = NULL;
    g_autofree char *relay = NULL, *peer = NULL;
    char *token = NULL;
    if (input && strlen(input) <= 8192 && invite && valid_relay(input)) relay = g_strdup(input);
    else if (input && strlen(input) <= 8192 && !invite) {
        g_autoptr(GUri) u = g_uri_parse(input, G_URI_FLAGS_ENCODED_QUERY, NULL);
        if (valid_uri(u, "bunker") && g_uri_get_port(u) == -1 && !*g_uri_get_path(u) &&
            nostr_key_is_valid_public_hex(g_uri_get_host(u))) {
            peer = g_ascii_strdown(g_uri_get_host(u), -1);
            GUriParamsIter iter;
            g_uri_params_iter_init(&iter, g_uri_get_query(u) ? g_uri_get_query(u) : "", -1, "&", G_URI_PARAMS_WWW_FORM);
            g_autoptr(GError) invalid = NULL;
            char *key, *value;
            while (g_uri_params_iter_next(&iter, &key, &value, &invalid)) {
                if (!strcmp(key, "relay") && !relay) relay = g_strdup(value);
                if (!strcmp(key, "secret") && !token) token = g_strdup(value);
                g_free(key);
                wipe(value);
            }
            if (invalid || !valid_relay(relay)) g_clear_pointer(&relay, g_free);
        }
    }
    if (!relay || sodium_init() < 0) {
        wipe(token);
        g_set_error_literal(error, G_IO_ERROR, G_IO_ERROR_INVALID_ARGUMENT,
                            "Enter a valid bunker URI or a secure WebSocket relay");
        return NULL;
    }
    MetiqRemote *r = g_new0(MetiqRemote, 1);
    r->invite = invite;
    r->relay = g_steal_pointer(&relay);
    r->peer = g_steal_pointer(&peer);
    r->token = token ? token : g_strdup("");
    r->since = chat_now() - 60;
    r->secret = nostr_key_generate_private();
    r->client = r->secret ? nostr_key_get_public(r->secret) : NULL;
    if (!r->client || sodium_hex2bin(r->key, 32, r->secret, 64, NULL, NULL, NULL)) {
        remote_free(r);
        g_set_error_literal(error, G_IO_ERROR, G_IO_ERROR_FAILED, "Could not create signer-channel key");
        return NULL;
    }
    if (invite) {
        guint8 random[16];
        randombytes_buf(random, sizeof random);
        wipe(r->token);
        r->token = g_malloc(33);
        sodium_bin2hex(r->token, 33, random, sizeof random);
        sodium_memzero(random, sizeof random);
        g_autofree char *url = g_uri_escape_string(r->relay, NULL, FALSE);
        g_autofree char *perms = g_uri_escape_string(METIQ_SIGNER_PERMISSIONS, NULL, FALSE);
        if (uri) *uri = g_strdup_printf("nostrconnect://%s?relay=%s&secret=%s&perms=%s&name=Metiq",
                                        r->client, url, r->token, perms);
    }
    r->context = g_main_context_new();
    r->loop = g_main_loop_new(r->context, FALSE);
    r->seen = g_hash_table_new_full(g_str_hash, g_str_equal, g_free, NULL);
    g_mutex_init(&r->call_lock);
    g_mutex_init(&r->done_lock);
    r->thread = g_thread_new("metiq-signer-relay", run, r);
    return r;
}

char *remote_pair(MetiqRemote *r, GCancellable *cancel, MetiqSignerAuth auth, gpointer data, GError **error)
{
    char *ack = r->invite ? call(r, NULL, NULL, NULL, cancel, auth, data, error) :
        call(r, "connect", r->peer, r->token, cancel, auth, data, error);
    if (!ack) return NULL;
    gboolean valid = r->invite || !strcmp(ack, "ack") || (*r->token && !strcmp(ack, r->token));
    wipe(ack);
    g_clear_pointer(&r->token, wipe);
    if (!valid) {
        g_set_error_literal(error, G_IO_ERROR, G_IO_ERROR_INVALID_DATA, "Signer returned an invalid pairing acknowledgement");
        return NULL;
    }
    return call(r, "get_public_key", NULL, NULL, cancel, auth, data, error);
}

char *remote_call(MetiqRemote *r, const char *method, const char *a, const char *b)
{
    return call(r, method, a, b, NULL, NULL, NULL, NULL);
}

static gboolean stop(gpointer data)
{
    g_main_loop_quit(data);
    return G_SOURCE_REMOVE;
}

void remote_free(MetiqRemote *r)
{
    if (!r) return;
    if (r->thread) {
        GSource *source = g_idle_source_new();
        g_source_set_callback(source, stop, r->loop, NULL);
        g_source_attach(source, r->context);
        g_source_unref(source);
        g_thread_join(r->thread);
        g_main_loop_unref(r->loop);
        g_main_context_unref(r->context);
        g_hash_table_unref(r->seen);
        g_mutex_clear(&r->call_lock);
        g_mutex_clear(&r->done_lock);
    }
    wipe(r->secret);
    wipe(r->token);
    sodium_memzero(r->key, sizeof r->key);
    g_free(r->client);
    g_free(r->peer);
    g_free(r->relay);
    g_free(r);
}
