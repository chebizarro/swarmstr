#pragma once

#include "desktop-store.h"
#include <jansson.h>

/* Called on the per-binding storage owner, using the store obtained through
 * metiq_storage_open. task_id == NULL targets the binding's config document.
 * Inputs are borrowed; saved/list rows belong to the caller. Do not reenter
 * this module from a gateway callback except to read the durable projection. */
typedef struct {
    char *id, *task_id, *state, *failure_code;
    json_t *body;
} MetiqPendingEdit;
void metiq_pending_edit_free(MetiqPendingEdit *);
G_DEFINE_AUTOPTR_CLEANUP_FUNC(MetiqPendingEdit, metiq_pending_edit_free)

int metiq_pending_edits_list(MetiqDesktopStore *, const MetiqCacheBinding *, GPtrArray **rows);
int metiq_pending_edit_save(MetiqDesktopStore *, const MetiqCacheBinding *, const char *task_id,
    json_t *base, json_t *originals, json_t *changes, const json_t *cached_schema,
    gint64 now, MetiqPendingEdit **saved);
int metiq_pending_edit_discard(MetiqDesktopStore *, const MetiqCacheBinding *, const char *id);

/* Return the v4 response envelope (owned) or NULL for no definitive response.
 * The callback is pinned to one authenticated connection generation. */
typedef json_t *(*MetiqPendingEditCall)(const char *method, const json_t *params, gpointer);
typedef enum {
    METIQ_EDIT_DRAFT, METIQ_EDIT_SUBMITTING, METIQ_EDIT_APPLIED, METIQ_EDIT_CONFLICT, METIQ_EDIT_FAILED
} MetiqPendingEditState;
int metiq_pending_edit_submit(MetiqDesktopStore *, const MetiqCacheBinding *, const MetiqPendingEdit *reviewed,
    gint64 now, MetiqPendingEditCall, gpointer, MetiqPendingEditState *, gboolean *restart_pending);
json_t *metiq_pending_edit_assignments(const MetiqPendingEdit *);
int metiq_pending_edit_review(MetiqDesktopStore *, const MetiqCacheBinding *, gint64,
    MetiqPendingEditCall, gpointer, json_t **);
int metiq_pending_edit_revise(MetiqDesktopStore *, const MetiqCacheBinding *, const MetiqPendingEdit *,
    const json_t *keep, json_t *base, json_t *current, gint64);
int metiq_pending_edit_reconcile(MetiqDesktopStore *, const MetiqCacheBinding *, const char *task_id,
    gint64 now, MetiqPendingEditCall, gpointer, MetiqPendingEditState *);
