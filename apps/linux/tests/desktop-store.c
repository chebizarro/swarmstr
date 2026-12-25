#include "../src/app/desktop-store.c"
#include "../src/app/desktop-pending-edits.h"
#include "../src/app/desktop-outbox.h"
#include "../src/app/desktop-storage-lifecycle.h"

static const MetiqCacheBinding binding = {
    "00000000-0000-4000-8000-000000000001", "00000000-0000-4000-8000-000000000002",
    "authenticated-device", "operator"
};
static const char collection[] = "/org/freedesktop/secrets/collection/session";

static char *root_new(void)
{
    g_assert_cmpstr(g_getenv("METIQ_PRIVATE_SIGNER_TEST"), ==, "1");
    g_autoptr(GError) error = NULL;
    char *root = g_dir_make_tmp("metiq-cache-test-XXXXXX", &error);
    g_assert_no_error(error);
    return root;
}

static void CacheLockedAndDiskFullPreserveDraft(void)
{
    g_autofree char *root = root_new();
    g_autofree char *text = g_strnfill(16384, 'd');
    g_autofree char *draft = g_strdup_printf("{\"sessionKey\":\"s\",\"text\":\"%s\"}", text);
    MetiqDesktopStore *s = NULL;
    g_assert_cmpint(metiq_desktop_store_open(&s, root, &binding, &binding, TRUE, collection), ==, SQLITE_OK);
    g_assert_cmpint(sqlite3_exec(s->db, "PRAGMA max_page_count=1", NULL, NULL, NULL), ==, SQLITE_OK);
    g_autofree char *id = NULL;
    g_assert_cmpint(metiq_desktop_store_enqueue_text(s, &binding, "s", FALSE, TRUE, 1, draft, &id), ==, SQLITE_FULL);
    g_assert_null(id);
    g_autofree char *saved = NULL;
    g_assert_cmpint(metiq_desktop_store_snapshot(s, &binding, METIQ_CACHE_HISTORY, "s",
        FALSE, TRUE, 2, NULL, &saved), ==, SQLITE_OK);
    g_assert_null(saved);
    metiq_desktop_store_close(&s);
    g_assert_cmpint(metiq_desktop_store_open(&s, root, &binding, NULL, TRUE,
        "/org/freedesktop/secrets/collection/unavailable"), ==, SQLITE_AUTH);
    g_assert_null(s);
    g_assert_nonnull(strstr(draft, text));
    g_assert_cmpint(metiq_desktop_store_open(&s, root, &binding, NULL, TRUE, collection), ==, SQLITE_OK);
    g_assert_cmpint(metiq_desktop_store_purge(&s), ==, SQLITE_OK);
    g_assert_cmpint(g_rmdir(root), ==, 0);
}

static void CacheRejectsIncognitoAndOtherPrincipal(void)
{
    g_autofree char *root = root_new();
    MetiqDesktopStore *s = NULL;
    MetiqCacheBinding other = binding;
    other.device = "other-device";
    g_assert_cmpint(metiq_desktop_store_open(&s, root, &binding, &other, TRUE, collection), ==, SQLITE_AUTH);
    g_assert_cmpint(metiq_desktop_store_open(&s, root, &binding, &binding, TRUE, collection), ==, SQLITE_OK);
    g_assert_cmpint(metiq_desktop_store_snapshot(s, &other, METIQ_CACHE_HISTORY, "s",
        FALSE, TRUE, 1, "[]", NULL), ==, SQLITE_AUTH);
    g_assert_cmpint(metiq_desktop_store_snapshot(s, &binding, METIQ_CACHE_HISTORY, "s",
        TRUE, TRUE, 1, "[]", NULL), ==, SQLITE_AUTH);
    g_assert_cmpint(metiq_desktop_store_snapshot(s, &binding, METIQ_CACHE_HISTORY, "s",
        FALSE, FALSE, 1, "[]", NULL), ==, SQLITE_AUTH);
    g_autofree char *read = NULL;
    g_assert_cmpint(metiq_desktop_store_snapshot(s, &other, METIQ_CACHE_HISTORY, "s",
        FALSE, TRUE, 1, NULL, &read), ==, SQLITE_AUTH);
    g_assert_cmpint(metiq_desktop_store_snapshot(s, &binding, METIQ_CACHE_HISTORY, "s",
        TRUE, TRUE, 1, NULL, &read), ==, SQLITE_AUTH);
    g_assert_null(read);
    g_assert_cmpint(metiq_desktop_store_purge(&s), ==, SQLITE_OK);
    g_assert_cmpint(metiq_desktop_store_open(&s, root, &binding, NULL, TRUE, collection), ==, SQLITE_AUTH);
    g_assert_cmpint(g_rmdir(root), ==, 0);
}

static void CacheDatabaseAndWALCanaries(void)
{
    const char *first = "{\"source\":\"a\",\"projection\":[\"METIQ_PLAINTEXT_DATABASE_CANARY_1\"]}";
    const char *second = "{\"source\":\"b\",\"projection\":[\"METIQ_PLAINTEXT_WAL_CANARY_2\"]}";
    g_autofree char *root = root_new();
    MetiqDesktopStore *s = NULL;
    g_assert_cmpint(metiq_desktop_store_open(&s, root, &binding, &binding, TRUE, collection), ==, SQLITE_OK);
    g_assert_cmpint(metiq_desktop_store_snapshot(s, &binding, METIQ_CACHE_HISTORY, "a",
        FALSE, TRUE, 1, first, NULL), ==, SQLITE_OK);
    metiq_desktop_store_close(&s);
    g_assert_cmpint(metiq_desktop_store_open(&s, root, &binding, NULL, TRUE, collection), ==, SQLITE_OK);
    g_autofree char *saved = NULL;
    g_assert_cmpint(metiq_desktop_store_snapshot(s, &binding, METIQ_CACHE_HISTORY, "a",
        FALSE, TRUE, 2, NULL, &saved), ==, SQLITE_OK);
    g_assert_cmpstr(saved, ==, first);
    g_assert_cmpint(metiq_desktop_store_snapshot(s, &binding, METIQ_CACHE_HISTORY, "b",
        FALSE, TRUE, 3, second, NULL), ==, SQLITE_OK);
    g_autofree char *wal = g_strconcat(s->path, "-wal", NULL);
    const char *paths[] = {s->path, wal};
    const char *canaries[] = {"METIQ_PLAINTEXT_DATABASE_CANARY_1", "METIQ_PLAINTEXT_WAL_CANARY_2", "SQLite format 3", "CREATE TABLE snapshot"};
    for (guint i = 0; i < G_N_ELEMENTS(paths); i++) {
        g_autofree char *bytes = NULL;
        gsize length = 0;
        g_assert_true(g_file_get_contents(paths[i], &bytes, &length, NULL));
        g_assert_cmpuint(length, >, 4096);
        for (guint c = 0; c < G_N_ELEMENTS(canaries); c++)
            for (gsize offset = 0, n = strlen(canaries[c]); offset + n <= length; offset++)
                g_assert_true(memcmp(bytes + offset, canaries[c], n) != 0);
    }
    g_assert_cmpint(metiq_desktop_store_purge(&s), ==, SQLITE_OK);
    g_assert_cmpint(g_rmdir(root), ==, 0);
}

typedef struct {
    MetiqDesktopStore *store;
    const char *id;
    const char *method;
    unsigned calls;
} OutboxFixture;

static json_t *outbox_call(const char *method, json_t *params, gboolean *not_written,
    gpointer data)
{
    OutboxFixture *f = data;
    f->calls++;
    g_assert_cmpstr(method, ==, f->method);
    g_assert_cmpstr(json_string_value(json_object_get(params, "clientMessageId")), ==, f->id);
    g_assert_false(*not_written);
    g_autoptr(GPtrArray) rows = NULL;
    g_assert_cmpint(metiq_desktop_store_outbox_rows(f->store, &binding, &rows), ==, SQLITE_OK);
    g_assert_cmpuint(rows->len, ==, 1);
    MetiqOutboxRow *row = rows->pdata[0];
    if (g_str_equal(method, "chat.submitStatus")) {
        g_assert_cmpstr(row->state, ==, "ambiguous");
        return json_pack("{s:s,s:s}", "state", "notFound", "clientMessageId", f->id);
    }
    g_assert_cmpstr(row->state, ==, "sending");
    g_assert_cmpstr(json_string_value(json_object_get(params, "text")), ==, "hello");
    return json_pack("{s:s,s:s,s:s,s:s}", "state", "accepted", "clientMessageId", f->id,
        "sessionKey", "s", "runId", "run");
}

static void test_outbox(gboolean recover, gboolean switch_profile)
{
    g_autofree char *root = root_new();
    g_autofree char *id = NULL;
    MetiqDesktopStore *store = NULL;
    g_assert_cmpint(metiq_desktop_store_open(&store, root, &binding, &binding, TRUE, collection), ==, SQLITE_OK);
    g_assert_cmpint(metiq_desktop_store_enqueue_text(store, &binding, "s", FALSE, TRUE, 1,
        "{\"sessionKey\":\"s\",\"text\":\"hello\"}", &id), ==, SQLITE_OK);
    g_autoptr(GPtrArray) rows = NULL;
    g_assert_cmpint(metiq_desktop_store_outbox_rows(store, &binding, &rows), ==, SQLITE_OK);
    g_assert_cmpuint(rows->len, ==, 1);
    MetiqOutboxRow *row = rows->pdata[0];
    g_assert_cmpstr(row->state, ==, "queued");
    if (recover) {
        gboolean changed = FALSE;
        g_assert_cmpint(metiq_desktop_store_outbox_update(store, &binding, row, "sending", NULL, NULL, 2, &changed), ==, SQLITE_OK);
        g_assert_true(changed);
        metiq_desktop_store_close(&store);
        g_assert_cmpint(metiq_desktop_store_open(&store, root, &binding, NULL, TRUE, collection), ==, SQLITE_OK);
    }
    OutboxFixture f = {store, id, recover ? "chat.submitStatus" : "chat.submit", 0};
    g_autoptr(GHashTable) idle = g_hash_table_new(g_str_hash, g_str_equal);
    g_hash_table_add(idle, "s");
    MetiqCacheBinding current = binding;
    if (switch_profile) current.profile = "00000000-0000-4000-8000-000000000003";
    g_assert_cmpint(metiq_outbox_drain(store, &current, idle, recover, outbox_call, &f), ==,
        switch_profile ? SQLITE_AUTH : SQLITE_OK);
    if (recover)
        g_assert_cmpint(metiq_outbox_drain(store, &current, idle, TRUE, outbox_call, &f), ==, SQLITE_OK);
    g_assert_cmpuint(f.calls, ==, recover ? 2 : switch_profile ? 0 : 1);
    g_clear_pointer(&rows, g_ptr_array_unref);
    g_assert_cmpint(metiq_desktop_store_outbox_rows(store, &binding, &rows), ==, SQLITE_OK);
    g_assert_cmpuint(rows->len, ==, (recover || switch_profile) ? 1 : 0);
    if (rows->len) g_assert_cmpstr(((MetiqOutboxRow *)rows->pdata[0])->state, ==, recover ? "ambiguous" : "queued");
    g_assert_cmpint(metiq_desktop_store_purge(&store), ==, SQLITE_OK);
    g_assert_cmpint(g_rmdir(root), ==, 0);
}

static void OutboxCommitBeforeSend(void) { test_outbox(FALSE, FALSE); }
static void OutboxAmbiguousNeverReplays(void) { test_outbox(TRUE, FALSE); }
static void OutboxProfileSwitchDoesNotRetarget(void) { test_outbox(FALSE, TRUE); }

static void OutboxTransitionTable(void)
{
    const char *states[] = {"queued", "sending", "acknowledged", "failed", "ambiguous"};
    const unsigned allowed[] = {2, 29, 0, 0, 12};
    for (unsigned from = 0; from < G_N_ELEMENTS(states); from++)
        for (unsigned to = 0; to < G_N_ELEMENTS(states); to++)
            g_assert_cmpint(metiq_outbox_transition(states[from], states[to]), ==,
                !!(allowed[from] & (1u << to)));
}

static void OutboxStorageEnablementAndPurge(void)
{
    g_assert_cmpstr(g_getenv("METIQ_PRIVATE_SIGNER_TEST"), ==, "1");
    g_assert_true(metiq_storage_default("local", "managed"));
    g_assert_false(metiq_storage_default("local", NULL));
    g_assert_false(metiq_storage_default("wss", "managed"));
    json_auto_t *profile = json_pack("{s:s,s:s,s:s}", "id", binding.profile,
        "credential_ref", binding.credential, "transport", "local");
    g_assert_false(metiq_storage_enabled(profile));
    g_assert_true(metiq_storage_record_managed_service(profile, "managed"));
    g_assert_true(metiq_storage_enabled(profile));
    json_auto_t *remote = json_deep_copy(profile);
    json_object_set_new(remote, "id", json_string("00000000-0000-4000-8000-000000000003"));
    json_object_set_new(remote, "transport", json_string("wss"));
    g_assert_false(metiq_storage_record_managed_service(remote, "managed"));
    g_assert_false(metiq_storage_enabled(remote));
    g_assert_true(metiq_storage_set_choice(remote, TRUE));
    g_assert_true(metiq_storage_enabled(remote));
    MetiqDesktopStore *store = NULL;
    g_assert_cmpint(metiq_storage_open(profile, binding.device, TRUE, collection, &store), ==, SQLITE_OK);
    g_autofree char *directory = g_strdup(store->directory);
    metiq_desktop_store_close(&store);
    g_assert_true(metiq_storage_set_choice(profile, FALSE));
    g_assert_false(metiq_storage_enabled(profile));
    g_assert_cmpint(metiq_storage_purge(profile, collection), ==, SQLITE_OK);
    g_assert_false(g_file_test(directory, G_FILE_TEST_EXISTS));
}

static void OutboxActionsRespectDispatchBoundary(void)
{
    g_autofree char *root = root_new();
    g_autofree char *id = NULL, *draft = NULL;
    g_autoptr(GPtrArray) rows = NULL;
    MetiqDesktopStore *store = NULL;
    gboolean changed;
    g_assert_cmpint(metiq_desktop_store_open(&store, root, &binding, &binding, TRUE, collection), ==, SQLITE_OK);
    g_assert_cmpint(metiq_desktop_store_enqueue_text(store, &binding, "s", FALSE, TRUE, 1,
        "{\"sessionKey\":\"s\",\"text\":\"old\"}", &id), ==, SQLITE_OK);
    g_assert_cmpint(metiq_desktop_store_outbox_rows(store, &binding, &rows), ==, SQLITE_OK);
    MetiqOutboxRow *stale = rows->pdata[0];
    g_assert_cmpint(metiq_desktop_store_outbox_action(store, &binding, "other", id, METIQ_OUTBOX_DISMISS,
        NULL, 2, &changed, &draft), ==, SQLITE_OK);
    g_assert_false(changed);
    g_assert_cmpint(metiq_desktop_store_outbox_action(store, &binding, "s", id, METIQ_OUTBOX_EDIT,
        " edited ", 2, &changed, &draft), ==, SQLITE_OK);
    g_assert_true(changed);
    g_assert_cmpint(metiq_desktop_store_outbox_update(store, &binding, stale, "sending", NULL, NULL, 3, &changed), ==, SQLITE_OK);
    g_assert_false(changed);
    g_clear_pointer(&rows, g_ptr_array_unref);
    g_assert_cmpint(metiq_desktop_store_outbox_rows(store, &binding, &rows), ==, SQLITE_OK);
    MetiqOutboxRow *row = rows->pdata[0];
    g_assert_cmpstr(row->id, ==, id);
    g_assert_nonnull(strstr(row->body, "edited"));
    g_assert_cmpint(metiq_desktop_store_outbox_update(store, &binding, row, "sending", NULL, NULL, 3, &changed), ==, SQLITE_OK);
    g_assert_true(changed);
    for (int action = METIQ_OUTBOX_EDIT; action <= METIQ_OUTBOX_COPY; action++) {
        g_assert_cmpint(metiq_desktop_store_outbox_action(store, &binding, "s", id, action,
            "too late", 4, &changed, &draft), ==, SQLITE_OK);
        g_assert_false(changed);
    }
    MetiqOutboxRow sending = *row;
    sending.state = "sending";
    g_assert_cmpint(metiq_desktop_store_outbox_update(store, &binding, &sending, "ambiguous", NULL, NULL, 5, &changed), ==, SQLITE_OK);
    g_assert_true(changed);
    g_assert_cmpint(metiq_desktop_store_outbox_action(store, &binding, "s", id, METIQ_OUTBOX_COPY,
        NULL, 6, &changed, &draft), ==, SQLITE_OK);
    g_assert_true(changed);
    g_assert_cmpstr(draft, ==, "edited");
    g_clear_pointer(&draft, g_free);
    g_clear_pointer(&rows, g_ptr_array_unref);
    g_assert_cmpint(metiq_desktop_store_outbox_rows(store, &binding, &rows), ==, SQLITE_OK);
    g_assert_cmpuint(rows->len, ==, 1);
    g_assert_cmpstr(((MetiqOutboxRow *)rows->pdata[0])->state, ==, "ambiguous");
    g_assert_cmpint(metiq_desktop_store_outbox_action(store, &binding, "s", id, METIQ_OUTBOX_DISMISS,
        NULL, 7, &changed, &draft), ==, SQLITE_OK);
    g_assert_true(changed);
    g_clear_pointer(&rows, g_ptr_array_unref);
    g_assert_cmpint(metiq_desktop_store_outbox_rows(store, &binding, &rows), ==, SQLITE_OK);
    g_assert_cmpuint(rows->len, ==, 0);
    g_assert_cmpint(metiq_desktop_store_purge(&store), ==, SQLITE_OK);
    g_assert_cmpint(g_rmdir(root), ==, 0);
}

static const char edit_schema[] = "{\"schemaVersion\":1,\"fields\":["
    "{\"path\":\"storage.encrypt\",\"type\":\"bool\",\"editable\":true,\"sensitive\":false},"
    "{\"path\":\"agent.default_model\",\"type\":\"string\",\"editable\":true,\"sensitive\":false},"
    "{\"path\":\"providers.openai.api_key\",\"type\":\"string\",\"editable\":false,\"sensitive\":true}]}";
static const char edit_base[] = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa";

typedef struct {
    MetiqDesktopStore *store;
    guint patches;
    gboolean lost, matches, changed_schema, conflict;
} EditFixture;

static json_t *edit_rpc(const char *method, const json_t *params, gpointer data)
{
    EditFixture *f = data;
    if (g_str_equal(method, "config.desktopSchema")) {
        json_t *payload = json_loads(f->changed_schema ?
            "{\"schemaVersion\":1,\"fields\":[{\"path\":\"agent.default_model\",\"editable\":false,\"sensitive\":false,\"type\":\"string\"}]}" :
            edit_schema, 0, NULL);
        return json_pack("{s:b,s:o}", "ok", 1, "payload", payload);
    }
    if (g_str_equal(method, "config.desktopGet")) {
        g_assert_true(f->lost);
        return json_pack("{s:b,s:{s:{s:b}}}", "ok", 1, "payload", "values", "storage.encrypt", !f->matches);
    }
    if (g_str_equal(method, "tasks.update")) {
        g_assert_cmpstr(json_string_value(json_object_get(params, "task_id")), ==, "one");
        g_assert_cmpint(json_integer_value(json_object_get(params, "expected_revision")), ==, 7);
        g_assert_cmpstr(json_string_value(json_object_get(json_object_get(params, "changes"), "title")), ==, "new");
        return json_loads("{\"ok\":false,\"error\":{\"code\":\"INVALID_REQUEST\",\"details\":{\"resource\":\"task:one\",\"current_version\":8}}}", 0, NULL);
    }
    g_assert_cmpstr(method, ==, "config.desktopPatch");
    f->patches++;
    g_assert_false(f->changed_schema);
    g_assert_cmpstr(json_string_value(json_object_get(params, "baseHash")), ==, edit_base);
    g_assert_cmpstr(json_string_value(json_object_get(params, "restart")), ==, "defer");
    g_assert_null(json_object_get(params, "originals"));
    g_assert_cmpuint(json_array_size(json_object_get(params, "changes")), ==, (f->lost || f->conflict) ? 1 : 2);
    g_autoptr(GPtrArray) rows = NULL;
    g_assert_cmpint(metiq_pending_edits_list(f->store, &binding, &rows), ==, SQLITE_OK);
    MetiqPendingEdit *config = NULL;
    for (guint i = 0; i < rows->len; i++) {
        MetiqPendingEdit *candidate = rows->pdata[i];
        if (!candidate->task_id) config = candidate;
    }
    g_assert_nonnull(config);
    g_assert_cmpstr(config->state, ==, "submitting");
    if (f->lost) return NULL;
    if (f->conflict) return json_loads("{\"ok\":false,\"error\":{\"code\":\"INVALID_REQUEST\",\"details\":{\"resource\":\"config\"}}}", 0, NULL);
    return json_loads("{\"ok\":true,\"payload\":{\"ok\":true,\"hash\":\"new\",\"restart_pending\":true}}", 0, NULL);
}

static MetiqPendingEdit *save_edit(MetiqDesktopStore *store, const char *task_id, const char *originals,
                                  const char *changes, gint64 now)
{
    json_auto_t *schema = json_loads(edit_schema, 0, NULL);
    json_auto_t *original = json_loads(originals, 0, NULL);
    json_auto_t *change = json_loads(changes, 0, NULL);
    json_auto_t *base = task_id ? json_integer(7) : json_string(edit_base);
    MetiqPendingEdit *row = NULL;
    g_assert_cmpint(metiq_pending_edit_save(store, &binding, task_id, base, original, change, schema, now, &row), ==, SQLITE_OK);
    return row;
}

static void PendingEditMergesPerTarget(void)
{
    json_auto_t *profile = json_pack("{s:s,s:s,s:s}", "id", binding.profile, "credential_ref", binding.credential, "transport", "local");
    MetiqDesktopStore *store = NULL;
    g_assert_true(metiq_storage_set_choice(profile, FALSE));
    g_assert_cmpint(metiq_storage_open(profile, binding.device, TRUE, collection, &store), ==, SQLITE_AUTH);
    g_assert_true(metiq_storage_set_choice(profile, TRUE));
    g_assert_cmpint(metiq_storage_open(profile, binding.device, TRUE, collection, &store), ==, SQLITE_OK);
    g_autoptr(MetiqPendingEdit) first = save_edit(store, NULL, "{\"storage.encrypt\":true}", "{\"storage.encrypt\":false}", 1);
    g_autoptr(MetiqPendingEdit) merged = save_edit(store, NULL, "{\"storage.encrypt\":false,\"agent.default_model\":\"old\"}",
        "{\"storage.encrypt\":true,\"agent.default_model\":\"new\"}", 2);
    g_autoptr(MetiqPendingEdit) task = save_edit(store, "one", "{\"title\":\"old\"}", "{\"title\":\" new \"}", 3);
    g_autoptr(MetiqPendingEdit) other = save_edit(store, "two", "{}", "{\"title\":\"other\"}", 4);
    g_assert_cmpstr(first->id, ==, merged->id);
    g_assert_true(json_is_true(json_object_get(json_object_get(merged->body, "originals"), "storage.encrypt")));
    g_autoptr(GPtrArray) rows = NULL;
    g_assert_cmpint(metiq_pending_edits_list(store, &binding, &rows), ==, SQLITE_OK);
    g_assert_cmpuint(rows->len, ==, 3);
    json_auto_t *base = json_string(edit_base), *schema = json_loads(edit_schema, 0, NULL);
    json_auto_t *secret = json_pack("{s:s}", "providers.openai.api_key", "canary");
    MetiqPendingEdit *invalid = NULL;
    g_assert_cmpint(metiq_pending_edit_save(store, &binding, NULL, base, secret, secret, schema, 5, &invalid), ==, SQLITE_MISMATCH);
    g_assert_null(invalid);
    EditFixture fixture = {.store = store};
    MetiqPendingEditState state;
    gboolean restart;
    g_assert_cmpint(metiq_pending_edit_submit(store, &binding, first, 6, edit_rpc, &fixture, &state, &restart), ==, SQLITE_CONSTRAINT);
    g_assert_cmpint(metiq_pending_edit_submit(store, &binding, merged, 7, edit_rpc, &fixture, &state, &restart), ==, SQLITE_OK);
    g_assert_cmpint(state, ==, METIQ_EDIT_APPLIED);
    g_assert_true(restart);
    g_assert_cmpuint(fixture.patches, ==, 1);
    g_assert_cmpint(metiq_pending_edit_submit(store, &binding, task, 8, edit_rpc, &fixture, &state, &restart), ==, SQLITE_OK);
    g_assert_cmpint(state, ==, METIQ_EDIT_CONFLICT);
    g_assert_cmpint(metiq_pending_edit_discard(store, &binding, merged->id), ==, SQLITE_OK);
    g_autoptr(MetiqPendingEdit) stale = save_edit(store, NULL, "{\"storage.encrypt\":true}", "{\"storage.encrypt\":false}", 9);
    fixture.conflict = TRUE;
    g_assert_cmpint(metiq_pending_edit_submit(store, &binding, stale, 10, edit_rpc, &fixture, &state, &restart), ==, SQLITE_OK);
    g_assert_cmpint(state, ==, METIQ_EDIT_CONFLICT);
    metiq_desktop_store_close(&store);
    g_assert_cmpint(metiq_storage_purge(profile, collection), ==, SQLITE_OK);
}

static void PendingEditIndeterminateReconcilesByValue(void)
{
    for (int matches = 0; matches <= 1; matches++) {
        g_autofree char *root = root_new();
        MetiqDesktopStore *store = NULL;
        g_assert_cmpint(metiq_desktop_store_open(&store, root, &binding, &binding, TRUE, collection), ==, SQLITE_OK);
        g_autoptr(MetiqPendingEdit) edit = save_edit(store, NULL, "{\"storage.encrypt\":true}", "{\"storage.encrypt\":false}", 1);
        EditFixture fixture = {.store = store, .lost = TRUE, .matches = matches};
        MetiqPendingEditState state;
        gboolean restart;
        g_assert_cmpint(metiq_pending_edit_submit(store, &binding, edit, 2, edit_rpc, &fixture, &state, &restart), ==, SQLITE_OK);
        g_assert_cmpint(state, ==, METIQ_EDIT_SUBMITTING);
        g_assert_cmpint(metiq_pending_edit_discard(store, &binding, edit->id), ==, SQLITE_CONSTRAINT);
        metiq_desktop_store_close(&store);
        g_assert_cmpint(metiq_desktop_store_open(&store, root, &binding, NULL, TRUE, collection), ==, SQLITE_OK);
        fixture.store = store;
        g_assert_cmpint(metiq_pending_edit_reconcile(store, &binding, NULL, 3, edit_rpc, &fixture, &state), ==, SQLITE_OK);
        g_assert_cmpint(state, ==, matches ? METIQ_EDIT_APPLIED : METIQ_EDIT_CONFLICT);
        g_assert_cmpuint(fixture.patches, ==, 1);
        g_assert_cmpint(metiq_desktop_store_purge(&store), ==, SQLITE_OK);
        g_assert_cmpint(g_rmdir(root), ==, 0);
    }
}

static void PendingEditSchemaChangedDoesNotWrite(void)
{
    g_autofree char *root = root_new();
    MetiqDesktopStore *store = NULL;
    g_assert_cmpint(metiq_desktop_store_open(&store, root, &binding, &binding, TRUE, collection), ==, SQLITE_OK);
    g_autoptr(MetiqPendingEdit) edit = save_edit(store, NULL, "{\"agent.default_model\":\"old\"}",
        "{\"agent.default_model\":\"canary\"}", 1);
    EditFixture fixture = {.store = store, .changed_schema = TRUE};
    MetiqPendingEditState state;
    gboolean restart;
    g_assert_cmpint(metiq_pending_edit_submit(store, &binding, edit, 2, edit_rpc, &fixture, &state, &restart), ==, SQLITE_OK);
    g_assert_cmpint(state, ==, METIQ_EDIT_FAILED);
    g_assert_cmpuint(fixture.patches, ==, 0);
    g_autoptr(GPtrArray) rows = NULL;
    g_assert_cmpint(metiq_pending_edits_list(store, &binding, &rows), ==, SQLITE_OK);
    MetiqPendingEdit *failed = rows->pdata[0];
    g_assert_cmpstr(failed->failure_code, ==, "schema_changed");
    g_assert_cmpstr(json_string_value(json_array_get(json_object_get(failed->body, "invalid_fields"), 0)), ==, "agent.default_model");
    g_assert_cmpuint(json_array_size(json_object_get(failed->body, "changes")), ==, 0);
    g_assert_cmpint(metiq_desktop_store_purge(&store), ==, SQLITE_OK);
    g_assert_cmpint(g_rmdir(root), ==, 0);
}

int main(int argc, char **argv)
{
    g_test_init(&argc, &argv, NULL);
    g_test_add_func("/desktop-store/CacheLockedAndDiskFullPreserveDraft", CacheLockedAndDiskFullPreserveDraft);
    g_test_add_func("/desktop-store/CacheRejectsIncognitoAndOtherPrincipal", CacheRejectsIncognitoAndOtherPrincipal);
    g_test_add_func("/desktop-store/CacheDatabaseAndWALCanaries", CacheDatabaseAndWALCanaries);
    g_test_add_func("/desktop-store/OutboxCommitBeforeSend", OutboxCommitBeforeSend);
    g_test_add_func("/desktop-store/OutboxAmbiguousNeverReplays", OutboxAmbiguousNeverReplays);
    g_test_add_func("/desktop-store/OutboxProfileSwitchDoesNotRetarget", OutboxProfileSwitchDoesNotRetarget);
    g_test_add_func("/desktop-store/OutboxTransitionTable", OutboxTransitionTable);
    g_test_add_func("/desktop-store/OutboxStorageEnablementAndPurge", OutboxStorageEnablementAndPurge);
    g_test_add_func("/desktop-store/OutboxActionsRespectDispatchBoundary", OutboxActionsRespectDispatchBoundary);
    g_test_add_func("/desktop-store/PendingEditMergesPerTarget", PendingEditMergesPerTarget);
    g_test_add_func("/desktop-store/PendingEditIndeterminateReconcilesByValue", PendingEditIndeterminateReconcilesByValue);
    g_test_add_func("/desktop-store/PendingEditSchemaChangedDoesNotWrite", PendingEditSchemaChangedDoesNotWrite);
    return g_test_run();
}
