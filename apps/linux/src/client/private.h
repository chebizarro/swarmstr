#pragma once
#include "metiq-client.h"

gboolean metiq_valid_wss_endpoint(const gchar *endpoint);

G_DEFINE_AUTOPTR_CLEANUP_FUNC(json_t, json_decref)
#define FRAME_MAX (16u * 1024u * 1024u)
#define get json_object_get

static inline const gchar *str(const json_t *o, const gchar *key)
{
    return json_string_value(get(o, key));
}
gboolean valid(const char *definition, const json_t *value);
json_t *decode_frame(const void *data, gsize size, GError **error);
gchar *encode_request(const char *id, const char *method, const json_t *params, GError **error);
gboolean has_string(const json_t *array, const char *value);
gboolean go_space(gunichar c);
gchar *device_preimage(const json_t *connect);
gboolean sign_device(json_t *connect, const unsigned char seed[32]);
gboolean decode_npub(const char *npub, unsigned char key[32]);
gchar *vault_load(MetiqVault *, const gchar *, const gchar *, GCancellable *, GError **);
gboolean vault_store(MetiqVault *, const gchar *, const gchar *, const gchar *,
                     GCancellable *, GError **);
void wipe_free(gpointer);
gboolean vault_seed(MetiqVault *, const gchar *, gboolean, unsigned char[32],
                    GCancellable *, GError **);
