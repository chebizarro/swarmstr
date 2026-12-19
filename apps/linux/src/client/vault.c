#include "private.h"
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

static gchar *secret_load(gpointer data G_GNUC_UNUSED, const gchar *profile,
                          const gchar *slot, GCancellable *cancel, GError **error)
{
    gchar *password = secret_password_lookup_sync(&schema, cancel, error,
                                                   "profile", profile, "slot", slot, NULL);
    gchar *result = g_strdup(password);
    if (password) secret_password_free(password);
    return result;
}

static gboolean secret_store(gpointer data G_GNUC_UNUSED, const gchar *profile,
                              const gchar *slot, const gchar *value,
                              GCancellable *cancel, GError **error)
{
    return secret_password_store_sync(&schema, SECRET_COLLECTION_DEFAULT,
        "Metiq gateway device credential", value, cancel, error,
        "profile", profile, "slot", slot, NULL);
}

MetiqVault *metiq_vault_new_secret_service(void)
{
    return metiq_vault_new(secret_load, secret_store, NULL, NULL);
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
