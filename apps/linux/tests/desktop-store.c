#include "../src/app/desktop-store.c"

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

int main(int argc, char **argv)
{
    g_test_init(&argc, &argv, NULL);
    g_test_add_func("/desktop-store/CacheLockedAndDiskFullPreserveDraft", CacheLockedAndDiskFullPreserveDraft);
    g_test_add_func("/desktop-store/CacheRejectsIncognitoAndOtherPrincipal", CacheRejectsIncognitoAndOtherPrincipal);
    g_test_add_func("/desktop-store/CacheDatabaseAndWALCanaries", CacheDatabaseAndWALCanaries);
    return g_test_run();
}
