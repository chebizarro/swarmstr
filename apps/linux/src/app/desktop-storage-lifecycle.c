#include "desktop-storage-lifecycle.h"
#include <sqlite3.h>
#include <glib/gstdio.h>

static char *prefs(const json_t *profile)
{
    const char *id = json_string_value(json_object_get(profile, "id"));
    const char *ref = json_string_value(json_object_get(profile, "credential_ref"));
    if (!id || !ref || !g_uuid_string_is_valid(id) || !g_uuid_string_is_valid(ref)) return NULL;
    g_autofree char *file = g_strdup_printf("%s-%s.ini", id, ref);
    return g_build_filename(g_get_user_config_dir(), "metiq-desktop", "offline-storage", file, NULL);
}

static GKeyFile *load(const char *path)
{
    GKeyFile *file = g_key_file_new();
    if (path) g_key_file_load_from_file(file, path, G_KEY_FILE_NONE, NULL);
    return file;
}

static gboolean save(GKeyFile *file, const char *path)
{
    if (!path) return FALSE;
    g_autofree char *dir = g_path_get_dirname(path);
    return g_mkdir_with_parents(dir, 0700) == 0 && g_key_file_save_to_file(file, path, NULL);
}

gboolean metiq_storage_default(const char *transport, const char *service)
{
    return !g_strcmp0(transport, "local") && service && *service;
}

gboolean metiq_storage_record_managed_service(const json_t *profile, const char *service)
{
    if (!metiq_storage_default(json_string_value(json_object_get(profile, "transport")), service)) return FALSE;
    g_autofree char *path = prefs(profile);
    g_autoptr(GKeyFile) file = load(path);
    g_key_file_set_string(file, "Storage", "ManagedService", service);
    return save(file, path);
}

gboolean metiq_storage_enabled(const json_t *profile)
{
    g_autofree char *path = prefs(profile);
    g_autoptr(GKeyFile) file = load(path);
    if (g_key_file_has_key(file, "Storage", "Enabled", NULL))
        return g_key_file_get_boolean(file, "Storage", "Enabled", NULL);
    g_autofree char *service = g_key_file_get_string(file, "Storage", "ManagedService", NULL);
    return metiq_storage_default(json_string_value(json_object_get(profile, "transport")), service);
}

gboolean metiq_storage_set_choice(const json_t *profile, gboolean enabled)
{
    g_autofree char *path = prefs(profile);
    g_autoptr(GKeyFile) file = load(path);
    g_key_file_set_boolean(file, "Storage", "Enabled", enabled);
    return save(file, path);
}

char *metiq_storage_saved_device(const json_t *profile)
{
    if (!metiq_storage_enabled(profile)) return NULL;
    g_autofree char *path = prefs(profile);
    g_autoptr(GKeyFile) file = load(path);
    return g_key_file_get_string(file, "Storage", "Device", NULL);
}

static char *cache_root(void)
{
    return g_build_filename(g_get_user_data_dir(), "metiq-desktop", "offline-cache", NULL);
}

static MetiqCacheBinding bind(const json_t *profile, const char *device)
{
    return (MetiqCacheBinding){
        json_string_value(json_object_get(profile, "id")),
        json_string_value(json_object_get(profile, "credential_ref")), device, "operator"
    };
}

int metiq_storage_purge(const json_t *profile, const char *collection)
{
    g_autofree char *path = prefs(profile);
    g_autoptr(GKeyFile) file = load(path);
    g_autofree char *device = g_key_file_get_string(file, "Storage", "Device", NULL);
    if (!device) return SQLITE_OK;
    g_autofree char *root = cache_root();
    MetiqCacheBinding binding = bind(profile, device);
    int rc = metiq_desktop_store_purge_binding(root, &binding, collection);
    if (!rc) {
        g_key_file_remove_key(file, "Storage", "Device", NULL);
        if (!save(file, path)) rc = SQLITE_IOERR;
    }
    return rc;
}

int metiq_storage_open(const json_t *profile, const char *device, gboolean authenticated, const char *collection, MetiqDesktopStore **store)
{
    if (!device || !*device || !metiq_storage_enabled(profile)) return SQLITE_AUTH;
    g_autofree char *path = prefs(profile);
    g_autoptr(GKeyFile) file = load(path);
    g_autofree char *previous = g_key_file_get_string(file, "Storage", "Device", NULL);
    if (g_strcmp0(previous, device)) {
        if (!authenticated) return SQLITE_AUTH;
        if (previous) {
            int rc = metiq_storage_purge(profile, collection);
            if (rc) return rc;
        }
        g_key_file_set_string(file, "Storage", "Device", device);
        if (!save(file, path)) return SQLITE_IOERR;
    }
    g_autofree char *root = cache_root();
    MetiqCacheBinding binding = bind(profile, device);
    return metiq_desktop_store_open(store, root, &binding, authenticated ? &binding : NULL, TRUE, collection);
}
