#include "wire.h"
#include <nostr/nip44/nip44.h>
#include <nostr/nip59/nip59.h>
#include <sodium.h>
#include <string.h>

static gboolean hex(const char *s, gsize n) {
    return s && strlen(s) == n && strspn(s, "0123456789abcdef") == n;
}

gboolean chat_id(const char *s) {
    return s && *s && strlen(s) <= 128 &&
        strspn(s, "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789._:-") == strlen(s);
}

gboolean chat_input_text(const char *s) {
    if (!s || strlen(s) > 4096 || !g_utf8_validate(s, -1, NULL)) return FALSE;
    for (; *s; s = g_utf8_next_char(s)) {
        gunichar c = g_utf8_get_char(s);
        if (!g_unichar_isspace(c) && c != 0x85) return TRUE;
    }
    return FALSE;
}

NostrEvent *chat_event(int kind, const char *pubkey, gint64 ts, NostrTags *tags, const char *content) {
    NostrEvent *ev = nostr_event_new();
    nostr_event_set_pubkey(ev, pubkey);
    nostr_event_set_kind(ev, kind);
    nostr_event_set_created_at(ev, ts);
    nostr_event_set_tags(ev, tags);
    nostr_event_set_content(ev, content);
    return ev;
}

NostrEvent *chat_parse_event(json_t *obj, gboolean signed_event) {
    const char *id = chat_str(json_object_get(obj, "id"));
    const char *author = chat_str(json_object_get(obj, "pubkey"));
    const char *sig = chat_str(json_object_get(obj, "sig"));
    if (!hex(id, 64) || !hex(author, 64) ||
        (signed_event ? !hex(sig, 128) : json_object_get(obj, "sig") != NULL)) return NULL;
    g_autofree char *data = json_dumps(obj, JSON_COMPACT);
    g_autoptr(NostrEvent) ev = nostr_event_new();
    NostrEventValidationStatus status = signed_event
        ? nostr_event_deserialize_signed(ev, data, NULL)
        : nostr_event_deserialize_unsigned(ev, data, NULL);
    if (status != NOSTR_EVENT_VALIDATION_OK) return NULL;
    status = signed_event ? nostr_event_validate(ev, NULL) : nostr_event_validate_id(ev, NULL);
    return status == NOSTR_EVENT_VALIDATION_OK ? g_steal_pointer(&ev) : NULL;
}

static NostrTags *recipient(const char *pk) {
    return nostr_tags_new(1, nostr_tag_new("p", pk, NULL));
}

gboolean chat_recipient(const NostrEvent *ev, const char *pk) {
    if (nostr_tags_size(ev->tags) != 1) return FALSE;
    NostrTag *t = nostr_tags_get(ev->tags, 0);
    return nostr_tag_size(t) == 2 && !g_strcmp0(nostr_tag_get(t, 0), "p") &&
        !g_strcmp0(nostr_tag_get(t, 1), pk);
}

gboolean chat_sign(const MetiqRelaySigner *signer, NostrEvent *ev) {
    char expected[65];
    return nostr_event_compute_id(ev, expected) == NOSTR_EVENT_VALIDATION_OK &&
        signer->sign(signer->data, ev) && !g_strcmp0(ev->id, expected) &&
        nostr_event_validate(ev, NULL) == NOSTR_EVENT_VALIDATION_OK;
}

json_t *chat_wrap_input(const MetiqRelaySigner *signer, const char *self, const char *daemon,
                        const char *session, const char *mid, const char *text, char id[65]) {
    g_autoptr(json_t) input = json_pack("{s:i,s:s,s:s,s:s}", "v", 1, "message_id", mid,
                                        "session", session, "text", text);
    g_autofree char *payload = json_dumps(input, JSON_COMPACT);
    if (!payload || strlen(payload) > (26 << 10)) return NULL;
    gint64 now = chat_now(), seal_time, wrap_time;
    if (nostr_nip59_randomize_timestamp(now, 48 * 60 * 60, &seal_time) ||
        nostr_nip59_randomize_timestamp(now, 48 * 60 * 60, &wrap_time)) return NULL;
    g_autoptr(NostrEvent) rumor = chat_event(CHAT_INPUT, self, now, recipient(daemon), payload);
    rumor->id = nostr_event_get_id(rumor);
    if (!rumor->id) return NULL;
    g_autofree char *rumor_json = nostr_event_serialize_compact(rumor);
    g_autofree char *encrypted = NULL;
    if (!rumor_json || !signer->encrypt(signer->data, daemon, rumor_json, &encrypted) || !encrypted) return NULL;
    g_autoptr(NostrEvent) seal = chat_event(13, self, seal_time, nostr_tags_new(0), encrypted);
    if (!chat_sign(signer, seal)) return NULL;
    g_autofree char *seal_json = nostr_event_serialize_compact(seal);
    g_autofree char *sk = NULL, *pk = NULL, *outer = NULL;
    if (!seal_json || nostr_nip59_create_ephemeral_key(&sk, &pk)) return NULL;
    guint8 secret[32], peer[32];
    gboolean ok = !sodium_hex2bin(secret, sizeof secret, sk, 64, NULL, NULL, NULL) &&
        !sodium_hex2bin(peer, sizeof peer, daemon, 64, NULL, NULL, NULL) &&
        !nostr_nip44_encrypt_v2(secret, peer, (const guint8 *)seal_json, strlen(seal_json), &outer);
    sodium_memzero(secret, sizeof secret);
    g_autoptr(NostrEvent) wrap = ok ? chat_event(CHAT_WRAP, pk, wrap_time, recipient(daemon), outer) : NULL;
    ok = wrap && nostr_event_sign(wrap, sk) == 0;
    sodium_memzero(sk, 64);
    if (!ok) return NULL;
    g_strlcpy(id, wrap->id, 65);
    g_autofree char *wire = nostr_event_serialize_compact(wrap);
    return wire ? json_loads(wire, JSON_REJECT_DUPLICATES, NULL) : NULL;
}

static json_t *decrypt(const MetiqRelaySigner *signer, const NostrEvent *ev) {
    g_autofree guint8 *plain = NULL;
    gsize n = 0;
    if (!signer->decrypt(signer->data, ev->pubkey, ev->content, &plain, &n) || !plain) return NULL;
    json_t *result = n <= CHAT_MAX_FRAME ? json_loadb((const char *)plain, n, JSON_REJECT_DUPLICATES, NULL) : NULL;
    sodium_memzero(plain, n);
    return result;
}

json_t *chat_unwrap_run(const MetiqRelaySigner *signer, const NostrEvent *wrap, const char *self,
                        const char *daemon, const char *session, gint64 now, char rumor_id[65]) {
    /* Caller already authenticated the outer ID and signature. */
    g_autoptr(json_t) outer = decrypt(signer, wrap);
    g_autoptr(NostrEvent) seal = chat_parse_event(outer, TRUE);
    if (!seal || seal->kind != 13 || nostr_tags_size(seal->tags) || !chat_current(seal->created_at, now) ||
        strcmp(seal->pubkey, daemon)) return NULL;
    g_autoptr(json_t) inner = decrypt(signer, seal);
    g_autoptr(NostrEvent) rumor = chat_parse_event(inner, FALSE);
    if (!rumor || rumor->kind != CHAT_RUN || strcmp(rumor->pubkey, seal->pubkey) ||
        !chat_recipient(rumor, self) || !chat_current(rumor->created_at, now) ||
        strlen(rumor->content) > (26 << 10)) return NULL;
    g_autoptr(json_t) run = json_loads(rumor->content, JSON_REJECT_DUPLICATES, NULL);
    const char *mid, *sid, *rid, *state, *text;
    json_int_t seq;
    int version;
    json_t *v = json_object_get(run, "v");
    if (json_integer_value(v) != 1 ||
        json_unpack(run, "{s:i,s:s,s:s,s:s,s:I,s:s,s:s!}", "v", &version,
                    "message_id", &mid, "session", &sid, "run_id", &rid, "seq", &seq,
                    "state", &state, "text", &text) || !chat_id(mid) || strcmp(sid, session) ||
        !chat_id(rid) || seq < 1 || seq > 9007199254740991LL || strlen(text) > 4096) return NULL;
    if (!strcmp(state, "status") || !strcmp(state, "aborted") || !strcmp(state, "error")) {
        if (*text) return NULL;
    } else if (strcmp(state, "delta") && strcmp(state, "final")) return NULL;
    g_strlcpy(rumor_id, rumor->id, 65);
    return g_steal_pointer(&run);
}
