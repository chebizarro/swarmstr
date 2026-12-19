#include "private.h"
#include <glib/gstdio.h>
#include <errno.h>

#define PROFILE_LIMIT 4096
struct _MetiqProfileStore {
    gchar *directory;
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
    g_set_error_literal(error, G_IO_ERROR, G_IO_ERROR_INVALID_DATA, "invalid native profile v1");
    return FALSE;
}

static gboolean validate(const json_t *profile, GError **error)
{
    const gchar *transport = profile_string(profile, "transport");
    const gchar *endpoint = profile_string(profile, "endpoint");
    const gchar *anchor = profile_string(profile, "peer_pubkey");
    const gchar *pattern;
    gboolean local = !g_strcmp0(transport, "local");
    if (local)
        pattern = "^ws://(127\\.0\\.0\\.1|\\[::1\\])(:[0-9]{1,5})?(/[A-Za-z0-9._~/-]*)?$";
    else if (!g_strcmp0(transport, "fips"))
        pattern = "^ws://\\[fd[0-9a-f:]+\\](:[0-9]{1,5})?(/[A-Za-z0-9._~/-]*)?$";
    else if (!g_strcmp0(transport, "relay-chat"))
        pattern = "^wss://([a-zA-Z0-9.-]+|\\[[0-9a-fA-F:]+\\])(:[0-9]{1,5})?(/[A-Za-z0-9._~/-]*)?$";
    else
        return invalid(error);

    if (json_object_size(profile) != (local ? 5 : 6) ||
        !json_is_integer(get(profile, "schema_version")) ||
        json_integer_value(get(profile, "schema_version")) != 1 ||
        !valid_id(profile_string(profile, "id")) ||
        !valid_id(profile_string(profile, "credential_ref")) ||
        !endpoint || strlen(endpoint) > 2048 || !matches(pattern, endpoint) ||
        (local ? get(profile, "peer_pubkey") != NULL : !matches("^npub1[023456789acdefghjklmnpqrstuvwxyz]{58}$", anchor)))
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
    store->directory = g_strdup(directory);
    return store;
}

void metiq_profile_store_free(MetiqProfileStore *store)
{
    if (!store) return;
    g_free(store->directory);
    g_clear_pointer(&store->rows, g_hash_table_unref);
    g_free(store);
}

static gchar *profile_path(MetiqProfileStore *store, const gchar *id)
{
    g_autofree gchar *name = g_strconcat(id, ".json", NULL);
    return g_build_filename(store->directory, name, NULL);
}

json_t *metiq_profile_store_load(MetiqProfileStore *store, const gchar *id, GError **error)
{
    if (!valid_id(id)) { invalid(error); return NULL; }
    if (store->rows) {
        json_t *row = g_hash_table_lookup(store->rows, id);
        if (row) return json_deep_copy(row);
        g_set_error_literal(error, G_IO_ERROR, G_IO_ERROR_NOT_FOUND, "profile not found");
        return NULL;
    }
    g_autofree gchar *path = profile_path(store, id);
    g_autoptr(GFile) file = g_file_new_for_path(path);
    g_autoptr(GFileInputStream) stream = g_file_read(file, NULL, error);
    if (!stream) return NULL;
    gchar buffer[PROFILE_LIMIT + 1];
    gsize n = 0;
    if (!g_input_stream_read_all(G_INPUT_STREAM(stream), buffer, sizeof(buffer), &n, NULL, error))
        return NULL;
    g_autoptr(json_t) row = n <= PROFILE_LIMIT ? json_loadb(buffer, n, JSON_REJECT_DUPLICATES, NULL) : NULL;
    if (!validate(row, error)) return NULL;
    if (g_strcmp0(id, profile_string(row, "id"))) { invalid(error); return NULL; }
    return g_steal_pointer(&row);
}

gboolean metiq_profile_store_save(MetiqProfileStore *store, const json_t *profile, GError **error)
{
    if (!validate(profile, error)) return FALSE;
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
    g_autofree gchar *path = profile_path(store, id);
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
    g_autofree gchar *path = profile_path(store, id);
    g_autoptr(GFile) file = g_file_new_for_path(path);
    g_autoptr(GError) failure = NULL;
    if (g_file_delete(file, NULL, &failure) || g_error_matches(failure, G_IO_ERROR, G_IO_ERROR_NOT_FOUND))
        return TRUE;
    g_propagate_error(error, g_steal_pointer(&failure));
    return FALSE;
}
