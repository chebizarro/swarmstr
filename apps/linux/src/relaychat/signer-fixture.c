#include "metiq-signer.h"
#include "wire.h"
#include <stdio.h>
#include <string.h>

static void auth(const char *url, gpointer data)
{
    guint *count = data;
    g_assert_cmpstr(url, ==, "https://signer.invalid/approve");
    (*count)++;
}

int main(int argc, char **argv)
{
    g_assert_cmpint(argc, ==, 4);
    g_autoptr(GError) error = NULL;
    g_autoptr(GCancellable) cancel = g_cancellable_new();
    g_autofree char *uri = NULL;
    gboolean invite = !strcmp(argv[1], "invite");
    g_autoptr(MetiqSigner) s = metiq_signer_remote(argv[2], invite, &uri, &error);
    g_assert_no_error(error);
    g_assert_nonnull(s);
    if (uri) { puts(uri); fflush(stdout); }
    guint authorizations = 0;
    gboolean paired = metiq_signer_pair(s, cancel, auth, &authorizations, &error);
    if (!strcmp(argv[1], "reject") || !strcmp(argv[1], "closed")) {
        g_assert_false(paired);
        g_assert_error(error, G_IO_ERROR, G_IO_ERROR_PERMISSION_DENIED);
        return 0;
    }
    g_assert_no_error(error);
    g_assert_true(paired);
    g_assert_cmpstr(metiq_signer_pubkey(s), ==, argv[3]);
    g_assert_cmpuint(authorizations, ==, invite ? 0 : 1);
    MetiqRelaySigner adapter = metiq_signer_adapter(s);
    g_autoptr(NostrEvent) ev = chat_event(13, argv[3], chat_now(), nostr_tags_new(0), "fixture");
    g_assert_true(chat_sign(&adapter, ev));
    char *cipher = NULL;
    guint8 *plain = NULL;
    size_t length = 0;
    g_assert_true(adapter.encrypt(adapter.data, argv[3], "fixture", &cipher));
    g_assert_true(adapter.decrypt(adapter.data, argv[3], cipher, &plain, &length));
    g_assert_cmpmem(plain, length, "fixture", 7);
    free(cipher);
    free(plain);
    ev->kind = 1;
    g_assert_false(adapter.sign(adapter.data, ev));
    return 0;
}
