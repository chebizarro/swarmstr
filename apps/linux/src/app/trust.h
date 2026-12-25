#pragma once
#include "metiq-client.h"
G_DEFINE_AUTOPTR_CLEANUP_FUNC(json_t, json_decref)

#define METIQ_APP_ID "org.metiq.Desktop"

typedef enum { APP_TRANSPORT_LOCAL, APP_TRANSPORT_WSS, APP_TRANSPORT_UNSUPPORTED } AppTransport;
#define APP_FIPS_UNAVAILABLE "FIPS is unavailable: no verified host FIPS transport. Pair a separate WSS profile for remote access."
gboolean app_reject_unqualified_fips(const json_t *profile, GError **error);
AppTransport app_transport(const json_t *profile);
json_t *app_gateway_profile(AppTransport, const char *endpoint);
json_t *app_pairing_auth(const json_t *profile, const char *path, const char *code, GError **error);
json_t *app_local_profile(const char *endpoint);
char *app_profile_slot(const json_t *profile);
json_t *app_local_bootstrap(const char *path, GError **error);
void app_wipe_entry_copy(char *text);
const char *app_string(const json_t *object, const char *key);
gboolean app_contains(const json_t *array, const char *string);
