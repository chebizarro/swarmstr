#include "wire.h"
#include <nostr-keys.h>
#include <nostr/nip44/nip44.h>
#include <sodium.h>
#include <string.h>

static const char *str(const json_t *obj, const char *field) {
    const char *s = chat_str(json_object_get(obj, field));
    g_assert_nonnull(s);
    return s;
}

static gboolean decrypt(gpointer sk, const char *author, const char *cipher, guint8 **out, gsize *len) {
    guint8 peer[32];
    return !sodium_hex2bin(peer, sizeof peer, author, strlen(author), NULL, NULL, NULL) &&
        !nostr_nip44_decrypt_v2(sk, peer, cipher, out, len);
}

static void check_plain(guint8 sk[32], json_t *event, const char *expected) {
    g_autofree guint8 *plain = NULL;
    gsize len;
    g_assert_true(decrypt(sk, str(event, "pubkey"), str(event, "content"), &plain, &len));
    g_assert_cmpmem(plain, len, expected, strlen(expected));
}

int main(int argc, char **argv) {
    g_assert_cmpint(argc, ==, 2);
    g_assert_cmpint(sodium_init(), >=, 0);
    g_autoptr(json_t) doc = json_load_file(argv[1], JSON_REJECT_DUPLICATES, NULL);
    g_assert_nonnull(doc);
    g_assert_cmpint(json_integer_value(json_object_get(doc, "schema_version")), ==, 1);
    gint64 now = json_integer_value(json_object_get(doc, "now"));
    const char *secret = str(doc, "recipient_secret");
    g_autofree char *recipient = nostr_key_get_public(secret);
    g_autofree char *sender = nostr_key_get_public(str(doc, "sender_secret"));
    g_assert_nonnull(recipient);
    g_assert_nonnull(sender);
    guint8 sk[32];
    g_assert_cmpint(sodium_hex2bin(sk, sizeof sk, secret, strlen(secret), NULL, NULL, NULL), ==, 0);
    MetiqRelaySigner signer = {.data = sk, .decrypt = decrypt};
    json_t *cases = json_object_get(doc, "cases"), *row;
    g_assert_cmpuint(json_array_size(cases), >, 0);
    size_t i;
    json_array_foreach(cases, i, row) {
        g_print("%s\n", str(row, "name"));
        const char *profile = str(row, "profile"), *reject = str(row, "reject_at");
        const char *seal_json = str(row, "seal_json"), *rumor_json = str(row, "rumor_json");
        json_t *wrap_obj = json_object_get(row, "wrap");
        g_autoptr(json_t) seal_obj = json_loads(seal_json, JSON_REJECT_DUPLICATES, NULL);
        g_autoptr(json_t) rumor_obj = json_loads(rumor_json, JSON_REJECT_DUPLICATES, NULL);
        g_autoptr(NostrEvent) wrap = chat_parse_event(wrap_obj, TRUE);
        g_autoptr(NostrEvent) seal = chat_parse_event(seal_obj, TRUE);
        g_autoptr(NostrEvent) rumor = chat_parse_event(rumor_obj, FALSE);
        g_assert_true((wrap == NULL) == !strcmp(reject, "wrap_signature"));
        g_assert_true((seal == NULL) == !strcmp(reject, "seal_signature"));
        g_assert_nonnull(rumor);
        check_plain(sk, wrap_obj, seal_json);
        check_plain(sk, seal_obj, rumor_json);
        if (wrap) {
            g_autofree char *ephemeral = nostr_key_get_public(str(row, "ephemeral_secret"));
            g_assert_cmpstr(wrap->pubkey, ==, ephemeral);
            g_assert_cmpint(wrap->kind, ==, CHAT_WRAP);
            g_assert_true(chat_recipient(wrap, recipient));
            g_assert_true(chat_current(wrap->created_at, now));
        }
        if (seal) {
            g_assert_cmpint(seal->kind, ==, 13);
            g_assert_cmpstr(seal->pubkey, ==, sender);
            g_assert_true((nostr_tags_size(seal->tags) != 0) == !strcmp(reject, "seal_tags"));
            g_assert_true((strcmp(seal->pubkey, rumor->pubkey) != 0) == !strcmp(reject, "rumor_author"));
        }
        int kind = !strcmp(profile, "chat_run") ? CHAT_RUN : !strcmp(profile, "chat_input") ? CHAT_INPUT : 14;
        g_assert_cmpint(rumor->kind, ==, kind);
        g_assert_true(!chat_recipient(rumor, recipient) == !strcmp(reject, "rumor_recipient"));
        if (wrap && kind == CHAT_RUN) {
            char id[65];
            g_autoptr(json_t) run = chat_unwrap_run(&signer, wrap, recipient, sender, "session-a", now, id);
            g_assert_true((run != NULL) == (*reject == '\0'));
            if (run) {
                g_assert_cmpstr(id, ==, rumor->id);
                g_assert_cmpstr(str(run, "text"), ==, "hello ☃");
            }
        }
    }
    return 0;
}
