#pragma once

#include "desktop-store.h"
#include <sqlite3.h>

/* Configure the per-binding retention budget before accessing snapshots. */
void metiq_desktop_store_set_retention_bytes(MetiqDesktopStore *, guint64);

/* Borrows the unlocked connection, only on the existing serial store owner. */
int metiq_desktop_store_pending_db(MetiqDesktopStore *, const MetiqCacheBinding *, sqlite3 **);
