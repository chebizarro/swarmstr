#include <jansson.h>
#include <nostr-event.h>
#include <nostr-keys.h>
#include <nostr/nip17/nip17.h>
#include <nostr/nip44/nip44.h>
#include <nostr/nip59/nip59.h>
#include <openssl/crypto.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

static const char *field(const json_t *obj, const char *name)
{
    const char *s = json_string_value(json_object_get(obj, name));
    if (!s) { fprintf(stderr, "missing string: %s\n", name); exit(2); }
    return s;
}

static int exact_plain(const char *secret, const json_t *ev, const char *plain)
{
    long n = 0, m = 0;
    unsigned char *sk = OPENSSL_hexstr2buf(secret, &n);
    unsigned char *pk = OPENSSL_hexstr2buf(field(ev, "pubkey"), &m);
    unsigned char *out = NULL;
    size_t len = 0;
    int ok = sk && pk && n == 32 && m == 32 &&
        !nostr_nip44_decrypt_v2(sk, pk, field(ev, "content"), &out, &len) &&
        len == strlen(plain) && !memcmp(out, plain, len);
    OPENSSL_free(sk);
    OPENSSL_free(pk);
    free(out);
    return ok;
}

static int recipient_tag(const json_t *ev, const char *pk)
{
    json_t *tags = json_object_get(ev, "tags"), *tag;
    size_t i;
    json_array_foreach(tags, i, tag) {
        if (json_array_size(tag) >= 2 &&
            json_is_string(json_array_get(tag, 0)) && json_is_string(json_array_get(tag, 1)) &&
            !strcmp(json_string_value(json_array_get(tag, 0)), "p") &&
            !strcmp(json_string_value(json_array_get(tag, 1)), pk)) return 1;
    }
    return 0;
}

static int check(const json_t *row, const char *sk, const char *pk, const char *sender, int64_t now)
{
    const char *name = field(row, "name"), *reject = field(row, "reject_at");
    const char *profile = field(row, "profile");
    const char *seal_json = field(row, "seal_json"), *rumor_json = field(row, "rumor_json");
    json_t *wrap_obj = json_object_get(row, "wrap");
    json_t *seal_obj = json_loads(seal_json, JSON_REJECT_DUPLICATES, NULL);
    json_t *rumor_obj = json_loads(rumor_json, JSON_REJECT_DUPLICATES, NULL);
    char *wrap_json = json_dumps(wrap_obj, JSON_COMPACT);
    NostrEvent *wrap = nostr_event_new(), *seal = NULL;
    NostrEvent *rumor = nostr_event_new();
    int ok = wrap && wrap_json && rumor && seal_obj && rumor_obj &&
        exact_plain(sk, wrap_obj, seal_json) && exact_plain(sk, seal_obj, rumor_json) &&
        nostr_event_deserialize_unsigned(rumor, rumor_json, NULL) == NOSTR_EVENT_VALIDATION_OK &&
        nostr_event_validate_id(rumor, NULL) == NOSTR_EVENT_VALIDATION_OK;
    if (!ok) goto done;
    int kind = !strcmp(profile, "nip17") ? 14 : !strcmp(profile, "chat_input") ? 1450 :
        !strcmp(profile, "chat_run") ? 1451 : -1;
    ok = rumor->kind == kind &&
        recipient_tag(rumor_obj, pk) == !!strcmp(reject, "rumor_recipient") &&
        !strcmp(field(seal_obj, "pubkey"), sender) &&
        !!strcmp(field(seal_obj, "pubkey"), rumor->pubkey) == !strcmp(reject, "rumor_author") &&
        (json_array_size(json_object_get(seal_obj, "tags")) != 0) == !strcmp(reject, "seal_tags");
    if (!ok) goto done;

    ok = nostr_event_deserialize_signed(wrap, wrap_json, NULL) == NOSTR_EVENT_VALIDATION_OK &&
        nostr_event_validate_id(wrap, NULL) == NOSTR_EVENT_VALIDATION_OK;
    if (!ok) goto done;
    char *wrap_recipient = nostr_nip59_get_recipient(wrap);
    char *ephemeral = nostr_key_get_public(field(row, "ephemeral_secret"));
    ok = wrap_recipient && !strcmp(wrap_recipient, pk) && ephemeral && !strcmp(ephemeral, wrap->pubkey) &&
        wrap->kind == 1059 && wrap->created_at <= now && wrap->created_at >= now - 2 * 86400 &&
        nostr_nip59_validate_gift_wrap(wrap) == !!strcmp(reject, "wrap_signature");
    free(wrap_recipient);
    free(ephemeral);
    if (!ok || !strcmp(reject, "wrap_signature")) goto done;
    seal = nostr_nip59_unwrap(wrap, sk);
    ok = !strcmp(reject, "seal_signature") ? seal == NULL :
        seal && seal->kind == 13 && !strcmp(seal->id, field(seal_obj, "id"));
    if (ok && kind == 14) {
        char *content = NULL, *author = NULL;
        int rc = nostr_nip17_decrypt_dm(wrap, sk, &content, &author);
        // Compare to the shared strict envelope, not Go's author normalization.
        ok = *reject ? rc != 0 : rc == 0 && content && author &&
            !strcmp(content, rumor->content) && !strcmp(author, sender);
        if (*reject && !rc) fprintf(stderr, "%s: NIP-17 accepted a strict-envelope negative\n", name);
        free(author);
        free(content);
    }

done:
    printf("shared %s %s\n", name, ok ? "PASS" : "FAIL");
    if (seal) nostr_event_free(seal);
    if (wrap) nostr_event_free(wrap);
    if (rumor) nostr_event_free(rumor);
    free(wrap_json);
    json_decref(seal_obj);
    json_decref(rumor_obj);
    return ok;
}

int main(int argc, char **argv)
{
    if (argc != 2) return 2;
    json_t *doc = json_load_file(argv[1], JSON_REJECT_DUPLICATES, NULL);
    json_t *cases = json_object_get(doc, "cases"), *row;
    if (json_integer_value(json_object_get(doc, "schema_version")) != 1 || !json_array_size(cases)) {
        fputs("invalid or empty private-message vectors\n", stderr);
        json_decref(doc);
        return 2;
    }
    const char *sk = field(doc, "recipient_secret");
    char *pk = nostr_key_get_public(sk), *sender = nostr_key_get_public(field(doc, "sender_secret"));
    int ok = pk && sender;
    size_t i;
    int64_t now = json_integer_value(json_object_get(doc, "now"));
    if (ok) json_array_foreach(cases, i, row) { ok &= check(row, sk, pk, sender, now); }
    free(sender);
    free(pk);
    json_decref(doc);
    return ok ? 0 : 1;
}
