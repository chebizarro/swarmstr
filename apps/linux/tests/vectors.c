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

static void task_rename_codec(void)
{
    g_autoptr(json_t) params = json_pack("{s:s,s:i,s:{s:s}}", "task_id", "fixture", "expected_revision", 7,
                                        "changes", "title", "Renamed task");
    g_autofree gchar *wire = encode_request("task-edit", "tasks.update", params, NULL);
    g_assert_nonnull(wire);
    g_autoptr(json_t) request = json_loads(wire, JSON_REJECT_DUPLICATES, NULL);
    g_assert_true(json_equal(get(request, "params"), params));

    json_object_set_new(params, "expected_revision", json_string("7"));
    g_assert_null(encode_request("task-edit", "tasks.update", params, NULL));
    json_object_set_new(params, "expected_revision", json_integer(0));
    g_assert_null(encode_request("task-edit", "tasks.update", params, NULL));
    json_object_set_new(params, "expected_revision", json_integer(7));
    json_object_set_new(params, "changes", json_object());
    g_assert_null(encode_request("task-edit", "tasks.update", params, NULL));
    json_object_set_new(params, "changes", json_pack("{s:s}", "revision", "7"));
    g_assert_null(encode_request("task-edit", "tasks.update", params, NULL));
}

static void memory_codec(void)
{
    static const struct { const char *method, *params; gboolean ok; } requests[] = {
        {"memory.enrichment.retry", "{\"versionId\":\"fixture\"}", TRUE},
        {"memory.enrichment.retry", "{\"versionId\":\"fixture\\u2028line\"}", FALSE},
        {"memory.link.put", "{\"sourceId\":\"a\",\"targetId\":\"b\",\"type\":\"supports\",\"confidence\":0.75,\"validFrom\":\"2026-12-26T12:00:00Z\"}", TRUE},
        {"memory.link.put", "{\"sourceId\":\"a\",\"targetId\":\"b\",\"type\":\"supports\",\"confidence\":1.25}", FALSE},
        {"memory.sync.pair.start", "{\"relays\":[\"wss://relay.example\"]}", TRUE},
        {"memory.sync.pair.start", "{\"relays\":[\"ws://relay.example\"]}", FALSE},
        {"memory.sync.pair.start", "{\"relays\":[\"wss://one.example\",\"wss://two.example\",\"wss://three.example\",\"wss://four.example\"]}", FALSE},
        {"memory.sync.connect.start", "{\"signerUri\":\"bunker://fixture\",\"relays\":[\"wss://relay.example\"]}", FALSE},
        {"memory.sync.pair.confirm", "{\"pairingId\":\"pair\",\"matches\":true,\"passphrase\":\"\"}", FALSE},
    };
    for (guint i = 0; i < G_N_ELEMENTS(requests); i++) {
        g_autoptr(json_t) params = json_loads(requests[i].params, JSON_REJECT_DUPLICATES, NULL);
        g_assert_nonnull(params);
        g_autofree gchar *encoded = encode_request("a", requests[i].method, params, NULL);
        g_assert_cmpint(encoded != NULL, ==, requests[i].ok);
    }
    static const struct { const char *state, *fields; gboolean ok; } events[] = {
        {"compare", ",\"code\":\"012345\"", TRUE},
        {"compare", "", FALSE},
        {"compare", ",\"code\":\"012345\\n\"", FALSE},
        {"authorize", ",\"authUrl\":\"https://signer.example\"", TRUE},
        {"authorize", ",\"authUrl\":\"file:///fixture\"", FALSE},
        {"complete", ",\"authUrl\":\"https://signer.example\"", FALSE},
        {"failed", ",\"reason\":\"code_mismatch\"", TRUE},
        {"failed", ",\"reason\":\"code_mismatch\",\"code\":\"012345\"", FALSE},
    };
    for (guint i = 0; i < G_N_ELEMENTS(events); i++) {
        g_autofree gchar *raw = g_strdup_printf("{\"type\":\"event\",\"event\":\"memory.sync.pairing\",\"payload\":{\"id\":\"pair\",\"kind\":\"pair\",\"state\":\"%s\",\"relays\":[\"wss://relay.example\"]%s}}", events[i].state, events[i].fields);
        g_autoptr(json_t) frame = decode_frame(raw, strlen(raw), NULL);
        g_assert_cmpint(frame != NULL, ==, events[i].ok);
    }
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

static void native_profiles(void)
{
    g_autofree gchar *path = g_build_filename(root, "vectors", "native_profile.json", NULL);
    g_autoptr(json_t) doc = json_load_file(path, JSON_REJECT_DUPLICATES, NULL);
    g_assert_nonnull(doc);
    json_t *profiles = get(doc, "profiles"), *v;
    const char *name;
    json_object_foreach(profiles, name, v) g_assert_true(metiq_profile_validate(v, NULL));
    const char *group;
    json_t *cases;
    size_t i;
    json_object_foreach(get(doc, "endpoints"), group, cases) {
        json_array_foreach(cases, i, v) {
            g_test_message("%s: %s", group, json_string_value(v));
            g_autoptr(json_t) row = json_deep_copy(get(profiles, "v2_wss"));
            json_object_set(row, "endpoint", v);
            g_assert_cmpint(!!metiq_profile_validate(row, NULL), ==, !strcmp(group, "accept"));
        }
    }
    json_array_foreach(get(doc, "reject_profiles"), i, v) {
        g_test_message("%s", str(v, "name"));
        g_autoptr(json_t) row = json_deep_copy(get(profiles, str(v, "base")));
        json_t *value;
        json_object_foreach(get(v, "changes"), name, value) {
            if (json_is_null(value)) json_object_del(row, name);
            else json_object_set(row, name, value);
        }
        g_assert_false(metiq_profile_validate(row, NULL));
    }
    const json_t *layout = NULL;
    json_array_foreach(get(doc, "storage_layouts"), i, v)
        if (!strcmp(str(v, "platform"), "linux")) layout = v;
    g_assert_nonnull(layout);
    json_array_foreach(get(doc, "storage_cases"), i, v) {
        g_test_message("%s", str(v, "name"));
        g_autoptr(GError) error = NULL;
        g_autofree gchar *temp = g_dir_make_tmp("metiq-native-profiles-XXXXXX", &error);
        g_assert_no_error(error);
        g_autofree gchar *v1 = g_build_filename(temp, str(layout, "v1"), NULL);
        g_autofree gchar *v2 = g_build_filename(temp, str(layout, "v2"), NULL);
        g_autofree gchar *nested = g_build_filename(v1, str(layout, "v2"), NULL);
        g_autoptr(MetiqProfileStore) store = metiq_profile_store_new_directory(v1, &error);
        g_assert_no_error(error);
        g_autoptr(GPtrArray) paths = g_ptr_array_new_with_free_func(g_free);
        json_t *file;
        size_t j;
        json_array_foreach(get(v, "files"), j, file) {
            const char *label = str(file, "directory");
            const char *dir = !strcmp(label, "v1") ? v1 : !strcmp(label, "v2") ? v2 : nested;
            json_t *row = get(profiles, str(file, "profile"));
            g_assert_cmpint(g_mkdir_with_parents(dir, 0700), ==, 0);
            g_autofree gchar *filename = g_strconcat(str(row, "id"), ".json", NULL);
            gchar *target = g_build_filename(dir, filename, NULL);
            g_ptr_array_add(paths, target);
            g_assert_cmpint(json_dump_file(row, target, 0), ==, 0);
        }
        g_autoptr(json_t) rows = metiq_profile_store_list(store, &error);
        if (get(v, "error")) {
            g_assert_null(rows);
            g_assert_error(error, G_IO_ERROR, G_IO_ERROR_INVALID_DATA);
        } else {
            g_assert_no_error(error);
            g_assert_cmpuint(json_array_size(rows), ==, json_array_size(get(v, "merged")));
            json_t *expected;
            json_array_foreach(get(v, "merged"), j, expected) {
                json_t *row = get(profiles, json_string_value(expected));
                g_autoptr(json_t) loaded = metiq_profile_store_load(store, str(row, "id"), &error);
                g_assert_no_error(error);
                g_assert_true(json_equal(loaded, row));
            }
        }
        for (guint k = 0; k < paths->len; k++) g_assert_cmpint(g_unlink(paths->pdata[k]), ==, 0);
        if (g_file_test(nested, G_FILE_TEST_EXISTS)) g_assert_cmpint(g_rmdir(nested), ==, 0);
        if (g_file_test(v2, G_FILE_TEST_EXISTS)) g_assert_cmpint(g_rmdir(v2), ==, 0);
        g_assert_cmpint(g_rmdir(v1), ==, 0);
        g_assert_cmpint(g_rmdir(temp), ==, 0);
    }
}

static void session_cache_policy_annotation(void)
{
    g_autoptr(json_t) payload = json_pack("{s:[{s:s,s:s}]}",
        "sessions", "key", "contract-live", "cachePolicy", "unknown");
    g_assert_true(valid("SessionsListResult", payload));
    json_t *row = json_array_get(get(payload, "sessions"), 0);
    json_object_set_new(row, "cachePolicy", json_string("not-a-policy"));
    g_assert_false(valid("SessionsListResult", payload));
    json_object_set_new(row, "cachePolicy", json_string("allowed"));
    json_object_set_new(row, "key", json_string(" "));
    g_assert_false(valid("SessionsListResult", payload));
}

int main(int argc, char **argv)
{
    g_test_init(&argc, &argv, NULL);
    g_assert_cmpint(argc, ==, 2);
    root = argv[1];
    g_test_add_func("/v4/vectors/device-v3", signing);
    g_test_add_func("/v4/vectors/fips", fips);
    g_test_add_func("/v4/codec", codec);
    g_test_add_func("/v4/memory-codec", memory_codec);
    g_test_add_func("/v4/task-rename-codec", task_rename_codec);
    g_test_add_func("/v4/session-cache-policy-annotation", session_cache_policy_annotation);
    g_test_add_func("/v4/profile-store/persistent", persistent_profiles);
    g_test_add_func("/v4/profile-store/shared-vectors", native_profiles);
    return g_test_run();
}
