#pragma once

#include "desktop-store.h"
#include <sqlite3.h>

/* Borrows the unlocked connection, only on the existing serial store owner. */
int metiq_desktop_store_pending_db(MetiqDesktopStore *, const MetiqCacheBinding *, sqlite3 **);
