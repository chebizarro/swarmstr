#include "desktop-outbox.h"
#include <sqlite3.h>

gboolean metiq_outbox_transition(const char *from, const char *to)
{
    if (g_str_equal(from, "queued")) return g_str_equal(to, "sending");
    if (g_str_equal(from, "sending") &&
        (g_str_equal(to, "queued") || g_str_equal(to, "ambiguous"))) return TRUE;
    return (g_str_equal(from, "sending") || g_str_equal(from, "ambiguous")) &&
        (g_str_equal(to, "acknowledged") || g_str_equal(to, "failed"));
}

static int advance(MetiqDesktopStore *s, const MetiqCacheBinding *binding, MetiqOutboxRow *row,
    const char *next, json_t *receipt, const char *failure, gboolean *changed)
{
    if (!metiq_outbox_transition(row->state, next)) return SQLITE_MISUSE;
    g_autofree char *encoded = receipt ? json_dumps(receipt, JSON_COMPACT) : NULL;
    return metiq_desktop_store_outbox_update(s, binding, row, next, encoded, failure,
        g_get_real_time() / 1000, changed);
}

static const char *field(json_t *value, const char *key)
{
    return json_string_value(json_object_get(value, key));
}

static json_t *receipt_payload(json_t *response)
{
    return json_is_true(json_object_get(response, "ok")) ? json_object_get(response, "payload") : NULL;
}

static const char *submit_failure(json_t *response)
{
    if (!json_is_false(json_object_get(response, "ok"))) return NULL;
    const char *code = field(json_object_get(response, "error"), "code");
    return (!g_strcmp0(code, "INVALID_REQUEST") || !g_strcmp0(code, "NOT_LINKED") ||
        !g_strcmp0(code, "NOT_PAIRED")) ? code : NULL;
}

static const char *receipt_state(MetiqOutboxRow *row, json_t *receipt, const char **failure)
{
    if (g_strcmp0(field(receipt, "clientMessageId"), row->id) ||
        g_strcmp0(field(receipt, "sessionKey"), row->session)) return NULL;
    const char *state = field(receipt, "state"), *run = field(receipt, "runId");
    if (!g_strcmp0(state, "accepted") && run && *run) return "acknowledged";
    const char *reason = field(receipt, "reason");
    if (!g_strcmp0(state, "rejected") && reason && *reason) {
        *failure = reason;
        return "failed";
    }
    return NULL;
}

int metiq_outbox_drain(MetiqDesktopStore *s, const MetiqCacheBinding *authenticated,
    GHashTable *idle_sessions, gboolean reconcile, MetiqOutboxCall call, gpointer user_data)
{
    g_autoptr(GPtrArray) rows = NULL;
    int rc = metiq_desktop_store_outbox_rows(s, authenticated, &rows);
    if (rc) return rc;
    g_autoptr(GHashTable) blocked = g_hash_table_new(g_str_hash, g_str_equal);
    for (guint i = 0; i < rows->len; i++) {
        MetiqOutboxRow *row = g_ptr_array_index(rows, i);
        gboolean changed = FALSE, not_written = FALSE;
        MetiqOutboxRow current = *row;
        if (g_str_equal(current.state, "sending")) {
            rc = advance(s, authenticated, &current, "ambiguous", NULL, NULL, &changed);
            if (rc) return rc;
            if (!changed) continue;
            current.state = "ambiguous";
        }
        if (g_str_equal(current.state, "ambiguous") && reconcile) {
            json_auto_t *params = json_pack("{s:s}", "clientMessageId", current.id);
            if (!params) return SQLITE_NOMEM;
            json_auto_t *response = call("chat.submitStatus", params, &not_written, user_data);
            json_t *receipt = receipt_payload(response);
            const char *failure = NULL, *next = receipt_state(&current, receipt, &failure);
            if (next) {
                rc = advance(s, authenticated, &current, next, receipt, failure, &changed);
                if (rc) return rc;
                if (changed && g_str_equal(next, "acknowledged")) continue;
            }
        }
        if (!g_hash_table_add(blocked, current.session) || !g_str_equal(current.state, "queued") ||
            !g_hash_table_contains(idle_sessions, current.session)) continue;
        json_auto_t *params = json_loads(current.body, JSON_REJECT_DUPLICATES, NULL);
        if (g_strcmp0(field(params, "sessionKey"), current.session) || !field(params, "text") ||
            json_object_set_new(params, "clientMessageId", json_string(current.id))) continue;
        rc = advance(s, authenticated, &current, "sending", NULL, NULL, &changed);
        if (rc) return rc;
        if (!changed) continue;
        current.state = "sending";
        not_written = FALSE;
        json_auto_t *response = call("chat.submit", params, &not_written, user_data);
        json_t *receipt = receipt_payload(response);
        const char *failure = submit_failure(response);
        const char *next = failure ? "failed" : receipt_state(&current, receipt, &failure);
        rc = advance(s, authenticated, &current, next ? next : not_written ? "queued" : "ambiguous",
            next ? receipt : NULL, failure, &changed);
        if (rc) return rc;
    }
    return SQLITE_OK;
}
