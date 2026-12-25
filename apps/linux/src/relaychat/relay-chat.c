#include "wire.h"
#include <libsoup/soup.h>
#include <nostr-keys.h>
#include <sodium.h>
#include <string.h>

#define DISCOVERY_SUB "metiq-relays"
#define CHAT_SUB "metiq-chat"
#define RELAY_LIMIT 4
#define TURN_LIMIT 1024
#define EVENT_LIMIT 4096
/* Until swarmstr-uzwv reserves both kinds, no production entry point opens a relay. */
#define KINDS_REGISTERED FALSE

typedef enum { DISCOVER, DISCOVERED, SELECTED, DISABLED } Phase;
typedef struct {
    MetiqRelayChat *chat;
    char *url;
    Phase phase;
    gboolean authorized, live;
    const char *sub;
    char auth_id[65];
    guint backoff;
    GSource *timer;
    GCancellable *cancel;
    SoupWebsocketConnection *ws;
    NostrEvent *relay_list;
} Relay;

typedef struct {
    Relay *ack_relay;
    char event_id[65];
    char *run_id;
    guint64 seq;
    gboolean terminal;
} Turn;

struct _MetiqRelayChat {
    GObject parent;
    MetiqRelaySigner signer;
    MetiqRelayCallbacks cb;
    char *self, *daemon, *session;
    GMainContext *context;
    SoupSession *http;
    Relay relays[RELAY_LIMIT];
    guint n_relays;
    gboolean started, stopped;
    GHashTable *turns, *seen;
    GQueue seen_order;
};

G_DEFINE_TYPE(MetiqRelayChat, metiq_relay_chat, G_TYPE_OBJECT)

static void connect_relay(Relay *);
static void select_relays(MetiqRelayChat *);
static void fail_relay(Relay *, MetiqRelayNotice, const char *, gboolean);

static void notify(Relay *r, MetiqRelayNotice what, const char *mid, const char *reason) {
    MetiqRelayChat *c = r->chat;
    if (!c->stopped && c->cb.notice) c->cb.notice(c, what, r->url, mid, reason, NULL, c->cb.data);
}

static void send_frame(Relay *r, json_t *frame) {
    g_autofree char *wire = frame ? json_dumps(frame, JSON_COMPACT) : NULL;
    if (wire && r->ws && soup_websocket_connection_get_state(r->ws) == SOUP_WEBSOCKET_STATE_OPEN)
        soup_websocket_connection_send_text(r->ws, wire);
    json_decref(frame);
}

static void close_sub(Relay *r) {
    if (r->sub) send_frame(r, json_pack("[s,s]", "CLOSE", r->sub));
    r->sub = NULL;
}

static void clear_timer(Relay *r) {
    if (!r->timer) return;
    g_source_destroy(r->timer);
    g_clear_pointer(&r->timer, g_source_unref);
}

static void disconnect(Relay *r) {
    clear_timer(r);
    if (r->cancel) g_cancellable_cancel(r->cancel);
    g_clear_object(&r->cancel);
    r->authorized = r->live = FALSE;
    r->auth_id[0] = 0;
    if (!r->ws) return;
    g_signal_handlers_disconnect_by_data(r->ws, r);
    close_sub(r);
    if (soup_websocket_connection_get_state(r->ws) == SOUP_WEBSOCKET_STATE_OPEN)
        soup_websocket_connection_close(r->ws, SOUP_WEBSOCKET_CLOSE_NORMAL, NULL);
    g_clear_object(&r->ws);
}

void metiq_relay_chat_stop(MetiqRelayChat *c) {
    c->stopped = TRUE;
    for (guint i = 0; i < c->n_relays; ++i) disconnect(&c->relays[i]);
}

static void dispose(GObject *obj) {
    MetiqRelayChat *c = METIQ_RELAY_CHAT(obj);
    metiq_relay_chat_stop(c);
    g_clear_object(&c->http);
    G_OBJECT_CLASS(metiq_relay_chat_parent_class)->dispose(obj);
}

static void finalize(GObject *obj) {
    MetiqRelayChat *c = METIQ_RELAY_CHAT(obj);
    for (guint i = 0; i < c->n_relays; ++i) {
        g_free(c->relays[i].url);
        nostr_event_free(c->relays[i].relay_list);
    }
    g_free(c->self);
    g_free(c->daemon);
    g_free(c->session);
    g_hash_table_unref(c->turns);
    g_queue_clear(&c->seen_order);
    g_hash_table_unref(c->seen);
    g_main_context_unref(c->context);
    G_OBJECT_CLASS(metiq_relay_chat_parent_class)->finalize(obj);
}

static void free_turn(gpointer p) {
    Turn *t = p;
    g_free(t->run_id);
    g_free(t);
}

static void metiq_relay_chat_class_init(MetiqRelayChatClass *klass) {
    G_OBJECT_CLASS(klass)->dispose = dispose;
    G_OBJECT_CLASS(klass)->finalize = finalize;
}

static void metiq_relay_chat_init(MetiqRelayChat *c) {
    c->context = g_main_context_ref_thread_default();
    c->http = soup_session_new_with_options("timeout", 10u, NULL);
    soup_session_set_proxy_resolver(c->http, NULL);
    soup_session_remove_feature_by_type(c->http, SOUP_TYPE_WEBSOCKET_EXTENSION_MANAGER);
    c->turns = g_hash_table_new_full(g_str_hash, g_str_equal, g_free, free_turn);
    c->seen = g_hash_table_new_full(g_str_hash, g_str_equal, g_free, NULL);
}

static gboolean url_allowed(const char *url, gboolean fixture) {
    g_autoptr(GUri) u = g_uri_parse(url, G_URI_FLAGS_NONE, NULL);
    if (!u || g_uri_get_userinfo(u) || g_uri_get_fragment(u) || !g_uri_get_host(u) || !*g_uri_get_host(u)) return FALSE;
    return fixture ? g_str_has_prefix(url, "ws://") && !strcmp(g_uri_get_host(u), "127.0.0.1")
                   : g_str_has_prefix(url, "wss://");
}

static MetiqRelayChat *new_client(const char *self, const char *daemon, const char *session,
                                  const char *const *urls, const MetiqRelaySigner *signer,
                                  const MetiqRelayCallbacks *callbacks, gboolean fixture, GError **err) {
    if (!fixture && !KINDS_REGISTERED) {
        g_set_error_literal(err, G_IO_ERROR, G_IO_ERROR_NOT_SUPPORTED, "relay chat kinds not registered");
        return NULL;
    }
    if (sodium_init() < 0 || !self || !daemon || strlen(self) != 64 || strlen(daemon) != 64 ||
        strspn(self, "0123456789abcdef") != 64 || strspn(daemon, "0123456789abcdef") != 64 ||
        !nostr_key_is_valid_public_hex(self) || !nostr_key_is_valid_public_hex(daemon) ||
        !chat_id(session) || !urls || !urls[0] || !signer || !signer->sign || !signer->encrypt || !signer->decrypt) goto invalid;
    for (guint i = 0; urls[i]; ++i) {
        if (i == RELAY_LIMIT || !url_allowed(urls[i], fixture)) goto invalid;
        for (guint j = 0; j < i; ++j) if (!strcmp(urls[i], urls[j])) goto invalid;
    }
    MetiqRelayChat *c = g_object_new(METIQ_TYPE_RELAY_CHAT, NULL);
    c->self = g_strdup(self);
    c->daemon = g_strdup(daemon);
    c->session = g_strdup(session);
    c->signer = *signer;
    if (callbacks) c->cb = *callbacks;
    for (; urls[c->n_relays]; ++c->n_relays) {
        Relay *r = &c->relays[c->n_relays];
        r->chat = c;
        r->url = g_strdup(urls[c->n_relays]);
        r->backoff = 250;
    }
    return c;
invalid:
    g_set_error_literal(err, G_IO_ERROR, G_IO_ERROR_INVALID_ARGUMENT, "invalid relay chat pairing or signer");
    return NULL;
}

MetiqRelayChat *metiq_relay_chat_new(const char *self, const char *daemon, const char *session,
                                    const char *const *urls, const MetiqRelaySigner *signer,
                                    const MetiqRelayCallbacks *callbacks, GError **err) {
    return new_client(self, daemon, session, urls, signer, callbacks, FALSE, err);
}

#ifdef METIQ_RELAY_FIXTURE
MetiqRelayChat *chat_fixture_new(const char *self, const char *daemon, const char *session,
                                 const char *const *urls, const MetiqRelaySigner *signer,
                                 const MetiqRelayCallbacks *callbacks, GError **err) {
    return new_client(self, daemon, session, urls, signer, callbacks, TRUE, err);
}
#endif

static gboolean retry(gpointer p) {
    Relay *r = p;
    g_autoptr(MetiqRelayChat) hold = g_object_ref(r->chat);
    clear_timer(r);
    g_main_context_push_thread_default(hold->context);
    connect_relay(r);
    g_main_context_pop_thread_default(hold->context);
    return G_SOURCE_REMOVE;
}

static gboolean deadline(gpointer p) {
    Relay *r = p;
    g_autoptr(MetiqRelayChat) hold = g_object_ref(r->chat);
    fail_relay(r, METIQ_RELAY_OFFLINE, "relay handshake or discovery deadline", TRUE);
    return G_SOURCE_REMOVE;
}

static void set_timer(Relay *r, guint ms, GSourceFunc func) {
    clear_timer(r);
    r->timer = g_timeout_source_new(ms);
    g_source_set_callback(r->timer, func, r, NULL);
    g_source_attach(r->timer, r->chat->context);
}

static void fail_relay_with_parameter(Relay *r, MetiqRelayNotice why, const char *reason,
                                      gboolean retryable, const char *parameter) {
    MetiqRelayChat *c = r->chat;
    gboolean reconnect = retryable && r->phase == SELECTED;
    disconnect(r);
    if (!reconnect) r->phase = DISABLED;
    /* Snapshot keys before callbacks: they may send via a different relay. */
    g_autoptr(GPtrArray) unknown = g_ptr_array_new();
    GHashTableIter it;
    gpointer key, value;
    g_hash_table_iter_init(&it, c->turns);
    while (g_hash_table_iter_next(&it, &key, &value)) {
        Turn *t = value;
        if (t->ack_relay != r) continue;
        t->ack_relay = NULL;
        g_ptr_array_add(unknown, key);
    }
    for (guint i = 0; i < unknown->len; ++i)
        notify(r, METIQ_RELAY_PUBLISH_UNKNOWN, unknown->pdata[i], reason);
    if (!c->stopped && c->cb.notice) c->cb.notice(c, why, r->url, NULL, reason, parameter, c->cb.data);
    if (c->stopped) return;
    if (reconnect) {
        set_timer(r, r->backoff, retry);
        r->backoff = MIN(r->backoff * 2, 30000u);
    } else select_relays(c);
}

static void fail_relay(Relay *r, MetiqRelayNotice why, const char *reason, gboolean retryable) {
    fail_relay_with_parameter(r, why, reason, retryable, NULL);
}

static void subscribe(Relay *r) {
    if (r->sub || !r->authorized) return;
    MetiqRelayChat *c = r->chat;
    if (r->phase == DISCOVER) {
        r->sub = DISCOVERY_SUB;
        send_frame(r, json_pack("[s,s,{s:[i],s:[s],s:i}]", "REQ", r->sub,
                               "kinds", 10002, "authors", c->daemon, "limit", 1));
    } else if (r->phase == SELECTED) {
        r->sub = CHAT_SUB;
        send_frame(r, json_pack("[s,s,{s:[i],s:[s],s:I,s:i}]", "REQ", r->sub,
                                "kinds", CHAT_WRAP, "#p", c->self,
                                "since", (json_int_t)(chat_now() - CHAT_HISTORY), "limit", 256));
        notify(r, METIQ_RELAY_BACKFILL, NULL, NULL);
    }
}

static gboolean later(const NostrEvent *a, const NostrEvent *b) {
    return a && (!b || a->created_at > b->created_at ||
                 (a->created_at == b->created_at && strcmp(a->id, b->id) < 0));
}

static gboolean inbox(const NostrEvent *list, const char *url) {
    if (!list) return FALSE;
    for (gsize i = 0; i < nostr_tags_size(list->tags); ++i) {
        NostrTag *t = nostr_tags_get(list->tags, i);
        gsize n = nostr_tag_size(t);
        if ((n == 2 || (n == 3 && !g_strcmp0(nostr_tag_get(t, 2), "read"))) &&
            !g_strcmp0(nostr_tag_get(t, 0), "r") && !g_strcmp0(nostr_tag_get(t, 1), url)) return TRUE;
    }
    return FALSE;
}

static void select_relays(MetiqRelayChat *c) {
    NostrEvent *best = NULL;
    for (guint i = 0; i < c->n_relays; ++i) {
        Relay *r = &c->relays[i];
        if (r->phase == DISCOVER) return;
        if (r->phase == DISCOVERED && later(r->relay_list, best)) best = r->relay_list;
    }
    for (guint i = 0; i < c->n_relays && !c->stopped; ++i) {
        Relay *r = &c->relays[i];
        if (r->phase != DISCOVERED) continue;
        if (inbox(best, r->url)) {
            r->phase = SELECTED;
            subscribe(r);
        } else {
            r->phase = DISABLED;
            disconnect(r);
            notify(r, METIQ_RELAY_INELIGIBLE, NULL, "not in the latest verified daemon inbox list");
        }
    }
}

static gboolean remember(MetiqRelayChat *c, const char *id) {
    if (g_hash_table_contains(c->seen, id)) return FALSE;
    char *key = g_strdup(id);
    g_hash_table_add(c->seen, key);
    g_queue_push_tail(&c->seen_order, key);
    if (c->seen_order.length > EVENT_LIMIT) g_hash_table_remove(c->seen, g_queue_pop_head(&c->seen_order));
    return TRUE;
}

static void run_event(Relay *r, NostrEvent *evt) {
    MetiqRelayChat *c = r->chat;
    gint64 now = chat_now();
    if (evt->kind != CHAT_WRAP || !chat_recipient(evt, c->self) || !chat_current(evt->created_at, now) ||
        !remember(c, evt->id)) return;
    char rumor_id[65];
    g_autoptr(json_t) run = chat_unwrap_run(&c->signer, evt, c->self, c->daemon, c->session, now, rumor_id);
    if (!run || !remember(c, rumor_id)) return;
    MetiqRelayRun snap = {
        .message_id = chat_str(json_object_get(run, "message_id")),
        .run_id = chat_str(json_object_get(run, "run_id")),
        .state = chat_str(json_object_get(run, "state")),
        .text = chat_str(json_object_get(run, "text")),
        .seq = (guint64)json_integer_value(json_object_get(run, "seq")),
        .backfill = !r->live,
    };
    Turn *t = g_hash_table_lookup(c->turns, snap.message_id);
    gboolean terminal = strcmp(snap.state, "status") && strcmp(snap.state, "delta");
    if (!t || t->terminal || (t->run_id && strcmp(t->run_id, snap.run_id)) ||
        (!terminal && snap.seq <= t->seq)) return;
    if (!t->run_id) t->run_id = g_strdup(snap.run_id);
    t->seq = snap.seq;
    t->terminal = terminal;
    if (c->cb.run) c->cb.run(c, &snap, c->cb.data);
}

static void auth(Relay *r, const char *challenge) {
    MetiqRelayChat *c = r->chat;
    r->authorized = FALSE;
    if (!challenge || !*challenge || strlen(challenge) > 1024) {
        fail_relay(r, METIQ_RELAY_AUTH_REJECTED, "invalid AUTH challenge", FALSE);
        return;
    }
    g_autoptr(NostrEvent) ev = chat_event(22242, c->self, chat_now(),
        nostr_tags_new(2, nostr_tag_new("relay", r->url, NULL), nostr_tag_new("challenge", challenge, NULL)), "");
    if (!chat_sign(&c->signer, ev)) {
        fail_relay(r, METIQ_RELAY_AUTH_REJECTED, "signer refused or changed AUTH", FALSE);
        return;
    }
    g_autofree char *wire = nostr_event_serialize_compact(ev);
    json_t *obj = wire ? json_loads(wire, JSON_REJECT_DUPLICATES, NULL) : NULL;
    if (!obj) {
        fail_relay(r, METIQ_RELAY_AUTH_REJECTED, "unable to encode AUTH", FALSE);
        return;
    }
    g_strlcpy(r->auth_id, ev->id, sizeof r->auth_id);
    if (!r->timer) set_timer(r, 10000, deadline);
    send_frame(r, json_pack("[s,o]", "AUTH", obj));
}

static void relay_ok(Relay *r, json_t *frame, const char *id) {
    json_t *ok = json_array_get(frame, 2);
    const char *reason = chat_str(json_array_get(frame, 3));
    if (!json_is_boolean(ok) || !reason) return;
    if (*r->auth_id && !strcmp(id, r->auth_id)) {
        r->auth_id[0] = 0;
        if (!json_is_true(ok)) {
            fail_relay(r, METIQ_RELAY_AUTH_REJECTED, reason, FALSE);
            return;
        }
        r->authorized = TRUE;
        if (r->phase != DISCOVER) clear_timer(r);
        subscribe(r);
        return;
    }
    GHashTableIter it;
    gpointer key, value;
    g_hash_table_iter_init(&it, r->chat->turns);
    while (g_hash_table_iter_next(&it, &key, &value)) {
        Turn *t = value;
        if (t->ack_relay != r || strcmp(t->event_id, id)) continue;
        t->ack_relay = NULL;
        notify(r, json_is_true(ok) ? METIQ_RELAY_PUBLISH_OK : METIQ_RELAY_PUBLISH_REJECTED, key, reason);
        return;
    }
}

static gboolean policy_closed(const char *s) {
    const char *colon = strchr(s, ':');
    size_t n = colon ? (size_t)(colon - s) : strlen(s);
    return (n == 10 && !strncmp(s, "restricted", n)) || (n == 7 && !strncmp(s, "blocked", n)) ||
           (n == 7 && !strncmp(s, "invalid", n));
}

static void message(SoupWebsocketConnection *ws, gint type, GBytes *bytes, gpointer p) {
    Relay *r = p;
    g_autoptr(MetiqRelayChat) c = g_object_ref(r->chat);
    if (c->stopped || ws != r->ws || type != SOUP_WEBSOCKET_DATA_TEXT) return;
    gsize n;
    const char *s = g_bytes_get_data(bytes, &n);
    if (n > CHAT_MAX_FRAME) return;
    g_autoptr(json_t) f = json_loadb(s, n, JSON_REJECT_DUPLICATES, NULL);
    const char *verb = chat_str(json_array_get(f, 0)), *arg = chat_str(json_array_get(f, 1));
    if (!verb || !arg) return;
    if (!strcmp(verb, "AUTH") && json_array_size(f) == 2) auth(r, arg);
    else if (!strcmp(verb, "OK") && json_array_size(f) >= 4) relay_ok(r, f, arg);
    else if (r->sub && !strcmp(arg, r->sub)) {
        if (!strcmp(verb, "CLOSED")) {
            const char *reason = chat_str(json_array_get(f, 2));
            if (!reason || json_array_size(f) > 4) return;
            json_t *extra = json_array_get(f, 3);
            g_autofree char *parameter = extra ? json_dumps(extra, JSON_COMPACT | JSON_ENCODE_ANY) : NULL;
            r->sub = NULL;
            fail_relay_with_parameter(r, METIQ_RELAY_CLOSED, reason, !policy_closed(reason), parameter);
        } else if (r->authorized && !strcmp(verb, "EOSE") && json_array_size(f) == 2) {
            if (r->phase == DISCOVER) {
                close_sub(r);
                clear_timer(r);
                r->phase = DISCOVERED;
                select_relays(c);
            } else if (!r->live) {
                r->live = TRUE;
                r->backoff = 250;
                notify(r, METIQ_RELAY_LIVE, NULL, NULL);
            }
        } else if (r->authorized && !strcmp(verb, "EVENT") && json_array_size(f) == 3) {
            g_autoptr(NostrEvent) ev = chat_parse_event(json_array_get(f, 2), TRUE);
            if (!ev) return;
            if (r->phase == DISCOVER) {
                if (ev->kind == 10002 && !strcmp(ev->pubkey, c->daemon) && ev->created_at >= 0 &&
                    ev->created_at <= chat_now() + 300 && later(ev, r->relay_list)) {
                    nostr_event_free(r->relay_list);
                    r->relay_list = g_steal_pointer(&ev);
                }
            } else if (r->phase == SELECTED) run_event(r, ev);
        }
    }
}

static void closed(SoupWebsocketConnection *ws, gpointer p) {
    Relay *r = p;
    g_autoptr(MetiqRelayChat) hold = g_object_ref(r->chat);
    if (r->ws == ws) fail_relay(r, METIQ_RELAY_OFFLINE, "websocket disconnected", TRUE);
}

static void connected(GObject *session, GAsyncResult *res, gpointer p) {
    Relay *r = p;
    g_autoptr(MetiqRelayChat) c = r->chat; /* async reference */
    g_autoptr(SoupWebsocketConnection) ws = soup_session_websocket_connect_finish(SOUP_SESSION(session), res, NULL);
    if (c->stopped || r->phase == DISABLED) {
        if (ws) soup_websocket_connection_close(ws, SOUP_WEBSOCKET_CLOSE_NORMAL, NULL);
        return;
    }
    if (!ws) {
        fail_relay(r, METIQ_RELAY_OFFLINE, "websocket connect failed", TRUE);
        return;
    }
    r->ws = g_steal_pointer(&ws);
    soup_websocket_connection_set_max_incoming_payload_size(r->ws, CHAT_MAX_FRAME);
    g_signal_connect(r->ws, "message", G_CALLBACK(message), r);
    g_signal_connect(r->ws, "closed", G_CALLBACK(closed), r);
    if (!r->timer) set_timer(r, 10000, deadline);
}

static void connect_relay(Relay *r) {
    g_autoptr(SoupMessage) msg = soup_message_new("GET", r->url);
    if (!msg) { fail_relay(r, METIQ_RELAY_OFFLINE, "invalid websocket URL", FALSE); return; }
    soup_message_add_flags(msg, SOUP_MESSAGE_NO_REDIRECT);
    if (!r->cancel) r->cancel = g_cancellable_new();
    g_object_ref(r->chat);
    soup_session_websocket_connect_async(r->chat->http, msg, NULL, NULL, G_PRIORITY_DEFAULT,
                                         r->cancel, connected, r);
}

static gboolean capabilities(const char *body, gsize n) {
    g_autoptr(json_t) info = json_loadb(body, n, JSON_REJECT_DUPLICATES, NULL);
    json_t *lim = json_object_get(info, "limitation"), *nip;
    if (!json_is_true(json_object_get(lim, "auth_required"))) return FALSE;
    json_t *payment = json_object_get(lim, "payment_required");
    if (payment && !json_is_false(payment)) return FALSE;
    gboolean n42 = FALSE, n59 = FALSE;
    size_t i;
    json_array_foreach(json_object_get(info, "supported_nips"), i, nip) {
        n42 |= json_integer_value(nip) == 42;
        n59 |= json_integer_value(nip) == 59;
    }
    return n42 && n59;
}

typedef struct { Relay *relay; char buf[32769]; } Metadata;

static void metadata_read(GObject *stream, GAsyncResult *res, gpointer p) {
    g_autofree Metadata *m = p;
    Relay *r = m->relay;
    g_autoptr(MetiqRelayChat) c = r->chat;
    gsize n;
    gboolean ok = g_input_stream_read_all_finish(G_INPUT_STREAM(stream), res, &n, NULL);
    if (c->stopped || r->phase != DISCOVER) return;
    if (!ok || n >= sizeof m->buf || !capabilities(m->buf, n)) {
        fail_relay(r, METIQ_RELAY_INELIGIBLE, "relay does not satisfy NIP-11 policy", FALSE);
        return;
    }
    connect_relay(r);
}

static void metadata_headers(GObject *session, GAsyncResult *res, gpointer p) {
    Relay *r = p;
    g_autoptr(MetiqRelayChat) c = r->chat;
    g_autoptr(GInputStream) stream = soup_session_send_finish(SOUP_SESSION(session), res, NULL);
    if (c->stopped || r->phase != DISCOVER) return;
    SoupMessage *msg = soup_session_get_async_result_message(SOUP_SESSION(session), res);
    if (!stream || !msg || soup_message_get_status(msg) != SOUP_STATUS_OK) {
        fail_relay(r, METIQ_RELAY_INELIGIBLE, "NIP-11 HTTP request failed", FALSE);
        return;
    }
    Metadata *m = g_new0(Metadata, 1);
    m->relay = r;
    g_object_ref(c);
    g_input_stream_read_all_async(stream, m->buf, sizeof m->buf, G_PRIORITY_DEFAULT,
                                  r->cancel, metadata_read, m);
}

void metiq_relay_chat_start(MetiqRelayChat *c) {
    g_autoptr(MetiqRelayChat) hold = g_object_ref(c);
    if (c->started || c->stopped) return;
    c->started = TRUE;
    for (guint i = 0; i < c->n_relays && !c->stopped; ++i) {
        Relay *r = &c->relays[i];
        g_autofree char *url = g_strconcat(g_str_has_prefix(r->url, "wss:") ? "https" : "http",
                                           strchr(r->url, ':'), NULL);
        g_autoptr(SoupMessage) msg = soup_message_new("GET", url);
        if (!msg) { fail_relay(r, METIQ_RELAY_INELIGIBLE, "invalid NIP-11 URL", FALSE); continue; }
        soup_message_add_flags(msg, SOUP_MESSAGE_NO_REDIRECT);
        soup_message_headers_replace(soup_message_get_request_headers(msg), "Accept", "application/nostr+json");
        r->cancel = g_cancellable_new();
        set_timer(r, 10000, deadline);
        g_object_ref(c);
        soup_session_send_async(c->http, msg, G_PRIORITY_DEFAULT, r->cancel, metadata_headers, r);
    }
}

char *metiq_relay_chat_send(MetiqRelayChat *c, const char *text, GError **err) {
    if (!chat_input_text(text)) {
        g_set_error_literal(err, G_IO_ERROR, G_IO_ERROR_INVALID_ARGUMENT, "invalid chat text");
        return NULL;
    }
    if (g_hash_table_size(c->turns) >= TURN_LIMIT) {
        g_set_error_literal(err, G_IO_ERROR, G_IO_ERROR_NO_SPACE, "chat session turn limit reached");
        return NULL;
    }
    for (guint i = 0; i < c->n_relays && !c->stopped; ++i) {
        Relay *r = &c->relays[i];
        if (r->phase != SELECTED || !r->authorized || !r->sub || !r->ws ||
            soup_websocket_connection_get_state(r->ws) != SOUP_WEBSOCKET_STATE_OPEN) continue;
        g_autofree char *mid = g_uuid_string_random();
        Turn *t = g_new0(Turn, 1);
        json_t *event = chat_wrap_input(&c->signer, c->self, c->daemon, c->session, mid, text, t->event_id);
        if (!event) {
            free_turn(t);
            g_set_error_literal(err, G_IO_ERROR, G_IO_ERROR_FAILED, "unable to sign or encrypt chat input");
            return NULL;
        }
        t->ack_relay = r;
        g_hash_table_insert(c->turns, g_strdup(mid), t);
        send_frame(r, json_pack("[s,o]", "EVENT", event));
        return g_steal_pointer(&mid);
    }
    g_set_error_literal(err, G_IO_ERROR, G_IO_ERROR_NOT_CONNECTED, "no authorized chat subscription");
    return NULL;
}
