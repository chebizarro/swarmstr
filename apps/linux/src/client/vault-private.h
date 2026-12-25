#pragma once
#include "metiq-client.h"

gchar *vault_load(MetiqVault *, const gchar *, const gchar *, GCancellable *, GError **);
gboolean vault_store(MetiqVault *, const gchar *, const gchar *, const gchar *,
                     GCancellable *, GError **);
void wipe_free(gpointer);
gboolean vault_seed(MetiqVault *, const gchar *, gboolean, unsigned char[32],
                    GCancellable *, GError **);
