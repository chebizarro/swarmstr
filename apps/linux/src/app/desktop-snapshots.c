#include "desktop-snapshots.h"
#include "controller.h"

void desktop_history_clear(DesktopHistory *history)
{
    g_clear_pointer(&history->latest, json_decref);
    g_clear_pointer(&history->older, json_decref);
    g_clear_pointer(&history->before, g_free);
}

static json_t *entries(const json_t *reply)
{
    json_t *rows = json_object_get(reply, "messages");
    return json_is_array(rows) ? rows : json_object_get(reply, "entries");
}

static gboolean valid(const char *session, const json_t *reply)
{
    const char *source = app_string(reply, "sessionKey");
    if (!source) source = app_string(reply, "session_id");
    return (!source || !g_strcmp0(source, session)) && json_is_array(entries(reply));
}

static void set_before(DesktopHistory *history, const json_t *reply)
{
    g_free(history->before);
    history->before = g_strdup(app_string(reply, "olderCursor"));
}

static void append(json_t *rows, const json_t *page, GHashTable *seen)
{
    size_t i;
    json_t *row;
    json_array_foreach(page, i, row) {
        const char *id = app_string(row, "entry_id");
        if (!id || g_hash_table_add(seen, (gpointer)id)) json_array_append(rows, row);
    }
}

gboolean desktop_history_apply(DesktopHistory *history, const char *session, const json_t *reply, const json_t *request)
{
    if (!valid(session, reply)) return FALSE;
    const char *kind = app_string(reply, "kind");
    gboolean delta = !g_strcmp0(kind, "delta");
    if (kind && ((!delta && g_strcmp0(kind, "full")) || !app_string(reply, "deltaCursor"))) return FALSE;
    if (delta) {
        const char *cursor = app_string(request, "cursor");
        if (!cursor || g_strcmp0(cursor, app_string(history->latest, "deltaCursor")) ||
            g_strcmp0(session, app_string(history->latest, "sessionKey"))) return FALSE;
        json_t *asked = json_object_get(request, "knownState"), *stored = json_object_get(history->latest, "stateRevision");
        if (asked != stored && !json_equal(asked, stored)) return FALSE;
    } else {
        g_clear_pointer(&history->older, json_decref);
        set_before(history, reply);
    }
    g_autoptr(json_t) rows = json_array();
    g_autoptr(GHashTable) seen = g_hash_table_new(g_str_hash, g_str_equal);
    if (delta) append(rows, entries(history->latest), seen);
    append(rows, entries(reply), seen);
    if (json_array_size(rows) > 500) {
        g_clear_pointer(&history->before, g_free);
        g_clear_pointer(&history->older, json_decref);
        while (json_array_size(rows) > 500) json_array_remove(rows, 0);
    }
    json_t *latest = delta ? json_copy(history->latest) : json_object();
    json_object_update(latest, (json_t *)reply);
    json_object_set_new(latest, "sessionKey", json_string(session));
    json_object_set(latest, "messages", rows);
    json_object_del(latest, "entries");
    json_decref(history->latest);
    history->latest = latest;
    return TRUE;
}

gboolean desktop_history_prepend(DesktopHistory *history, const char *session, const json_t *reply, const char *before)
{
    if (!before || g_strcmp0(before, history->before) || g_strcmp0(app_string(reply, "kind"), "full") ||
        g_strcmp0(app_string(history->latest, "sessionKey"), session) || !valid(session, reply)) return FALSE;
    json_t *older = json_array();
    g_autoptr(GHashTable) seen = g_hash_table_new(g_str_hash, g_str_equal);
    append(older, entries(reply), seen);
    append(older, history->older, seen);
    while (json_array_size(older) > 500) json_array_remove(older, 0);
    json_decref(history->older);
    history->older = older;
    set_before(history, json_array_size(older) < 500 ? reply : NULL);
    return TRUE;
}

json_t *desktop_history_display(const DesktopHistory *history)
{
    if (!history->latest) return NULL;
    g_autoptr(GHashTable) seen = g_hash_table_new(g_str_hash, g_str_equal);
    json_t *display = json_array();
    append(display, history->older, seen);
    append(display, entries(history->latest), seen);
    return display;
}

json_t *desktop_history_save(const DesktopHistory *history)
{
    if (g_strcmp0(app_string(history->latest, "cachePolicy"), "allowed")) return json_null();
    json_t *safe = json_array();
    size_t i;
    json_t *row;
    json_array_foreach(entries(history->latest), i, row) {
        const char *role = app_string(row, "role"), *text = app_string(row, "text");
        if (text && (!g_strcmp0(role, "user") || !g_strcmp0(role, "assistant")))
            json_array_append_new(safe, json_pack("{s:s,s:s}", "role", role, "text", text));
    }
    return safe;
}

json_t *desktop_sessions_save(const json_t *reply)
{
    json_t *safe = json_array();
    size_t i;
    json_t *row;
    json_array_foreach(json_object_get(reply, "sessions"), i, row) {
        const char *key = app_string(row, "key");
        if (key && !g_strcmp0(app_string(row, "cachePolicy"), "allowed")) {
            const char *title = app_string(row, "label");
            const char *agent = app_string(row, "agentId");
            json_t *entry = json_pack("{s:s,s:s,s:s}", "key", key, "label", title ? title : key, "cachePolicy", "allowed");
            if (agent && *agent) json_object_set_new(entry, "agentId", json_string(agent));
            json_array_append_new(safe, entry);
            if (json_array_size(safe) == 100) break;
        }
    }
    return json_pack("{s:o}", "sessions", safe);
}

gboolean desktop_saved_session(const json_t *projection, const char *session)
{
    size_t i;
    json_t *row;
    json_array_foreach(json_object_get(projection, "sessions"), i, row) {
        if (!g_strcmp0(session, app_string(row, "key")) && !g_strcmp0(app_string(row, "cachePolicy"), "allowed")) return TRUE;
    }
    return FALSE;
}
