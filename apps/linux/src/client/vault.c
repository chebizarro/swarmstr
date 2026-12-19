#include "private.h"
#define SECRET_API_SUBJECT_TO_CHANGE
#include <libsecret/secret.h>
#include <sodium.h>
#include <string.h>

struct _MetiqVault {
    gatomicrefcount refs;
    GMutex seed_lock;
    MetiqVaultLoad load;
    MetiqVaultStore store;
    gpointer data;
    GDestroyNotify destroy;
};

MetiqVault *metiq_vault_new(MetiqVaultLoad load, MetiqVaultStore store,
                            gpointer data, GDestroyNotify destroy)
{
    g_return_val_if_fail(load && store, NULL);
    MetiqVault *v = g_new0(MetiqVault, 1);
    g_atomic_ref_count_init(&v->refs);
    g_mutex_init(&v->seed_lock);
    v->load = load;
    v->store = store;
    v->data = data;
    v->destroy = destroy;
    return v;
}

MetiqVault *metiq_vault_ref(MetiqVault *v)
{
    g_atomic_ref_count_inc(&v->refs);
    return v;
}

void metiq_vault_unref(MetiqVault *v)
{
    if (v && g_atomic_ref_count_dec(&v->refs)) {
        if (v->destroy) v->destroy(v->data);
        g_mutex_clear(&v->seed_lock);
        g_free(v);
    }
}

void wipe_free(gpointer value)
{
    if (value) {
        sodium_memzero(value, strlen(value));
        g_free(value);
    }
}

gchar *vault_load(MetiqVault *v, const gchar *profile, const gchar *slot,
                  GCancellable *cancel, GError **error)
{
    return v->load(v->data, profile, slot, cancel, error);
}

gboolean vault_store(MetiqVault *v, const gchar *profile, const gchar *slot,
                     const gchar *value, GCancellable *cancel, GError **error)
{
    return v->store(v->data, profile, slot, value, cancel, error);
}

static const SecretSchema schema = {
    .name = "org.metiq.Desktop.GatewayDevice",
    .attributes = {{"profile", SECRET_SCHEMA_ATTRIBUTE_STRING},
                   {"slot", SECRET_SCHEMA_ATTRIBUTE_STRING}, {NULL, 0}},
};

static SecretItem *secret_find(const char *path, const char *profile, const char *slot,
                               GCancellable *cancel, GError **error)
{
    g_autoptr(SecretService) service = secret_service_get_sync(SECRET_SERVICE_OPEN_SESSION, cancel, error);
    if (!service) return NULL;
    g_autoptr(GHashTable) attrs = secret_attributes_build(&schema, "profile", profile, "slot", slot, NULL);
    GList *items;
    if (path) {
        g_autoptr(SecretCollection) collection = secret_collection_new_for_dbus_path_sync(service, path, 0, cancel, error);
        if (!collection) return NULL;
        items = secret_collection_search_sync(collection, &schema, attrs, SECRET_SEARCH_ALL, cancel, error);
    } else {
        items = secret_service_search_sync(service, &schema, attrs, SECRET_SEARCH_ALL, cancel, error);
    }
    SecretItem *item = NULL;
    if (items) {
        if (items->next || secret_item_get_locked(items->data))
            g_set_error_literal(error, METIQ_ERROR, METIQ_ERROR_VAULT, "Device credential is locked or ambiguous");
        else item = g_object_ref(items->data);
        g_list_free_full(items, g_object_unref);
    }
    return item;
}

static gchar *secret_load(gpointer data, const gchar *profile,
                          const gchar *slot, GCancellable *cancel, GError **error)
{
    g_autoptr(SecretItem) item = secret_find(data, profile, slot, cancel, error);
    if (!item || !secret_item_load_secret_sync(item, cancel, error)) return NULL;
    g_autoptr(SecretValue) value = secret_item_get_secret(item);
    const char *text = value ? secret_value_get_text(value) : NULL;
    if (!text) g_set_error_literal(error, METIQ_ERROR, METIQ_ERROR_VAULT, "Device credential is not readable");
    return g_strdup(text);
}

static gboolean secret_store(gpointer data, const gchar *profile,
                              const gchar *slot, const gchar *value,
                              GCancellable *cancel, GError **error)
{
    return secret_password_store_sync(&schema, data ? data : SECRET_COLLECTION_DEFAULT,
        "Metiq gateway device credential", value, cancel, error,
        "profile", profile, "slot", slot, NULL);
}

MetiqVault *metiq_vault_new_secret_service(void)
{
    return metiq_vault_new_secret_collection(NULL);
}

MetiqVault *metiq_vault_new_secret_collection(const gchar *path)
{
    return metiq_vault_new(secret_load, secret_store, g_strdup(path), g_free);
}

gchar *metiq_vault_device_fingerprint(MetiqVault *v, const gchar *binding,
                                      GCancellable *cancel, GError **error)
{
    g_autoptr(GError) local = NULL;
    unsigned char seed[32], pk[crypto_sign_PUBLICKEYBYTES], sk[crypto_sign_SECRETKEYBYTES];
    unsigned char hash[crypto_hash_sha256_BYTES];
    if (sodium_init() < 0) {
        g_set_error_literal(error, METIQ_ERROR, METIQ_ERROR_VAULT, "Device key support is unavailable");
        return NULL;
    }
    gboolean ok = vault_seed(v, binding, FALSE, seed, cancel, &local);
    if (ok) crypto_sign_seed_keypair(pk, sk, seed);
    sodium_memzero(seed, sizeof seed);
    sodium_memzero(sk, sizeof sk);
    if (!ok) { g_propagate_error(error, g_steal_pointer(&local)); return NULL; }
    crypto_hash_sha256(hash, pk, sizeof pk);
    gchar *hex = g_malloc(2 * sizeof hash + 1);
    return sodium_bin2hex(hex, 2 * sizeof hash + 1, hash, sizeof hash);
}

gboolean metiq_vault_delete_device(MetiqVault *v, const gchar *binding, GCancellable *cancel, GError **error)
{
    if (v->load != secret_load) {
        g_set_error_literal(error, METIQ_ERROR, METIQ_ERROR_UNSUPPORTED, "Device deletion requires Secret Service");
        return FALSE;
    }
    g_autoptr(GError) local = NULL;
    g_mutex_lock(&v->seed_lock);
    g_autoptr(SecretItem) token = secret_find(v->data, binding, "device-token", cancel, &local);
    g_autoptr(SecretItem) seed = local ? NULL : secret_find(v->data, binding, "seed", cancel, &local);
    gboolean ok = !local && (!token || secret_item_delete_sync(token, cancel, &local)) &&
                            (!seed || secret_item_delete_sync(seed, cancel, &local));
    g_mutex_unlock(&v->seed_lock);
    if (local) g_propagate_error(error, g_steal_pointer(&local));
    return ok;
}

gboolean vault_seed(MetiqVault *v, const gchar *profile, gboolean create, unsigned char seed[32],
                    GCancellable *cancel, GError **error)
{
    gboolean ok = FALSE;
    g_mutex_lock(&v->seed_lock);
    gchar *hex = vault_load(v, profile, "seed", cancel, error);
    if (hex && strlen(hex) == 64) {
        ok = sodium_hex2bin(seed, 32, hex, 64, NULL, NULL, NULL) == 0;
    } else if (!hex && !*error && create && !g_cancellable_set_error_if_cancelled(cancel, error)) {
        char encoded[65];
        randombytes_buf(seed, 32);
        sodium_bin2hex(encoded, sizeof encoded, seed, 32);
        ok = vault_store(v, profile, "seed", encoded, cancel, error);
        sodium_memzero(encoded, sizeof encoded);
    }
    if (!ok && !*error)
        g_set_error_literal(error, METIQ_ERROR, METIQ_ERROR_VAULT, "missing or invalid device seed");
    wipe_free(hex);
    g_mutex_unlock(&v->seed_lock);
    return ok;
}
