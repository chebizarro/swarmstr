#define _POSIX_C_SOURCE 200809L
#include "private.h"
#include <glib/gstdio.h>
#include <errno.h>
#include <unistd.h>

#define PROFILE_LIMIT 4096
struct _MetiqProfileStore {
    gchar *directory, *v2;
    GHashTable *rows;
};

static gboolean matches(const gchar *pattern, const gchar *value)
{
    return value && g_regex_match_simple(pattern, value, G_REGEX_DOLLAR_ENDONLY, 0);
}

static gboolean valid_id(const gchar *id)
{
    return matches("^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$", id);
}

static const gchar *profile_string(const json_t *profile, const gchar *key)
{
    const json_t *value = get(profile, key);
    const gchar *s = json_string_value(value);
    return s && strlen(s) == json_string_length(value) ? s : NULL;
}

static gboolean invalid(GError **error)
{
    g_set_error_literal(error, G_IO_ERROR, G_IO_ERROR_INVALID_DATA, "invalid native profile or storage layout");
    return FALSE;
}

gboolean metiq_valid_wss_endpoint(const gchar *endpoint)
{
    if (!endpoint || strlen(endpoint) > 2048 ||
        !matches("^wss://(\\[[0-9A-Fa-f:.]+\\]|[A-Za-z0-9.-]+)(:[0-9]+)?(/[A-Za-z0-9._~/-]*)?$", endpoint))
        return FALSE;
    const gchar *authority = endpoint + 6;
    gsize size = strcspn(authority, "/");
    g_autofree gchar *host = g_strndup(authority, size);
    gchar *port = host[0] == '[' ? strchr(host, ']') + 1 : strchr(host, ':');
    if (port && *port) {
        guint64 value = g_ascii_strtoull(port + 1, NULL, 10);
        if (!value || value > 65535) return FALSE;
        *port = '\0';
    }
    if (host[0] == '[') {
        host[strlen(host) - 1] = '\0';
        g_autoptr(GInetAddress) addr = g_inet_address_new_from_string(host + 1);
        return addr && g_inet_address_get_family(addr) == G_SOCKET_FAMILY_IPV6;
    }
    if (matches("^[0-9.]+$", host)) {
        g_autoptr(GInetAddress) addr = g_inet_address_new_from_string(host);
        return addr && g_inet_address_get_family(addr) == G_SOCKET_FAMILY_IPV4;
    }
    const gsize len = strlen(host);
    return len - (host[len - 1] == '.') <= 253 && matches(
        "^([A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?\\.)*"
        "[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?\\.?$", host);
}

gboolean metiq_profile_validate(const json_t *profile, GError **error)
{
    const gchar *transport = profile_string(profile, "transport");
    const gchar *endpoint = profile_string(profile, "endpoint");
    const gchar *anchor = profile_string(profile, "peer_pubkey");
    const gchar *pattern = NULL;
    gboolean local = !g_strcmp0(transport, "local"), wss = !g_strcmp0(transport, "wss");
    gboolean no_peer = local || wss;
    if (local)
        pattern = "^ws://(127\\.0\\.0\\.1|\\[::1\\])(:[0-9]{1,5})?(/[A-Za-z0-9._~/-]*)?$";
    else if (!g_strcmp0(transport, "fips"))
        pattern = "^ws://\\[fd[0-9a-f:]+\\](:[0-9]{1,5})?(/[A-Za-z0-9._~/-]*)?$";
    else if (!g_strcmp0(transport, "relay-chat"))
        pattern = "^wss://([a-zA-Z0-9.-]+|\\[[0-9a-fA-F:]+\\])(:[0-9]{1,5})?(/[A-Za-z0-9._~/-]*)?$";
    else if (!wss)
        return invalid(error);

    if (json_object_size(profile) != (no_peer ? 5 : 6) ||
        !json_is_integer(get(profile, "schema_version")) ||
        json_integer_value(get(profile, "schema_version")) != (wss ? 2 : 1) ||
        !valid_id(profile_string(profile, "id")) ||
        !valid_id(profile_string(profile, "credential_ref")) ||
        !endpoint || strlen(endpoint) > 2048 || !(wss ? metiq_valid_wss_endpoint(endpoint) : matches(pattern, endpoint)) ||
        (no_peer ? get(profile, "peer_pubkey") != NULL : !matches("^npub1[023456789acdefghjklmnpqrstuvwxyz]{58}$", anchor)))
        return invalid(error);
    return TRUE;
}

MetiqProfileStore *metiq_profile_store_new_memory(void)
{
    MetiqProfileStore *store = g_new0(MetiqProfileStore, 1);
    store->rows = g_hash_table_new_full(g_str_hash, g_str_equal, g_free, (GDestroyNotify)json_decref);
    return store;
}

MetiqProfileStore *metiq_profile_store_new_directory(const gchar *directory, GError **error)
{
    if (!directory || !g_path_is_absolute(directory)) {
        invalid(error);
        return NULL;
    }
    if (g_mkdir_with_parents(directory, 0700) != 0) {
        g_set_error_literal(error, G_IO_ERROR, g_io_error_from_errno(errno), "cannot create profile directory");
        return NULL;
    }
    MetiqProfileStore *store = g_new0(MetiqProfileStore, 1);
    store->directory = g_canonicalize_filename(directory, NULL);
    store->v2 = g_strconcat(store->directory, "-v2", NULL);
    return store;
}

void metiq_profile_store_free(MetiqProfileStore *store)
{
    if (!store) return;
    g_free(store->directory);
    g_free(store->v2);
    g_clear_pointer(&store->rows, g_hash_table_unref);
    g_free(store);
}

static gchar *profile_path(const gchar *directory, const gchar *id)
{
    g_autofree gchar *name = g_strconcat(id, ".json", NULL);
    return g_build_filename(directory, name, NULL);
}

static json_t *read_row(const gchar *directory, const gchar *id, int version, GError **error)
{
    g_autofree gchar *path = profile_path(directory, id);
    g_autoptr(GFile) file = g_file_new_for_path(path);
    g_autoptr(GFileInputStream) stream = g_file_read(file, NULL, error);
    if (!stream) return NULL;
    gchar buffer[PROFILE_LIMIT + 1];
    gsize n = 0;
    if (!g_input_stream_read_all(G_INPUT_STREAM(stream), buffer, sizeof(buffer), &n, NULL, error))
        return NULL;
    g_autoptr(json_t) row = n <= PROFILE_LIMIT ? json_loadb(buffer, n, JSON_REJECT_DUPLICATES, NULL) : NULL;
    if (!metiq_profile_validate(row, error)) return NULL;
    if (g_strcmp0(id, profile_string(row, "id")) || json_integer_value(get(row, "schema_version")) != version) {
        invalid(error);
        return NULL;
    }
    return g_steal_pointer(&row);
}

static gboolean private_v2_directory(MetiqProfileStore *store, GError **error)
{
    GStatBuf info;
    if (g_lstat(store->v2, &info) != 0) {
        if (errno == ENOENT) return TRUE;
        g_set_error_literal(error, G_IO_ERROR, g_io_error_from_errno(errno), "cannot inspect v2 profile directory");
        return FALSE;
    }
    return (S_ISDIR(info.st_mode) && info.st_uid == getuid() && (info.st_mode & 07777) == 0700) || invalid(error);
}

json_t *metiq_profile_store_load(MetiqProfileStore *store, const gchar *id, GError **error)
{
    if (!valid_id(id)) { invalid(error); return NULL; }
    if (!store->rows) {
        if (!private_v2_directory(store, error)) return NULL;
        g_autoptr(GError) failure = NULL;
        g_autoptr(json_t) legacy = read_row(store->directory, id, 1, &failure);
        if (!legacy && !g_error_matches(failure, G_IO_ERROR, G_IO_ERROR_NOT_FOUND)) {
            g_propagate_error(error, g_steal_pointer(&failure));
            return NULL;
        }
        g_clear_error(&failure);
        g_autoptr(json_t) remote = read_row(store->v2, id, 2, &failure);
        if (!remote && !g_error_matches(failure, G_IO_ERROR, G_IO_ERROR_NOT_FOUND)) {
            g_propagate_error(error, g_steal_pointer(&failure));
            return NULL;
        }
        if (legacy && remote) { invalid(error); return NULL; }
        if (legacy || remote) return legacy ? g_steal_pointer(&legacy) : g_steal_pointer(&remote);
    } else {
        json_t *row = g_hash_table_lookup(store->rows, id);
        if (row) return json_deep_copy(row);
    }
    g_set_error_literal(error, G_IO_ERROR, G_IO_ERROR_NOT_FOUND, "profile not found");
    return NULL;
}

json_t *metiq_profile_store_list(MetiqProfileStore *store, GError **error)
{
    g_autoptr(json_t) rows = json_array();
    if (store->rows) {
        GHashTableIter iter;
        gpointer row;
        g_hash_table_iter_init(&iter, store->rows);
        while (g_hash_table_iter_next(&iter, NULL, &row)) json_array_append_new(rows, json_deep_copy(row));
    } else {
        if (!private_v2_directory(store, error)) return NULL;
        g_autofree gchar *basename = g_path_get_basename(store->v2);
        g_autofree gchar *nested_sibling = g_build_filename(store->directory, basename, NULL);
        if (g_file_test(nested_sibling, G_FILE_TEST_EXISTS)) {
            invalid(error);
            return NULL;
        }
        const gchar *dirs[] = {store->directory, store->v2};
        for (guint i = 0; i < G_N_ELEMENTS(dirs); i++) {
            g_autoptr(GError) failure = NULL;
            g_autoptr(GDir) dir = g_dir_open(dirs[i], 0, &failure);
            if (!dir) {
                if (i == 1 && g_error_matches(failure, G_FILE_ERROR, G_FILE_ERROR_NOENT)) continue;
                g_propagate_error(error, g_steal_pointer(&failure));
                return NULL;
            }
            const gchar *name;
            while ((name = g_dir_read_name(dir))) {
                if (!g_str_has_suffix(name, ".json")) continue;
                g_autofree gchar *id = g_strndup(name, strlen(name) - 5);
                json_t *row = metiq_profile_store_load(store, id, error);
                if (!row) return NULL;
                json_array_append_new(rows, row);
            }
        }
    }
    return g_steal_pointer(&rows);
}

gboolean metiq_profile_store_save(MetiqProfileStore *store, const json_t *profile, GError **error)
{
    if (!metiq_profile_validate(profile, error)) return FALSE;
    const gchar *id = profile_string(profile, "id");
    g_autoptr(GError) failure = NULL;
    g_autoptr(json_t) existing = metiq_profile_store_load(store, id, &failure);
    if (existing) return json_equal(existing, profile) || invalid(error);
    if (!g_error_matches(failure, G_IO_ERROR, G_IO_ERROR_NOT_FOUND)) {
        g_propagate_error(error, g_steal_pointer(&failure));
        return FALSE;
    }
    if (store->rows) {
        g_hash_table_insert(store->rows, g_strdup(id), json_deep_copy(profile));
        return TRUE;
    }
    const gchar *directory = json_integer_value(get(profile, "schema_version")) == 2 ? store->v2 : store->directory;
    if (directory == store->v2 && g_mkdir_with_parents(directory, 0700) != 0) {
        g_set_error_literal(error, G_IO_ERROR, g_io_error_from_errno(errno), "cannot create v2 profile directory");
        return FALSE;
    }
    if (directory == store->v2 && !private_v2_directory(store, error)) return FALSE;
    g_autofree gchar *path = profile_path(directory, id);
    g_autofree gchar *data = json_dumps(profile, JSON_COMPACT);
    if (!data) return invalid(error);
    return g_file_set_contents_full(path, data, -1,
        G_FILE_SET_CONTENTS_CONSISTENT | G_FILE_SET_CONTENTS_DURABLE, 0600, error);
}

gboolean metiq_profile_store_remove(MetiqProfileStore *store, const gchar *id, GError **error)
{
    if (!valid_id(id)) return invalid(error);
    if (store->rows) {
        g_hash_table_remove(store->rows, id);
        return TRUE;
    }
    g_autoptr(GError) failure = NULL;
    g_autoptr(json_t) row = metiq_profile_store_load(store, id, &failure);
    if (!row) {
        if (g_error_matches(failure, G_IO_ERROR, G_IO_ERROR_NOT_FOUND)) return TRUE;
        g_propagate_error(error, g_steal_pointer(&failure));
        return FALSE;
    }
    g_autofree gchar *path = profile_path(json_integer_value(get(row, "schema_version")) == 2 ? store->v2 : store->directory, id);
    g_autoptr(GFile) file = g_file_new_for_path(path);
    if (g_file_delete(file, NULL, &failure) || g_error_matches(failure, G_IO_ERROR, G_IO_ERROR_NOT_FOUND))
        return TRUE;
    g_propagate_error(error, g_steal_pointer(&failure));
    return FALSE;
}
