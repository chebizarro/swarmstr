#pragma once

#include "desktop-store.h"
#include <jansson.h>

#define METIQ_OFFLINE_NOTICE "Saves eligible chat data and queued messages on this device in an encrypted store. Offline data may not reflect access revoked while disconnected."

gboolean metiq_storage_default(const char *transport, const char *service);
/* Managed onboarding is the only source of this association. */
gboolean metiq_storage_record_managed_service(const json_t *profile, const char *service);
gboolean metiq_storage_enabled(const json_t *profile);
gboolean metiq_storage_set_choice(const json_t *profile, gboolean enabled);
char *metiq_storage_saved_device(const json_t *profile);
int metiq_storage_purge(const json_t *profile, const char *collection);
int metiq_storage_open(const json_t *profile, const char *device, gboolean authenticated, const char *collection, MetiqDesktopStore **store);
