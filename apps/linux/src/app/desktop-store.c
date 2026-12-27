#include "desktop-store-private.h"
#define SECRET_API_SUBJECT_TO_CHANGE
#include <libsecret/secret.h>
#include <sodium.h>
#include <glib/gstdio.h>
#include <errno.h>
#include <stdio.h>
#include <string.h>

struct MetiqDesktopStore {
    sqlite3 *db;
    char *directory, *path, *slot, *collection;
    guint64 retention_bytes;
};

static const SecretSchema key_schema = {
    .name = "org.metiq.Desktop.CacheKey",
    .attributes = {{"namespace", SECRET_SCHEMA_ATTRIBUTE_STRING}, {NULL, 0}},
};

static const char *const kinds[] = {"sessions", "history", "tasks", "config", "configSchema", "agents"};

static const char schema[] =
    "CREATE TABLE snapshot ( "
    "kind TEXT NOT NULL CHECK(kind IN ('sessions','history','tasks','config','configSchema','agents')), "
    "lookup TEXT NOT NULL, row_id TEXT NOT NULL PRIMARY KEY, body TEXT NOT NULL CHECK(json_valid(body)), "
    "fetched_ms INTEGER NOT NULL, last_read_ms INTEGER NOT NULL, UNIQUE(kind,lookup), "
    "CHECK(COALESCE(json_type(body,'$.source') IS NOT NULL AND json_type(body,'$.projection') IS NOT NULL "
    "AND CASE kind "
    "WHEN 'history' THEN json_type(body,'$.projection')='array' AND json_array_length(body,'$.projection')<=500 "
    "WHEN 'sessions' THEN json_type(body,'$.projection')='array' AND json_array_length(body,'$.projection')<=100 "
    "WHEN 'tasks' THEN json_type(body,'$.projection')='array' AND json_array_length(body,'$.projection')<=500 "
    "ELSE 1 END,0))); "
    "CREATE TABLE outbox ( "
    "ordinal INTEGER PRIMARY KEY AUTOINCREMENT, message_id TEXT NOT NULL UNIQUE, session_lookup TEXT NOT NULL, "
    "body TEXT CHECK(body IS NULL OR json_valid(body)), "
    "state TEXT NOT NULL DEFAULT 'queued' CHECK(state IN ('queued','sending','acknowledged','failed','ambiguous')), "
    "created_ms INTEGER NOT NULL, updated_ms INTEGER NOT NULL, receipt TEXT, failure_code TEXT, "
    "CHECK(body IS NULL AND state='acknowledged' OR COALESCE( "
    "json_type(body,'$.text')='text' AND length(CAST(json_extract(body,'$.text') AS BLOB)) "
    "BETWEEN 1 AND 16384,0))); "
    "CREATE TRIGGER unresolved_outbox_limit BEFORE INSERT ON outbox "
    "WHEN NEW.state!='acknowledged' AND (SELECT count(*) FROM outbox WHERE state!='acknowledged')>=100 "
    "BEGIN SELECT raise(ABORT, 'outbox capacity reached'); END; "
    "CREATE TABLE pending_edit ( "
    "row_id TEXT NOT NULL PRIMARY KEY, kind TEXT NOT NULL CHECK(kind IN ('config','task')), "
    "target_lookup TEXT NOT NULL, body TEXT NOT NULL CHECK(json_valid(body)), "
    "state TEXT NOT NULL DEFAULT 'draft' CHECK(state IN ('draft','submitting','applied','conflict','failed')), "
    "created_ms INTEGER NOT NULL, updated_ms INTEGER NOT NULL, failure_code TEXT, UNIQUE(kind,target_lookup)); "
    "CREATE TABLE local_pref (key TEXT NOT NULL PRIMARY KEY, value TEXT NOT NULL); "
    "PRAGMA user_version=1; ";

static char *slot_for(const MetiqCacheBinding *b)
{
    if (!b || !b->profile || !b->credential || !b->device || !*b->device ||
        !g_uuid_string_is_valid(b->profile) || !g_uuid_string_is_valid(b->credential) ||
        (g_strcmp0(b->role, "operator") && g_strcmp0(b->role, "node")))
        return NULL;
    g_autofree char *profile = g_ascii_strdown(b->profile, -1);
    g_autofree char *credential = g_ascii_strdown(b->credential, -1);
    g_autofree char *tuple = g_strdup_printf("36:%s36:%s%" G_GSIZE_FORMAT ":%s%" G_GSIZE_FORMAT ":%s",
        profile, credential, strlen(b->device), b->device, strlen(b->role), b->role);
    return g_compute_checksum_for_string(G_CHECKSUM_SHA256, tuple, -1);
}

static int scalar(sqlite3 *db, const char *sql, char **result)
{
    sqlite3_stmt *stmt = NULL;
    int rc = sqlite3_prepare_v2(db, sql, -1, &stmt, NULL);
    if (rc == SQLITE_OK) {
        rc = sqlite3_step(stmt);
        if (rc == SQLITE_ROW) {
            *result = g_strdup((const char *)sqlite3_column_text(stmt, 0));
            rc = SQLITE_OK;
        } else if (rc == SQLITE_DONE) rc = SQLITE_OK;
    }
    sqlite3_finalize(stmt);
    return rc;
}

static gboolean version_at_least(const char *value, int x, int y, int z)
{
    int major, minor, patch;
    return value && sscanf(value, "%d.%d.%d", &major, &minor, &patch) == 3 &&
        (major > x || (major == x && (minor > y || (minor == y && patch >= z))));
}

static int check_cipher(sqlite3 *db)
{
    g_autofree char *cipher = NULL, *sqlite = NULL;
    if (scalar(db, "PRAGMA cipher_version", &cipher) ||
        scalar(db, "SELECT sqlite_version()", &sqlite) ||
        !version_at_least(cipher, 4, 14, 0) || !version_at_least(sqlite, 3, 51, 3))
        return SQLITE_AUTH;
    return SQLITE_OK;
}

static SecretItem *find_key(const char *collection, const char *slot, GError **error)
{
    g_autoptr(SecretService) service = secret_service_get_sync(SECRET_SERVICE_OPEN_SESSION, NULL, error);
    if (!service) return NULL;
    g_autoptr(SecretCollection) col = collection ?
        secret_collection_new_for_dbus_path_sync(service, collection, 0, NULL, error) :
        secret_collection_for_alias_sync(service, SECRET_COLLECTION_DEFAULT, 0, NULL, error);
    if (!col || secret_collection_get_locked(col)) {
        if (!*error) g_set_error_literal(error, G_IO_ERROR, G_IO_ERROR_PERMISSION_DENIED, "Cache vault locked");
        return NULL;
    }
    g_autoptr(GHashTable) attrs = secret_attributes_build(&key_schema, "namespace", slot, NULL);
    GList *items = secret_collection_search_sync(col, &key_schema, attrs, SECRET_SEARCH_ALL, NULL, error);
    SecretItem *item = NULL;
    if (items) {
        if (items->next || secret_item_get_locked(items->data))
            g_set_error_literal(error, G_IO_ERROR, G_IO_ERROR_PERMISSION_DENIED, "Cache key locked or ambiguous");
        else item = g_object_ref(items->data);
        g_list_free_full(items, g_object_unref);
    }
    return item;
}

int metiq_desktop_store_open(MetiqDesktopStore **out, const char *root,
    const MetiqCacheBinding *binding, const MetiqCacheBinding *authenticated,
    gboolean enabled, const char *collection)
{
    *out = NULL;
    g_autofree char *slot = slot_for(binding), *auth = slot_for(authenticated);
    if (!enabled || !slot || (authenticated && g_strcmp0(slot, auth))) return SQLITE_AUTH;
    if (sodium_init() < 0) return SQLITE_AUTH;

    sqlite3 *probe = NULL;
    int rc = sqlite3_open(":memory:", &probe);
    if (!rc) rc = check_cipher(probe);
    sqlite3_close(probe);
    if (rc) return rc;

    MetiqDesktopStore *s = g_new0(MetiqDesktopStore, 1);
    s->slot = g_steal_pointer(&slot);
    s->collection = g_strdup(collection);
    s->directory = g_build_filename(root, s->slot, NULL);
    s->path = g_build_filename(s->directory, "cache.db", NULL);
    if (g_file_test(s->directory, G_FILE_TEST_IS_SYMLINK) ||
        g_file_test(s->path, G_FILE_TEST_IS_SYMLINK)) {
        metiq_desktop_store_close(&s);
        return SQLITE_AUTH;
    }
    gboolean exists = g_file_test(s->path, G_FILE_TEST_EXISTS);
    g_autoptr(GError) error = NULL;
    g_autoptr(SecretItem) item = find_key(collection, s->slot, &error);
    g_autoptr(SecretValue) secret = NULL;
    g_autofree char *wal = NULL, *version = NULL;
    unsigned char key[32];
    char hex[65], pragma[86];
    rc = SQLITE_AUTH;
    if (error || exists != (item != NULL) || (!exists && !auth)) goto done;
    if (item) {
        if (!secret_item_load_secret_sync(item, NULL, &error)) goto done;
        secret = secret_item_get_secret(item);
        gsize length = 0;
        const char *bytes = secret ? secret_value_get(secret, &length) : NULL;
        if (!bytes || length != sizeof key) goto done;
        memcpy(key, bytes, sizeof key);
    } else {
        rc = SQLITE_CANTOPEN;
        if (g_mkdir_with_parents(root, 0700) || g_mkdir(s->directory, 0700)) goto done;
        randombytes_buf(key, sizeof key);
        secret = secret_value_new((const char *)key, sizeof key, "application/octet-stream");
        rc = SQLITE_AUTH;
        if (!secret_password_store_binary_sync(&key_schema,
            collection ? collection : SECRET_COLLECTION_DEFAULT, "Metiq encrypted desktop cache",
            secret, NULL, &error, "namespace", s->slot, NULL)) goto done;
    }
    rc = sqlite3_open_v2(s->path, &s->db, SQLITE_OPEN_READWRITE |
        (exists ? 0 : SQLITE_OPEN_CREATE) | SQLITE_OPEN_NOFOLLOW, NULL);
    if (rc) goto done;
    sodium_bin2hex(hex, sizeof hex, key, sizeof key);
    g_snprintf(pragma, sizeof pragma, "PRAGMA key=\"x'%s'\"", hex);
    if ((rc = sqlite3_exec(s->db, pragma, NULL, NULL, NULL)) ||
        (rc = sqlite3_exec(s->db, "SELECT count(*) FROM sqlite_master;"
            "PRAGMA temp_store=MEMORY; PRAGMA foreign_keys=ON; PRAGMA synchronous=FULL;", NULL, NULL, NULL)) ||
        (rc = scalar(s->db, "PRAGMA journal_mode=WAL", &wal)) ||
        (rc = scalar(s->db, "PRAGMA user_version", &version))) goto done;
    if (g_strcmp0(wal, "wal")) rc = SQLITE_CANTOPEN;
    else if (!exists && !g_strcmp0(version, "0"))
        rc = sqlite3_exec(s->db, "BEGIN;" , NULL, NULL, NULL) ? SQLITE_ERROR :
            sqlite3_exec(s->db, schema, NULL, NULL, NULL);
    else if (g_strcmp0(version, "1")) rc = SQLITE_SCHEMA;
    if (!rc && !exists) rc = sqlite3_exec(s->db, "COMMIT", NULL, NULL, NULL);
done:
    sodium_memzero(key, sizeof key);
    sodium_memzero(hex, sizeof hex);
    sodium_memzero(pragma, sizeof pragma);
    if (rc) metiq_desktop_store_close(&s);
    *out = s;
    return rc;
}

void metiq_desktop_store_close(MetiqDesktopStore **store)
{
    MetiqDesktopStore *s = g_steal_pointer(store);
    if (!s) return;
    sqlite3_close(s->db);
    g_free(s->directory);
    g_free(s->path);
    g_free(s->slot);
    g_free(s->collection);
    g_free(s);
}

int metiq_desktop_store_purge(MetiqDesktopStore **store)
{
    MetiqDesktopStore *s = *store;
    if (!s) return SQLITE_OK;
    sqlite3_close(s->db);
    s->db = NULL;
    if (g_file_test(s->directory, G_FILE_TEST_IS_SYMLINK)) return SQLITE_AUTH;
    const char *suffixes[] = {"", "-wal", "-shm", "-journal"};
    for (guint i = 0; i < G_N_ELEMENTS(suffixes); i++) {
        g_autofree char *file = g_strconcat(s->path, suffixes[i], NULL);
        if (g_unlink(file) && errno != ENOENT) return SQLITE_IOERR_DELETE;
    }
    if (g_rmdir(s->directory) && errno != ENOENT) return SQLITE_IOERR_DELETE;
    g_autoptr(GError) error = NULL;
    g_autoptr(SecretItem) item = find_key(s->collection, s->slot, &error);
    if (error || (item && !secret_item_delete_sync(item, NULL, &error))) return SQLITE_AUTH;
    metiq_desktop_store_close(store);
    return SQLITE_OK;
}

int metiq_desktop_store_purge_binding(const char *root, const MetiqCacheBinding *binding,
    const char *collection)
{
    g_autofree char *slot = slot_for(binding);
    if (!slot) return SQLITE_AUTH;
    MetiqDesktopStore *s = g_new0(MetiqDesktopStore, 1);
    s->slot = g_steal_pointer(&slot);
    s->collection = g_strdup(collection);
    s->directory = g_build_filename(root, s->slot, NULL);
    s->path = g_build_filename(s->directory, "cache.db", NULL);
    int rc = metiq_desktop_store_purge(&s);
    metiq_desktop_store_close(&s);
    return rc;
}

void metiq_desktop_store_set_retention_bytes(MetiqDesktopStore *s, guint64 bytes)
{
    s->retention_bytes = bytes;
}

static int over_budget(MetiqDesktopStore *s, gboolean *over)
{
    guint64 total = 0;
    const char *suffixes[] = {"", "-wal", "-shm"};
    for (guint i = 0; i < G_N_ELEMENTS(suffixes); i++) {
        g_autofree char *path = g_strconcat(s->path, suffixes[i], NULL);
        GStatBuf st;
        if (!g_stat(path, &st)) total += st.st_size;
        else if (i == 0 || errno != ENOENT) return SQLITE_IOERR_FSTAT;
    }
    *over = total > (s->retention_bytes ? s->retention_bytes : 100u * 1024 * 1024);
    return SQLITE_OK;
}

/* Only run outside the snapshot transaction, on the serial store owner. */
static int prune_disk(MetiqDesktopStore *s)
{
    gboolean over;
    int rc = over_budget(s, &over);
    if (rc || !over) return rc;
    rc = sqlite3_wal_checkpoint_v2(s->db, "main", SQLITE_CHECKPOINT_TRUNCATE, NULL, NULL);
    if (rc || (rc = over_budget(s, &over)) || !over) return rc;
    do {
        /* Reclaim free pages, including old v1 databases without auto_vacuum. */
        rc = sqlite3_exec(s->db, "VACUUM", NULL, NULL, NULL);
        if (!rc) rc = sqlite3_wal_checkpoint_v2(s->db, "main", SQLITE_CHECKPOINT_TRUNCATE, NULL, NULL);
        if (rc || (rc = over_budget(s, &over)) || !over) return rc;
        rc = sqlite3_exec(s->db, "DELETE FROM snapshot WHERE row_id=(SELECT row_id FROM snapshot "
            "ORDER BY last_read_ms, row_id LIMIT 1)", NULL, NULL, NULL);
        if (rc || !sqlite3_changes(s->db)) return rc;
    } while (TRUE);
}

static int prune(sqlite3 *db, gint64 now)
{
    char *sql = sqlite3_mprintf(
        "DELETE FROM snapshot WHERE last_read_ms <= %lld;"
        "DELETE FROM outbox WHERE state='acknowledged' AND body IS NULL AND updated_ms <= %lld;",
        (long long)(now - 2592000000LL), (long long)(now - 604800000LL));
    if (!sql) return SQLITE_NOMEM;
    int rc = sqlite3_exec(db, sql, NULL, NULL, NULL);
    sqlite3_free(sql);
    return rc;
}

int metiq_desktop_store_remove_history(MetiqDesktopStore *s, const MetiqCacheBinding *binding, const char *session)
{
    g_autofree char *slot = slot_for(binding);
    if (!s || !s->db || g_strcmp0(slot, s->slot) || !session || !*session) return SQLITE_AUTH;
    sqlite3_stmt *stmt = NULL;
    int rc = sqlite3_prepare_v2(s->db, "DELETE FROM snapshot WHERE kind='history' AND lookup=?1", -1, &stmt, NULL);
    if (!rc) rc = sqlite3_bind_text(stmt, 1, session, -1, SQLITE_STATIC);
    if (!rc) rc = sqlite3_step(stmt);
    sqlite3_finalize(stmt);
    return rc == SQLITE_DONE ? SQLITE_OK : rc;
}

int metiq_desktop_store_snapshot(MetiqDesktopStore *s, const MetiqCacheBinding *binding,
    MetiqSnapshotKind kind, const char *lookup, gboolean incognito, gboolean allowed,
    gint64 now, const char *display_json, char **result)
{
    if (result) *result = NULL;
    g_autofree char *slot = slot_for(binding);
    if (!s || !s->db || g_strcmp0(slot, s->slot) || (guint)kind >= G_N_ELEMENTS(kinds) ||
        incognito || (kind == METIQ_CACHE_HISTORY && (!allowed || !lookup || !*lookup)) ||
        (!display_json && !result) || now < 0) return SQLITE_AUTH;
    int rc = sqlite3_exec(s->db, "BEGIN IMMEDIATE", NULL, NULL, NULL);
    if (rc) return rc;
    if (!display_json) rc = prune(s->db, now);
    sqlite3_stmt *stmt = NULL;
    const char *sql = display_json ?
        "INSERT INTO snapshot VALUES (?1,?2,?4,?5,?3,?3) ON CONFLICT(kind,lookup) DO UPDATE SET "
        "body=excluded.body,fetched_ms=excluded.fetched_ms,last_read_ms=excluded.last_read_ms" :
        "UPDATE snapshot SET last_read_ms=?3 WHERE kind=?1 AND lookup=?2";
    if (!rc) rc = sqlite3_prepare_v2(s->db, sql, -1, &stmt, NULL);
    if (!rc) rc = sqlite3_bind_text(stmt, 1, kinds[kind], -1, SQLITE_STATIC);
    if (!rc) rc = sqlite3_bind_text(stmt, 2, kind == METIQ_CACHE_HISTORY ? lookup : "", -1, SQLITE_STATIC);
    if (!rc) rc = sqlite3_bind_int64(stmt, 3, now);
    g_autofree char *id = display_json ? g_uuid_string_random() : NULL;
    if (!rc && display_json) rc = sqlite3_bind_text(stmt, 4, id, -1, SQLITE_STATIC);
    if (!rc && display_json) rc = sqlite3_bind_text(stmt, 5, display_json, -1, SQLITE_STATIC);
    if (!rc) {
        rc = sqlite3_step(stmt);
        if (rc == SQLITE_DONE) rc = SQLITE_OK;
    }
    sqlite3_finalize(stmt);
    if (!rc && display_json) rc = prune(s->db, now);
    if (!rc) rc = sqlite3_exec(s->db, "COMMIT", NULL, NULL, NULL);
    if (rc) sqlite3_exec(s->db, "ROLLBACK", NULL, NULL, NULL);
    else rc = prune_disk(s);
    if (rc || display_json) return rc;
    stmt = NULL;
    rc = sqlite3_prepare_v2(s->db, "SELECT body FROM snapshot WHERE kind=?1 AND lookup=?2", -1, &stmt, NULL);
    if (!rc) rc = sqlite3_bind_text(stmt, 1, kinds[kind], -1, SQLITE_STATIC);
    if (!rc) rc = sqlite3_bind_text(stmt, 2, kind == METIQ_CACHE_HISTORY ? lookup : "", -1, SQLITE_STATIC);
    if (!rc) rc = sqlite3_step(stmt);
    if (rc == SQLITE_ROW) *result = g_strdup((const char *)sqlite3_column_text(stmt, 0));
    sqlite3_finalize(stmt);
    return rc == SQLITE_DONE || rc == SQLITE_ROW ? SQLITE_OK : rc;
}


int metiq_desktop_store_edit_snapshot(MetiqDesktopStore *s, const MetiqCacheBinding *binding,
    MetiqSnapshotKind kind, gint64 now, const json_t *projection, json_t **result)
{
    if (result) *result = NULL;
    if (kind < METIQ_CACHE_TASKS || kind > METIQ_CACHE_AGENTS || (!projection && !result))
        return SQLITE_MISMATCH;
    const char *source = "desktop-edit";
    if (projection) {
        json_t *value = kind == METIQ_CACHE_TASKS ? json_object_get(projection, "tasks") : (json_t *)projection;
        if (kind == METIQ_CACHE_TASKS ? json_object_size(projection) != 1 || !json_is_array(value) : !json_is_object(value))
            return SQLITE_MISMATCH;
        json_auto_t *record = json_pack("{s:s,s:O}", "source", source, "projection", value);
        g_autofree char *wire = record ? json_dumps(record, JSON_COMPACT) : NULL;
        return wire ? metiq_desktop_store_snapshot(s, binding, kind, "", FALSE, TRUE, now, wire, NULL) : SQLITE_NOMEM;
    }
    g_autofree char *wire = NULL;
    int rc = metiq_desktop_store_snapshot(s, binding, kind, "", FALSE, TRUE, now, NULL, &wire);
    if (rc || !wire) return rc;
    json_auto_t *record = json_loads(wire, JSON_REJECT_DUPLICATES, NULL);
    json_t *value = json_object_get(record, "projection");
    if (g_strcmp0(json_string_value(json_object_get(record, "source")), source) ||
        (kind == METIQ_CACHE_TASKS ? !json_is_array(value) : !json_is_object(value))) return SQLITE_MISMATCH;
    *result = kind == METIQ_CACHE_TASKS ? json_pack("{s:O}", "tasks", value) : json_incref(value);
    return *result ? SQLITE_OK : SQLITE_NOMEM;
}

int metiq_desktop_store_pending_db(MetiqDesktopStore *s, const MetiqCacheBinding *binding, sqlite3 **db)
{
    *db = NULL;
    g_autofree char *slot = slot_for(binding);
    if (!s || !s->db || g_strcmp0(slot, s->slot)) return SQLITE_AUTH;
    g_autoptr(GError) error = NULL;
    g_autoptr(SecretItem) key = find_key(s->collection, s->slot, &error);
    if (!key || !secret_item_load_secret_sync(key, NULL, &error)) return SQLITE_AUTH;
    g_autoptr(SecretValue) value = secret_item_get_secret(key);
    gsize length = 0;
    if (!value || !secret_value_get(value, &length) || length != 32) return SQLITE_AUTH;
    *db = s->db;
    return SQLITE_OK;
}

int metiq_desktop_store_enqueue_text(MetiqDesktopStore *s, const MetiqCacheBinding *binding,
    const char *lookup, gboolean incognito, gboolean allowed, gint64 now,
    const char *body_json, char **message_id)
{
    *message_id = NULL;
    g_autofree char *slot = slot_for(binding);
    if (!s || !s->db || g_strcmp0(slot, s->slot) || !lookup || !*lookup ||
        incognito || !allowed || !body_json || now < 0) return SQLITE_AUTH;
    g_autoptr(GError) error = NULL;
    g_autoptr(SecretItem) key = find_key(s->collection, s->slot, &error);
    if (!key || !secret_item_load_secret_sync(key, NULL, &error)) return SQLITE_AUTH;
    g_autoptr(SecretValue) value = secret_item_get_secret(key);
    gsize length = 0;
    if (!value || !secret_value_get(value, &length) || length != 32) return SQLITE_AUTH;

    g_autofree char *id = g_uuid_string_random();
    sqlite3_stmt *stmt = NULL;
    int rc = sqlite3_prepare_v2(s->db,
        "INSERT INTO outbox(message_id,session_lookup,body,created_ms,updated_ms) VALUES (?1,?2,?3,?4,?4)",
        -1, &stmt, NULL);
    if (!rc) rc = sqlite3_bind_text(stmt, 1, id, -1, SQLITE_STATIC);
    if (!rc) rc = sqlite3_bind_text(stmt, 2, lookup, -1, SQLITE_STATIC);
    if (!rc) rc = sqlite3_bind_text(stmt, 3, body_json, -1, SQLITE_STATIC);
    if (!rc) rc = sqlite3_bind_int64(stmt, 4, now);
    if (!rc) {
        rc = sqlite3_step(stmt);
        if (rc == SQLITE_DONE) rc = SQLITE_OK;
    }
    sqlite3_finalize(stmt);
    if (!rc) *message_id = g_steal_pointer(&id);
    return rc;
}

static void outbox_row_free(gpointer data)
{
    MetiqOutboxRow *row = data;
    g_free(row->id);
    g_free(row->session);
    g_free(row->body);
    g_free(row->state);
    g_free(row);
}

int metiq_desktop_store_outbox_rows(MetiqDesktopStore *s, const MetiqCacheBinding *binding,
    GPtrArray **rows)
{
    *rows = NULL;
    g_autofree char *slot = slot_for(binding);
    if (!s || !s->db || g_strcmp0(slot, s->slot)) return SQLITE_AUTH;
    g_autoptr(GPtrArray) result = g_ptr_array_new_with_free_func(outbox_row_free);
    sqlite3_stmt *stmt = NULL;
    int rc = sqlite3_prepare_v2(s->db,
        "SELECT message_id,session_lookup,body,state FROM outbox WHERE state!='acknowledged' ORDER BY ordinal",
        -1, &stmt, NULL);
    if (!rc) {
        while ((rc = sqlite3_step(stmt)) == SQLITE_ROW) {
            MetiqOutboxRow *row = g_new0(MetiqOutboxRow, 1);
            row->id = g_strdup((const char *)sqlite3_column_text(stmt, 0));
            row->session = g_strdup((const char *)sqlite3_column_text(stmt, 1));
            row->body = g_strdup((const char *)sqlite3_column_text(stmt, 2));
            row->state = g_strdup((const char *)sqlite3_column_text(stmt, 3));
            g_ptr_array_add(result, row);
        }
    }
    sqlite3_finalize(stmt);
    if (rc != SQLITE_DONE) return rc;
    *rows = g_steal_pointer(&result);
    return SQLITE_OK;
}

int metiq_desktop_store_outbox_update(MetiqDesktopStore *s, const MetiqCacheBinding *binding,
    const MetiqOutboxRow *row, const char *next, const char *receipt, const char *failure,
    gint64 now, gboolean *changed)
{
    *changed = FALSE;
    g_autofree char *slot = slot_for(binding);
    if (!s || !s->db || g_strcmp0(slot, s->slot)) return SQLITE_AUTH;
    sqlite3_stmt *stmt = NULL;
    int rc = sqlite3_prepare_v2(s->db,
        "UPDATE outbox SET state=?1,receipt=?2,failure_code=?3,updated_ms=?4 "
        "WHERE message_id=?5 AND state=?6 AND body=?7", -1, &stmt, NULL);
    if (!rc) rc = sqlite3_bind_text(stmt, 1, next, -1, SQLITE_STATIC);
    if (!rc) rc = sqlite3_bind_text(stmt, 2, receipt, -1, SQLITE_STATIC);
    if (!rc) rc = sqlite3_bind_text(stmt, 3, failure, -1, SQLITE_STATIC);
    if (!rc) rc = sqlite3_bind_int64(stmt, 4, now);
    if (!rc) rc = sqlite3_bind_text(stmt, 5, row->id, -1, SQLITE_STATIC);
    if (!rc) rc = sqlite3_bind_text(stmt, 6, row->state, -1, SQLITE_STATIC);
    if (!rc) rc = sqlite3_bind_text(stmt, 7, row->body, -1, SQLITE_STATIC);
    if (!rc) rc = sqlite3_step(stmt);
    sqlite3_finalize(stmt);
    if (rc != SQLITE_DONE) return rc;
    *changed = sqlite3_changes(s->db) == 1;
    return SQLITE_OK;
}


int metiq_desktop_store_outbox_sessions(MetiqDesktopStore *s, const MetiqCacheBinding *binding,
    GPtrArray **sessions)
{
    *sessions = NULL;
    g_autofree char *slot = slot_for(binding);
    if (!s || !s->db || g_strcmp0(slot, s->slot)) return SQLITE_AUTH;
    g_autoptr(GPtrArray) result = g_ptr_array_new_with_free_func(g_free);
    sqlite3_stmt *stmt = NULL;
    int rc = sqlite3_prepare_v2(s->db,
        "SELECT DISTINCT session_lookup FROM outbox WHERE body IS NOT NULL AND state!='failed' ORDER BY session_lookup",
        -1, &stmt, NULL);
    if (!rc) while ((rc = sqlite3_step(stmt)) == SQLITE_ROW)
        g_ptr_array_add(result, g_strdup((const char *)sqlite3_column_text(stmt, 0)));
    sqlite3_finalize(stmt);
    if (rc != SQLITE_DONE) return rc;
    *sessions = g_steal_pointer(&result);
    return SQLITE_OK;
}

int metiq_desktop_store_outbox_transcript(MetiqDesktopStore *s, const MetiqCacheBinding *binding,
    const char *session, const char *id, gint64 now)
{
    g_autofree char *slot = slot_for(binding);
    if (!s || !s->db || g_strcmp0(slot, s->slot)) return SQLITE_AUTH;
    sqlite3_stmt *stmt = NULL;
    int rc = sqlite3_prepare_v2(s->db,
        "UPDATE outbox SET state='acknowledged',body=NULL,updated_ms=?1 "
        "WHERE session_lookup=?2 AND message_id=?3 AND body IS NOT NULL "
        "AND state IN ('sending','ambiguous','acknowledged')", -1, &stmt, NULL);
    if (!rc) rc = sqlite3_bind_int64(stmt, 1, now);
    if (!rc) rc = sqlite3_bind_text(stmt, 2, session, -1, SQLITE_STATIC);
    if (!rc) rc = sqlite3_bind_text(stmt, 3, id, -1, SQLITE_STATIC);
    if (!rc) rc = sqlite3_step(stmt);
    sqlite3_finalize(stmt);
    return rc == SQLITE_DONE ? prune(s->db, now) : rc;
}

int metiq_desktop_store_outbox_action(MetiqDesktopStore *s, const MetiqCacheBinding *binding,
    const char *session, const char *id, MetiqOutboxAction action, const char *text,
    gint64 now, gboolean *applied, char **draft)
{
    *applied = FALSE;
    *draft = NULL;
    g_autofree char *slot = slot_for(binding);
    if (!s || !s->db || g_strcmp0(slot, s->slot)) return SQLITE_AUTH;
    g_autofree char *trimmed = text ? g_strdup(text) : NULL;
    const char *sql;
    switch (action) {
    case METIQ_OUTBOX_EDIT:
        if (!trimmed || !*g_strstrip(trimmed) || strlen(trimmed) > 16384 ||
            !g_utf8_validate(trimmed, -1, NULL)) return SQLITE_CONSTRAINT;
        sql = "UPDATE outbox SET body=json_set(body,'$.text',?3),updated_ms=?4 "
              "WHERE session_lookup=?1 AND message_id=?2 AND state='queued'";
        break;
    case METIQ_OUTBOX_DISMISS:
        sql = "DELETE FROM outbox WHERE session_lookup=?1 AND message_id=?2 "
              "AND state IN ('queued','ambiguous','failed')";
        break;
    case METIQ_OUTBOX_COPY:
        sql = "SELECT json_extract(body,'$.text') FROM outbox WHERE session_lookup=?1 "
              "AND message_id=?2 AND state IN ('ambiguous','failed')";
        break;
    default: return SQLITE_MISUSE;
    }
    sqlite3_stmt *stmt = NULL;
    int rc = sqlite3_prepare_v2(s->db, sql, -1, &stmt, NULL);
    if (!rc) rc = sqlite3_bind_text(stmt, 1, session, -1, SQLITE_STATIC);
    if (!rc) rc = sqlite3_bind_text(stmt, 2, id, -1, SQLITE_STATIC);
    if (!rc && action == METIQ_OUTBOX_EDIT) rc = sqlite3_bind_text(stmt, 3, trimmed, -1, SQLITE_STATIC);
    if (!rc && action == METIQ_OUTBOX_EDIT) rc = sqlite3_bind_int64(stmt, 4, now);
    if (!rc) rc = sqlite3_step(stmt);
    if (action == METIQ_OUTBOX_COPY && rc == SQLITE_ROW) {
        *draft = g_strdup((const char *)sqlite3_column_text(stmt, 0));
        *applied = *draft != NULL;
        rc = SQLITE_DONE;
    } else if (action != METIQ_OUTBOX_COPY && rc == SQLITE_DONE) {
        *applied = sqlite3_changes(s->db) == 1;
    }
    sqlite3_finalize(stmt);
    return rc == SQLITE_DONE ? SQLITE_OK : rc;
}
