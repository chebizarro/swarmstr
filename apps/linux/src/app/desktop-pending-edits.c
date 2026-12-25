#include "desktop-pending-edits.h"
#include "desktop-store-private.h"
#include <string.h>

#define EDIT_COLUMNS "SELECT row_id,kind,target_lookup,body,state,failure_code FROM pending_edit"

static gboolean equal(const char *a, const char *b) { return g_strcmp0(a, b) == 0; }
static const char *string_at(const json_t *o, const char *key) { return json_string_value(json_object_get(o, key)); }
static const char *kind(const char *id) { return id ? "task" : "config"; }
static const char *lookup(const char *id) { return id ? id : "config"; }
static const char *base_key(const char *id) { return id ? "expected_revision" : "baseHash"; }

void metiq_pending_edit_free(MetiqPendingEdit *row)
{
    if (!row) return;
    g_free(row->id);
    g_free(row->task_id);
    g_free(row->state);
    g_free(row->failure_code);
    json_decref(row->body);
    g_free(row);
}

static void free_row(gpointer row) { metiq_pending_edit_free(row); }

static MetiqPendingEdit *decode(sqlite3_stmt *st)
{
    MetiqPendingEdit *row = g_new0(MetiqPendingEdit, 1);
    row->id = g_strdup((const char *)sqlite3_column_text(st, 0));
    if (equal((const char *)sqlite3_column_text(st, 1), "task"))
        row->task_id = g_strdup((const char *)sqlite3_column_text(st, 2));
    row->body = json_loads((const char *)sqlite3_column_text(st, 3), JSON_REJECT_DUPLICATES, NULL);
    row->state = g_strdup((const char *)sqlite3_column_text(st, 4));
    row->failure_code = g_strdup((const char *)sqlite3_column_text(st, 5));
    if (json_is_object(row->body)) return row;
    metiq_pending_edit_free(row);
    return NULL;
}

static int read_one(sqlite3 *db, const char *id, MetiqPendingEdit **row)
{
    sqlite3_stmt *st = NULL;
    int rc = sqlite3_prepare_v2(db, EDIT_COLUMNS " WHERE kind=? AND target_lookup=?", -1, &st, NULL);
    *row = NULL;
    if (!rc) rc = sqlite3_bind_text(st, 1, kind(id), -1, SQLITE_STATIC);
    if (!rc) rc = sqlite3_bind_text(st, 2, lookup(id), -1, SQLITE_STATIC);
    if (!rc) {
        rc = sqlite3_step(st);
        if (rc == SQLITE_ROW) rc = (*row = decode(st)) ? SQLITE_OK : SQLITE_CORRUPT;
        if (rc == SQLITE_DONE) rc = SQLITE_OK;
    }
    sqlite3_finalize(st);
    return rc;
}

int metiq_pending_edits_list(MetiqDesktopStore *store, const MetiqCacheBinding *binding, GPtrArray **rows)
{
    sqlite3 *db;
    *rows = NULL;
    int rc = metiq_desktop_store_pending_db(store, binding, &db);
    if (rc) return rc;
    sqlite3_stmt *st = NULL;
    rc = sqlite3_prepare_v2(db, EDIT_COLUMNS " ORDER BY created_ms,row_id", -1, &st, NULL);
    g_autoptr(GPtrArray) result = g_ptr_array_new_with_free_func(free_row);
    if (!rc) {
        while ((rc = sqlite3_step(st)) == SQLITE_ROW) {
            MetiqPendingEdit *row = decode(st);
            if (!row) { rc = SQLITE_CORRUPT; break; }
            g_ptr_array_add(result, row);
        }
        if (rc == SQLITE_DONE) { rc = SQLITE_OK; *rows = g_steal_pointer(&result); }
    }
    sqlite3_finalize(st);
    return rc;
}

static gboolean safe_value(const json_t *value)
{
    if (!value || json_is_object(value)) return FALSE;
    if (json_is_string(value)) {
        const char *text = json_string_value(value);
        return strlen(text) == json_string_length(value) && !strstr(text, "[REDACTED]");
    }
    if (json_is_array(value)) {
        size_t i;
        json_t *item;
        json_array_foreach(value, i, item)
            if (!json_is_string(item) || !safe_value(item)) return FALSE;
    }
    return TRUE;
}

static gboolean allowed(const json_t *field, const json_t *value)
{
    if (!json_is_true(json_object_get(field, "editable")) || !json_is_false(json_object_get(field, "sensitive")) ||
        !safe_value(value)) return FALSE;
    if (json_is_null(value)) return json_is_true(json_object_get(field, "nullable"));
    const char *type = string_at(field, "type");
    if (equal(type, "bool")) return json_is_boolean(value);
    if (equal(type, "string")) return json_is_string(value);
    if (equal(type, "integer")) return json_is_integer(value);
    if (equal(type, "number")) return json_is_number(value);
    if (equal(type, "stringList")) return json_is_array(value);
    if (equal(type, "enum") && json_is_string(value)) {
        size_t i;
        json_t *option;
        json_array_foreach(json_object_get(field, "enum"), i, option)
            if (json_equal(option, value)) return TRUE;
    }
    return FALSE;
}

static json_t *invalid_fields(const json_t *schema, json_t *assignments)
{
    json_t *fields = json_object_get(schema, "fields");
    if (json_integer_value(json_object_get(schema, "schemaVersion")) != 1 || !json_is_array(fields)) return NULL;
    json_t *invalid = json_array();
    const char *path;
    json_t *value;
    json_object_foreach(assignments, path, value) {
        size_t i, matches = 0;
        const json_t *found = NULL;
        json_t *field;
        json_array_foreach(fields, i, field)
            if (equal(string_at(field, "path"), path)) { matches++; found = field; }
        if (matches != 1 || !allowed(found, value)) json_array_append_new(invalid, json_string(path));
    }
    return invalid;
}

static char *trim(const char *text)
{
    if (!text || !g_utf8_validate(text, -1, NULL)) return NULL;
    while (*text && g_unichar_isspace(g_utf8_get_char(text))) text = g_utf8_next_char(text);
    const char *end = text + strlen(text);
    while (end > text) {
        const char *prev = g_utf8_find_prev_char(text, end);
        if (!g_unichar_isspace(g_utf8_get_char(prev))) break;
        end = prev;
    }
    return g_strndup(text, end - text);
}

static gboolean text_size(const char *s, gsize limit) { return s && *s && strlen(s) <= limit; }

static json_t *task_value(const char *key, json_t *value)
{
    if (equal(key, "dependencies") && json_is_array(value) && json_array_size(value) <= 64) {
        json_auto_t *ids = json_array();
        g_autoptr(GHashTable) seen = g_hash_table_new_full(g_str_hash, g_str_equal, g_free, NULL);
        size_t i;
        json_t *item;
        json_array_foreach(value, i, item) {
            if (!json_is_string(item) || !safe_value(item)) return NULL;
            g_autofree char *id = trim(json_string_value(item));
            if (!text_size(id, 256) || g_hash_table_contains(seen, id)) return NULL;
            json_array_append_new(ids, json_string(id));
            g_hash_table_add(seen, g_steal_pointer(&id));
        }
        return g_steal_pointer(&ids);
    }
    if (!json_is_string(value) || !safe_value(value)) return NULL;
    const char *text = json_string_value(value);
    g_autofree char *clean = trim(text);
    if (equal(key, "title") && text_size(clean, 512)) return json_string(clean);
    if (equal(key, "instructions") && clean && *clean && text_size(text, 16384)) return json_incref(value);
    if (equal(key, "priority") && (equal(text, "low") || equal(text, "medium") || equal(text, "high"))) return json_incref(value);
    if (equal(key, "assigned_agent") && clean) {
        g_autofree char *lower = g_utf8_strdown(clean, -1);
        if (text_size(lower, 64)) return json_string(lower);
    }
    return NULL;
}

json_t *metiq_pending_edit_assignments(const MetiqPendingEdit *edit)
{
    json_t *moves = json_object_get(edit->body, "changes");
    if (edit->task_id) return json_copy(moves);
    json_t *result = json_object();
    size_t i;
    json_t *item;
    json_array_foreach(moves, i, item) json_object_set(result, string_at(item, "path"), json_object_get(item, "value"));
    return result;
}

static json_t *wire_changes(const char *task_id, json_t *moves)
{
    if (task_id) return json_incref(moves);
    json_t *result = json_array();
    const char *path;
    json_t *value;
    json_object_foreach(moves, path, value) json_array_append_new(result, json_pack("{s:s,s:O}", "path", path, "value", value));
    return result;
}

int metiq_pending_edit_save(MetiqDesktopStore *store, const MetiqCacheBinding *binding, const char *task_id,
    json_t *base, json_t *originals, json_t *changes, const json_t *schema, gint64 now, MetiqPendingEdit **saved)
{
    sqlite3 *db;
    *saved = NULL;
    int rc = metiq_desktop_store_pending_db(store, binding, &db);
    if (rc) return rc;
    if (now < 0 || !json_is_object(originals) || !json_object_size(changes)) return SQLITE_MISMATCH;
    if (!task_id) {
        const char *hash = json_string_value(base);
        if (!hash || json_string_length(base) != 64 || strspn(hash, "0123456789abcdef") != 64) return SQLITE_MISMATCH;
        json_auto_t *invalid = invalid_fields(schema, changes);
        if (!invalid || json_array_size(invalid)) return SQLITE_MISMATCH;
    } else {
        json_int_t rev = json_integer_value(base);
        g_autofree char *clean = trim(task_id);
        if (!text_size(clean, 256) || !equal(task_id, clean) || rev < 1 || rev > 9007199254740991LL) return SQLITE_MISMATCH;
    }

    g_autoptr(MetiqPendingEdit) old = NULL;
    rc = read_one(db, task_id, &old);
    if (rc) return rc;
    if (old && equal(old->state, "applied")) {
        rc = metiq_pending_edit_discard(store, binding, old->id);
        if (rc) return rc;
        g_clear_pointer(&old, metiq_pending_edit_free);
    }
    if (old && (!equal(old->state, "draft") || !json_equal(json_object_get(old->body, base_key(task_id)), base))) return SQLITE_CONSTRAINT;
    json_auto_t *merged = old ? metiq_pending_edit_assignments(old) : json_object();
    json_auto_t *first = old ? json_copy(json_object_get(old->body, "originals")) : json_object();
    const char *key;
    json_t *value;
    json_object_foreach(changes, key, value) {
        json_t *original = json_object_get(originals, key);
        if ((!task_id || original) && !safe_value(original)) return SQLITE_MISMATCH;
        if (!json_object_get(merged, key)) json_object_set(first, key, original ? original : json_null());
        json_auto_t *normalized = task_id ? task_value(key, value) : json_incref(value);
        if (!normalized) return SQLITE_MISMATCH;
        json_object_set(merged, key, normalized);
    }
    if (!task_id) {
        json_auto_t *invalid = invalid_fields(schema, merged);
        if (json_object_size(merged) > 32 || !invalid || json_array_size(invalid)) return SQLITE_MISMATCH;
    }
    json_auto_t *body = json_pack("{s:O,s:O,s:o}", base_key(task_id), base, "originals", first,
                                  "changes", wire_changes(task_id, merged));
    if (task_id) json_object_set_new(body, "task_id", json_string(task_id));
    g_autofree char *wire = json_dumps(body, JSON_COMPACT | JSON_SORT_KEYS);
    if (!wire) return SQLITE_NOMEM;
    if (task_id && strlen(wire) > 64 * 1024) return SQLITE_TOOBIG;
    g_autofree char *id = old ? g_strdup(old->id) : g_uuid_string_random();
    sqlite3_stmt *st = NULL;
    rc = sqlite3_prepare_v2(db, "INSERT INTO pending_edit(row_id,kind,target_lookup,body,created_ms,updated_ms) VALUES (?,?,?,?,?,?5) "
        "ON CONFLICT(kind,target_lookup) DO UPDATE SET body=excluded.body,updated_ms=excluded.updated_ms "
        "WHERE pending_edit.state='draft' AND pending_edit.body=?6", -1, &st, NULL);
    g_autofree char *old_wire = old ? json_dumps(old->body, JSON_COMPACT | JSON_SORT_KEYS) : NULL;
    if (!rc) rc = sqlite3_bind_text(st, 1, id, -1, SQLITE_STATIC);
    if (!rc) rc = sqlite3_bind_text(st, 2, kind(task_id), -1, SQLITE_STATIC);
    if (!rc) rc = sqlite3_bind_text(st, 3, lookup(task_id), -1, SQLITE_STATIC);
    if (!rc) rc = sqlite3_bind_text(st, 4, wire, -1, SQLITE_STATIC);
    if (!rc) rc = sqlite3_bind_int64(st, 5, now);
    if (!rc) rc = sqlite3_bind_text(st, 6, old_wire, -1, SQLITE_STATIC);
    if (!rc) {
        rc = sqlite3_step(st);
        if (rc == SQLITE_DONE) rc = sqlite3_changes(db) == 1 ? SQLITE_OK : SQLITE_CONSTRAINT;
    }
    sqlite3_finalize(st);
    if (!rc) {
        *saved = g_new0(MetiqPendingEdit, 1);
        **saved = (MetiqPendingEdit){g_steal_pointer(&id), g_strdup(task_id), g_strdup("draft"), NULL, g_steal_pointer(&body)};
    }
    return rc;
}

int metiq_pending_edit_discard(MetiqDesktopStore *store, const MetiqCacheBinding *binding, const char *id)
{
    sqlite3 *db;
    int rc = metiq_desktop_store_pending_db(store, binding, &db);
    if (rc) return rc;
    sqlite3_stmt *st = NULL;
    rc = sqlite3_prepare_v2(db, "DELETE FROM pending_edit WHERE row_id=? AND state!='submitting'", -1, &st, NULL);
    if (!rc) rc = sqlite3_bind_text(st, 1, id, -1, SQLITE_STATIC);
    if (!rc) {
        rc = sqlite3_step(st);
        if (rc == SQLITE_DONE) rc = sqlite3_changes(db) == 1 ? SQLITE_OK : SQLITE_CONSTRAINT;
    }
    sqlite3_finalize(st);
    return rc;
}

static const char *const states[] = {"draft", "submitting", "applied", "conflict", "failed"};

static int transition(sqlite3 *db, const MetiqPendingEdit *row, const char *from, MetiqPendingEditState to,
                      const char *code, json_t *body, gint64 now, MetiqPendingEditState *state)
{
    g_autofree char *wire = body ? json_dumps(body, JSON_COMPACT | JSON_SORT_KEYS) : NULL;
    g_autofree char *reviewed = equal(from, "draft") ? json_dumps(row->body, JSON_COMPACT | JSON_SORT_KEYS) : NULL;
    if ((body && !wire) || (equal(from, "draft") && !reviewed)) return SQLITE_NOMEM;
    sqlite3_stmt *st = NULL;
    int rc = sqlite3_prepare_v2(db, "UPDATE pending_edit SET state=?,failure_code=?,body=COALESCE(?,body),updated_ms=? "
        "WHERE row_id=? AND state=? AND (?7 IS NULL OR body=?7)", -1, &st, NULL);
    if (!rc) rc = sqlite3_bind_text(st, 1, states[to], -1, SQLITE_STATIC);
    if (!rc) rc = sqlite3_bind_text(st, 2, code, -1, SQLITE_STATIC);
    if (!rc) rc = sqlite3_bind_text(st, 3, wire, -1, SQLITE_STATIC);
    if (!rc) rc = sqlite3_bind_int64(st, 4, now);
    if (!rc) rc = sqlite3_bind_text(st, 5, row->id, -1, SQLITE_STATIC);
    if (!rc) rc = sqlite3_bind_text(st, 6, from, -1, SQLITE_STATIC);
    if (!rc) rc = sqlite3_bind_text(st, 7, reviewed, -1, SQLITE_STATIC);
    if (!rc) {
        rc = sqlite3_step(st);
        if (rc == SQLITE_DONE) rc = sqlite3_changes(db) == 1 ? SQLITE_OK : SQLITE_CONSTRAINT;
    }
    sqlite3_finalize(st);
    if (!rc) *state = to;
    return rc;
}

static json_t *schema_check(MetiqPendingEditCall call, gpointer data, json_t *changes)
{
    json_auto_t *empty = json_object();
    json_auto_t *reply = call("config.desktopSchema", empty, data);
    return json_is_true(json_object_get(reply, "ok")) ? invalid_fields(json_object_get(reply, "payload"), changes) : NULL;
}

static int schema_failed(sqlite3 *db, const MetiqPendingEdit *row, json_t *invalid,
                         gint64 now, MetiqPendingEditState *state)
{
    json_auto_t *body = json_deep_copy(row->body);
    json_auto_t *changes = metiq_pending_edit_assignments(row);
    json_t *originals = json_object_get(body, "originals");
    size_t i;
    json_t *name;
    json_array_foreach(invalid, i, name) {
        json_object_del(originals, json_string_value(name));
        json_object_del(changes, json_string_value(name));
    }
    json_object_set(body, "invalid_fields", invalid);
    json_object_set_new(body, "changes", wire_changes(NULL, changes));
    return transition(db, row, row->state, METIQ_EDIT_FAILED, "schema_changed", body, now, state);
}

int metiq_pending_edit_submit(MetiqDesktopStore *store, const MetiqCacheBinding *binding,
    const MetiqPendingEdit *reviewed, gint64 now, MetiqPendingEditCall call, gpointer data,
    MetiqPendingEditState *state, gboolean *restart_pending)
{
    if (!reviewed || !call || !state || !restart_pending || now < 0) return SQLITE_MISUSE;
    *restart_pending = FALSE;
    sqlite3 *db;
    int rc = metiq_desktop_store_pending_db(store, binding, &db);
    if (rc) return rc;
    g_autoptr(MetiqPendingEdit) row = NULL;
    rc = read_one(db, reviewed->task_id, &row);
    if (rc) return rc;
    if (!row || !equal(row->id, reviewed->id) || !equal(row->state, "draft") || !json_equal(row->body, reviewed->body))
        return SQLITE_CONSTRAINT;
    rc = transition(db, row, "draft", METIQ_EDIT_SUBMITTING, NULL, NULL, now, state);
    if (rc) return rc;
    g_free(row->state); row->state = g_strdup("submitting");
    json_auto_t *changes = metiq_pending_edit_assignments(row);
    if (!row->task_id) {
        json_auto_t *invalid = schema_check(call, data, changes);
        if (!invalid) {
            rc = transition(db, row, "submitting", METIQ_EDIT_DRAFT, NULL, NULL, now, state);
            return rc ? rc : SQLITE_IOERR; // No mutation dispatched.
        }
        if (json_array_size(invalid)) return schema_failed(db, row, invalid, now, state);
    }
    json_auto_t *params = json_copy(row->body);
    json_object_del(params, "originals");
    if (!row->task_id) json_object_set_new(params, "restart", json_string("defer"));
    json_auto_t *reply = call(row->task_id ? "tasks.update" : "config.desktopPatch", params, data);
    json_t *ok = json_object_get(reply, "ok"), *payload = json_object_get(reply, "payload");
    json_t *error = json_object_get(reply, "error");
    if (json_is_false(ok) && string_at(error, "code")) {
        if (!row->task_id) {
            json_auto_t *invalid = schema_check(call, data, changes);
            if (json_array_size(invalid)) return schema_failed(db, row, invalid, now, state);
        }
        const char *resource = string_at(json_object_get(error, "details"), "resource");
        g_autofree char *expected = row->task_id ? g_strconcat("task:", row->task_id, NULL) : g_strdup("config");
        if (equal(string_at(error, "code"), "INVALID_REQUEST") && equal(resource, expected))
            return transition(db, row, "submitting", METIQ_EDIT_CONFLICT, NULL, NULL, now, state);
        return transition(db, row, "submitting", METIQ_EDIT_FAILED, "rejected", NULL, now, state);
    }
    if (!json_is_true(ok)) return SQLITE_OK; // Leave submitting for fresh read after disconnect.
    if (row->task_id) {
        json_t *task = json_object_get(payload, "task");
        if (!equal(string_at(task, "task_id"), row->task_id) || !json_is_integer(json_object_get(task, "revision"))) return SQLITE_OK;
    } else if (!json_is_true(json_object_get(payload, "ok")) || !string_at(payload, "hash") ||
               !json_is_boolean(json_object_get(payload, "restart_pending"))) return SQLITE_OK;
    rc = transition(db, row, "submitting", METIQ_EDIT_APPLIED, NULL, NULL, now, state);
    if (!rc && !row->task_id) *restart_pending = json_is_true(json_object_get(payload, "restart_pending"));
    return rc;
}

int metiq_pending_edit_revise(MetiqDesktopStore *store, const MetiqCacheBinding *binding,
    const MetiqPendingEdit *reviewed, const json_t *keep, json_t *base, json_t *current, gint64 now)
{
    sqlite3 *db;
    int rc = metiq_desktop_store_pending_db(store, binding, &db);
    if (rc) return rc;
    g_autoptr(MetiqPendingEdit) row = NULL;
    rc = read_one(db, reviewed->task_id, &row);
    if (rc) return rc;
    if (!row || !equal(row->id, reviewed->id) || !equal(row->state, reviewed->state) ||
        equal(row->state, "submitting") || !json_equal(row->body, reviewed->body)) return SQLITE_CONSTRAINT;
    json_auto_t *changes = metiq_pending_edit_assignments(row);
    json_auto_t *originals = json_object();
    json_t *source = base ? current : json_object_get(row->body, "originals");
    const char *key; json_t *value; void *tmp;
    json_object_foreach_safe(changes, tmp, key, value) {
        if (!json_is_true(json_object_get(keep, key))) json_object_del(changes, key);
        else {
            json_t *original = json_object_get(source, key);
            if (original && !safe_value(original)) return SQLITE_MISMATCH;
            json_object_set(originals, key, original ?: json_null());
        }
    }
    if (!json_object_size(changes)) return metiq_pending_edit_discard(store, binding, row->id);
    json_auto_t *body = json_copy(row->body);
    json_object_set_new(body, "changes", wire_changes(row->task_id, changes));
    json_object_set(body, "originals", originals);
    if (base) {
        json_object_set(body, base_key(row->task_id), base);
        json_object_del(body, "invalid_fields");
    }
    MetiqPendingEditState state = METIQ_EDIT_DRAFT;
    if (!base) for (guint i = 0; i < G_N_ELEMENTS(states); i++) if (equal(states[i], row->state)) state = i;
    return transition(db, row, row->state, state, base ? NULL : row->failure_code, body, now, &state);
}

/* Reconnect can only read and bring the local state up to date. */
int metiq_pending_edit_review(MetiqDesktopStore *store, const MetiqCacheBinding *binding, gint64 now,
    MetiqPendingEditCall call, gpointer data, json_t **result)
{
    *result = NULL;
    g_autoptr(GPtrArray) rows = NULL;
    int rc = metiq_pending_edits_list(store, binding, &rows);
    if (rc) return rc;
    json_auto_t *projected = json_array();
    sqlite3 *db;
    rc = metiq_desktop_store_pending_db(store, binding, &db);
    if (rc) return rc;
    for (guint i = 0; i < rows->len; i++) {
        MetiqPendingEdit *row = rows->pdata[i];
        const char *id = row->task_id;
        json_auto_t *reply = NULL;
        json_t *base = NULL, *values = NULL;
        if (equal(row->state, "applied")) continue;
        g_autoptr(MetiqPendingEdit) updated = NULL;
        if (call) {
            if (!id && equal(row->state, "draft")) {
                json_auto_t *changes = metiq_pending_edit_assignments(row);
                json_auto_t *invalid = schema_check(call, data, changes);
                if (json_array_size(invalid)) {
                    MetiqPendingEditState state;
                    rc = schema_failed(db, row, invalid, now, &state);
                    if (!rc) rc = read_one(db, id, &updated);
                    if (rc) return rc;
                    row = updated;
                }
            }
            if (equal(row->state, "submitting")) {
                MetiqPendingEditState state;
                if (!metiq_pending_edit_reconcile(store, binding, id, now, call, data, &state)) {
                    if (state == METIQ_EDIT_APPLIED) continue;
                    g_free(row->state); row->state = g_strdup(states[state]);
                }
            }
            json_auto_t *params = id ? json_pack("{s:s}", "task_id", id) : json_object();
            reply = call(id ? "tasks.get" : "config.desktopGet", params, data);
            json_t *payload = json_object_get(reply, "payload");
            if (json_is_true(json_object_get(reply, "ok"))) {
                values = json_object_get(payload, id ? "task" : "values");
                if (!id || equal(id, string_at(values, "task_id")))
                    base = json_object_get(id ? values : payload, id ? "revision" : "baseHash");
            }
            if (base && equal(row->state, "draft") && !json_equal(base, json_object_get(row->body, base_key(id)))) {
                MetiqPendingEditState state;
                rc = transition(db, row, "draft", METIQ_EDIT_CONFLICT, NULL, NULL, now, &state);
                if (rc) return rc;
                g_free(row->state); row->state = g_strdup("conflict");
            }
        }
        json_auto_t *changes = metiq_pending_edit_assignments(row);
        json_auto_t *current = json_object();
        const char *key; json_t *value;
        json_object_foreach(changes, key, value) {
            json_t *v = json_object_get(values, key);
            if (v && safe_value(v)) json_object_set(current, key, v);
        }
        json_array_append_new(projected, json_pack("{s:s,s:s?,s:s,s:s?,s:O,s:O,s:O,s:O}",
            "id", row->id, "task_id", id, "state", row->state, "failure_code", row->failure_code,
            "body", row->body, "assignments", changes, "base", base ?: json_null(), "current", current));
    }
    *result = json_incref(projected);
    return SQLITE_OK;
}

static gboolean same_value(json_t *a, json_t *b)
{
    if (json_equal(a, b)) return TRUE;
    if (json_is_real(a) && json_is_integer(b)) { json_t *t = a; a = b; b = t; }
    if (!json_is_integer(a) || !json_is_real(b)) return FALSE;
    json_int_t i = json_integer_value(a);
    return i >= -9007199254740991LL && i <= 9007199254740991LL && (double)i == json_real_value(b);
}

int metiq_pending_edit_reconcile(MetiqDesktopStore *store, const MetiqCacheBinding *binding, const char *task_id,
    gint64 now, MetiqPendingEditCall call, gpointer data, MetiqPendingEditState *state)
{
    if (!call || !state || now < 0) return SQLITE_MISUSE;
    sqlite3 *db;
    int rc = metiq_desktop_store_pending_db(store, binding, &db);
    if (rc) return rc;
    g_autoptr(MetiqPendingEdit) row = NULL;
    rc = read_one(db, task_id, &row);
    if (rc || !row) return rc ? rc : SQLITE_NOTFOUND;
    if (!equal(row->state, "submitting")) {
        for (guint i = 0; i < G_N_ELEMENTS(states); i++) if (equal(states[i], row->state)) { *state = i; return SQLITE_OK; }
        return SQLITE_CORRUPT;
    }
    *state = METIQ_EDIT_SUBMITTING;
    json_auto_t *params = task_id ? json_pack("{s:s}", "task_id", task_id) : json_object();
    json_auto_t *reply = call(task_id ? "tasks.get" : "config.desktopGet", params, data);
    json_t *values = json_object_get(json_object_get(reply, "payload"), task_id ? "task" : "values");
    if (!json_is_true(json_object_get(reply, "ok")) || !json_is_object(values) ||
        (task_id && !equal(string_at(values, "task_id"), task_id))) return SQLITE_IOERR;
    json_auto_t *changes = metiq_pending_edit_assignments(row);
    const char *key;
    json_t *value;
    gboolean matches = TRUE;
    json_object_foreach(changes, key, value) {
        json_t *cur = json_object_get(values, key);
        if (!cur && task_id && equal(key, "dependencies") && json_is_array(value) && json_array_size(value) == 0) continue;
        if (!same_value(cur, value)) { matches = FALSE; break; }
    }
    return transition(db, row, "submitting", matches ? METIQ_EDIT_APPLIED : METIQ_EDIT_CONFLICT, NULL, NULL, now, state);
}
