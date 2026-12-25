#include "surfaces/voice-media.h"
#include <glib/gstdio.h>
#include <string.h>

typedef struct { GQueue output; gboolean muted, cancelled; } Fake;
static void flush(gpointer data)
{
    Fake *fake = data;
    g_assert_true(fake->muted);
    g_queue_clear(&fake->output);
}
static void cancel(gpointer data)
{
    Fake *fake = data;
    g_assert_true(g_queue_is_empty(&fake->output));
    fake->cancelled = TRUE;
}

static void barge_in(void)
{
    Fake fake = {0};
    g_queue_push_tail(&fake.output, (void *)"audio");
    talk_barge_in(&fake.muted, flush, cancel, &fake);
    g_assert_true(fake.cancelled);
}

static void memory_only(void)
{
    g_autoptr(GError) error = NULL;
    g_autofree char *path = g_dir_make_tmp("metiq-talk-test-XXXXXX", &error);
    g_assert_no_error(error);
    g_autofree char *cwd = g_get_current_dir();
    g_assert_cmpint(g_chdir(path), ==, 0);
    guint8 *bytes = g_malloc(40000);
    for (gsize i = 0; i < 40000; i++) bytes[i] = i % 251;
    g_autoptr(GBytes) expected = g_bytes_new_take(bytes, 40000);
    TalkChunks chunks = {.pending = g_bytes_ref(expected)};
    for (gsize offset = 0; offset < 40000;) {
        g_autofree char *encoded = talk_chunks_take(&chunks);
        g_assert_nonnull(encoded);
        gsize count;
        g_autofree guint8 *decoded = g_base64_decode(encoded, &count);
        g_assert_cmpuint(count, ==, MIN(40000 - offset, 32768));
        g_assert_true(!memcmp(bytes + offset, decoded, count));
        offset += count;
    }
    g_assert_null(talk_chunks_take(&chunks));
    g_autoptr(GDir) dir = g_dir_open(path, 0, &error);
    g_assert_no_error(error);
    g_assert_null(g_dir_read_name(dir));
    g_assert_cmpint(g_chdir(cwd), ==, 0);
    g_assert_cmpint(g_rmdir(path), ==, 0);
}

int main(int argc, char **argv)
{
    g_test_init(&argc, &argv, NULL);
    g_test_add_func("/voice/TalkBargeInFlushesPlayback", barge_in);
    g_test_add_func("/voice/TalkAudioNeverPersisted", memory_only);
    return g_test_run();
}
