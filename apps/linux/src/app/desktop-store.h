#pragma once

#include <gio/gio.h>
#include <jansson.h>

typedef struct MetiqDesktopStore MetiqDesktopStore;
typedef struct {
    const char *profile, *credential, *device, *role;
} MetiqCacheBinding;

typedef enum {
    METIQ_CACHE_SESSIONS, METIQ_CACHE_HISTORY, METIQ_CACHE_TASKS,
    METIQ_CACHE_CONFIG, METIQ_CACHE_CONFIG_SCHEMA, METIQ_CACHE_AGENTS
} MetiqSnapshotKind;

/* A dedicated non-UI owner serializes all calls for a namespace.
 * NULL authenticated means offline reopen, not permission to initialize.
 * NULL collection selects the default Secret Service collection. */
int metiq_desktop_store_open(MetiqDesktopStore **out, const char *root,
    const MetiqCacheBinding *binding, const MetiqCacheBinding *authenticated,
    gboolean enabled, const char *collection);
void metiq_desktop_store_close(MetiqDesktopStore **store);
int metiq_desktop_store_purge(MetiqDesktopStore **store);
int metiq_desktop_store_purge_binding(const char *root, const MetiqCacheBinding *binding,
    const char *collection);
int metiq_desktop_store_remove_history(MetiqDesktopStore *, const MetiqCacheBinding *, const char *session);
int metiq_desktop_store_snapshot(MetiqDesktopStore *store, const MetiqCacheBinding *binding,
    MetiqSnapshotKind kind, const char *lookup, gboolean incognito, gboolean allowed,
    gint64 now, const char *display_json, char **result);
/* Edit snapshots use RPC-facing projections; a NULL projection reads them back. */
int metiq_desktop_store_edit_snapshot(MetiqDesktopStore *, const MetiqCacheBinding *,
    MetiqSnapshotKind, gint64 now, const json_t *projection, json_t **result);
typedef struct {
    char *id, *session, *body, *state;
} MetiqOutboxRow;

#define METIQ_OUTBOX_DUPLICATE_WARNING "The original may already have been sent. Sending this draft creates a new message and may duplicate it."
typedef enum { METIQ_OUTBOX_EDIT, METIQ_OUTBOX_DISMISS, METIQ_OUTBOX_COPY } MetiqOutboxAction;
int metiq_desktop_store_outbox_action(MetiqDesktopStore *store, const MetiqCacheBinding *binding,
    const char *session, const char *id, MetiqOutboxAction action, const char *text,
    gint64 now, gboolean *applied, char **draft);

int metiq_desktop_store_outbox_sessions(MetiqDesktopStore *store, const MetiqCacheBinding *binding,
    GPtrArray **sessions);
int metiq_desktop_store_outbox_transcript(MetiqDesktopStore *store, const MetiqCacheBinding *binding,
    const char *session, const char *id, gint64 now);
int metiq_desktop_store_outbox_rows(MetiqDesktopStore *store, const MetiqCacheBinding *binding,
    GPtrArray **rows);
int metiq_desktop_store_outbox_update(MetiqDesktopStore *store, const MetiqCacheBinding *binding,
    const MetiqOutboxRow *row, const char *next, const char *receipt, const char *failure,
    gint64 now, gboolean *changed);

int metiq_desktop_store_enqueue_text(MetiqDesktopStore *store, const MetiqCacheBinding *binding,
    const char *lookup, gboolean incognito, gboolean allowed, gint64 now,
    const char *body_json, char **message_id);
