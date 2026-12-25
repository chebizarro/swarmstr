#pragma once

#include "desktop-store.h"
#include <jansson.h>

/* Called by the serial store owner.  A transport may certify not_written only
 * when it knows dispatch never started.  The caller owns the returned JSON. */
typedef json_t *(*MetiqOutboxCall)(const char *method, json_t *params,
    gboolean *not_written, gpointer user_data);

gboolean metiq_outbox_transition(const char *from, const char *to);
int metiq_outbox_drain(MetiqDesktopStore *store, const MetiqCacheBinding *authenticated,
    GHashTable *idle_sessions, gboolean reconcile, MetiqOutboxCall call, gpointer user_data);
