#include "private.h"
#include <glib/gstdio.h>
#include <sodium.h>
#include <string.h>

static const char *root;

static json_t *vectors(const char *name)
{
    g_autofree gchar *path = g_build_filename(root, "vectors", name, NULL);
    json_t *cases = json_load_file(path, JSON_REJECT_DUPLICATES, NULL);
    g_assert_cmpuint(json_array_size(cases), >, 0);
    return cases;
}

static void signing(void)
{
    g_autoptr(json_t) cases = vectors("device_auth_v3.json");
    size_t i;
    json_t *v;
    json_array_foreach(cases, i, v) {
        g_test_message("%s", str(v, "name"));
        unsigned char seed[32], pk[32];
        g_assert_cmpint(sodium_hex2bin(seed, sizeof seed, str(v, "seedHex"), 64, NULL, NULL, NULL), ==, 0);
        g_autoptr(json_t) connect = json_deep_copy(get(v, "connect"));
        g_autofree gchar *preimage = device_preimage(connect);
        g_autofree gchar *hex = g_malloc(strlen(preimage) * 2 + 1);
        sodium_bin2hex(hex, strlen(preimage) * 2 + 1, (unsigned char *)preimage, strlen(preimage));
        g_assert_cmpstr(hex, ==, str(v, "preimageHex"));
        g_assert_true(sign_device(connect, seed));
        g_assert_true(json_equal(get(connect, "device"), get(get(v, "connect"), "device")));
        const char *public_key = str(get(connect, "device"), "publicKey");
        g_assert_cmpint(sodium_base642bin(pk, sizeof pk, public_key, strlen(public_key), NULL,
            NULL, NULL, sodium_base64_VARIANT_URLSAFE_NO_PADDING), ==, 0);
        char pk_hex[65];
        g_assert_cmpstr(sodium_bin2hex(pk_hex, sizeof pk_hex, pk, sizeof pk), ==, str(v, "publicKeyHex"));
        g_autofree gchar *request = encode_request("fixture", "connect", connect, NULL);
        g_assert_nonnull(request);
    }
}

static void fips(void)
{
    g_autoptr(json_t) cases = vectors("fips_derivation.json");
    size_t i;
    json_t *v;
    json_array_foreach(cases, i, v) {
        unsigned char pk[32];
        char pk_hex[65];
        g_assert_true(decode_npub(str(v, "npub"), pk));
        g_assert_cmpstr(sodium_bin2hex(pk_hex, sizeof pk_hex, pk, sizeof pk), ==, str(v, "publicKeyHex"));
        g_autoptr(GInetAddress) ip = metiq_fips_address(str(v, "npub"), NULL);
        g_autoptr(GInetAddress) want = g_inet_address_new_from_string(str(v, "ipv6"));
        g_assert_true(g_inet_address_equal(ip, want));
        g_autofree gchar *broken = g_strdup(str(v, "npub"));
        broken[62] = broken[62] == 'q' ? 'p' : 'q';
        g_assert_null(metiq_fips_address(broken, NULL));
        broken[0] = 'N';
        g_assert_null(metiq_fips_address(broken, NULL));
    }
}

static void codec(void)
{
    const char *bad[] = {
        "{\"type\":\"res\",\"id\":1,\"ok\":true}",
        "{\"type\":\"res\",\"id\":\"a\",\"ok\":false}",
        "{\"type\":\"res\",\"id\":\"a\",\"ok\":true,\"error\":{\"code\":\"X\",\"message\":\"no\"}}",
        "{\"type\":\"res\",\"id\":\"a\",\"ok\":true,\"ok\":false}",
        "{\"type\":\"event\",\"event\":\"connect.challenge\",\"payload\":{\"nonce\":\"n\",\"ts\":1e3}}",
        "{\"type\":\"event\",\"event\":\"x\"} garbage",
        "{\"type\":\"req\",\"id\":\"a\",\"method\":\"x\"}",
        "{\"type\":\"event\",\"event\":\"chat\",\"payload\":{\"runId\":\"r\",\"sessionKey\":\"s\",\"state\":\"delta\",\"seq\":2}}",
    };
    for (guint i = 0; i < G_N_ELEMENTS(bad); i++)
        g_assert_null(decode_frame(bad[i], strlen(bad[i]), NULL));
    const char *extra = "{\"type\":\"res\",\"id\":\"a\",\"ok\":true,\"payload\":null,\"future\":true}";
    g_autoptr(json_t) reply = decode_frame(extra, strlen(extra), NULL);
    g_assert_true(json_is_null(get(reply, "payload")));
    g_autoptr(json_t) abort = json_pack("{s:s}", "sessionKey", "wrong spelling");
    g_assert_null(encode_request("a", "chat.abort", abort, NULL));
    g_assert_null(encode_request("a", "chat.abort", NULL, NULL));
    g_autoptr(json_t) filters = json_pack("{s:i}", "limit", 10);
    g_autofree gchar *request = encode_request("a", "sessions.list", filters, NULL);
    g_assert_nonnull(request);
    g_assert_null(metiq_client_new(&(MetiqClientOptions){.endpoint = "ws://192.0.2.1/ws"}, NULL, NULL));
}

static void persistent_profiles(void)
{
    g_autoptr(GError) error = NULL;
    g_autofree gchar *dir = g_dir_make_tmp("metiq-profiles-XXXXXX", &error);
    g_assert_no_error(error);
    const gchar *id = "01b79de5-8b9e-448e-a12a-8449bc42dca0";
    g_autoptr(json_t) row = json_pack("{s:i,s:s,s:s,s:s,s:s}", "schema_version", 1,
        "id", id, "transport", "local", "endpoint", "ws://[::1]:1338", "credential_ref",
        "42c3d06f-a731-42af-9012-9ef28856ba00");
    g_autoptr(MetiqProfileStore) store = metiq_profile_store_new_directory(dir, &error);
    g_assert_no_error(error);
    g_assert_true(metiq_profile_store_save(store, row, &error));
    g_assert_no_error(error);
    g_clear_pointer(&store, metiq_profile_store_free);
    store = metiq_profile_store_new_directory(dir, &error);
    g_assert_no_error(error);
    g_autoptr(json_t) reloaded = metiq_profile_store_load(store, id, &error);
    g_assert_no_error(error);
    g_assert_true(json_equal(row, reloaded));
    g_assert_true(metiq_profile_store_remove(store, id, &error));
    g_assert_no_error(error);
    g_assert_null(metiq_profile_store_load(store, id, &error));
    g_assert_error(error, G_IO_ERROR, G_IO_ERROR_NOT_FOUND);
    g_assert_cmpint(g_rmdir(dir), ==, 0);
}

int main(int argc, char **argv)
{
    g_test_init(&argc, &argv, NULL);
    g_assert_cmpint(argc, ==, 2);
    root = argv[1];
    g_test_add_func("/v4/vectors/device-v3", signing);
    g_test_add_func("/v4/vectors/fips", fips);
    g_test_add_func("/v4/codec", codec);
    g_test_add_func("/v4/profile-store/persistent", persistent_profiles);
    return g_test_run();
}
