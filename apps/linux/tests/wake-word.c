#include "surfaces/wake-word.h"

typedef struct {
    gboolean capturing, listening;
    guint starts, stops, frames, sends;
    int match;
} Fixture;
static gboolean start(WakeListener *listener G_GNUC_UNUSED, gpointer data)
{
    Fixture *f = data;
    f->starts++;
    return f->capturing = TRUE;
}
static void stop(gpointer data)
{
    Fixture *f = data;
    f->capturing = FALSE;
    f->stops++;
}
static int detect(GBytes *bytes, gpointer data)
{
    Fixture *f = data;
    g_assert_true(f->capturing);
    g_assert_cmpuint(g_bytes_get_size(bytes), ==, 2);
    f->frames++;
    return f->match;
}
static void state(gboolean enabled, gpointer data) { ((Fixture *)data)->listening = enabled; }
static void activate(gpointer data)
{
    Fixture *f = data;
    g_assert_false(f->capturing);
    f->sends++;
}
static const WakeOps ops = {start, stop, detect, state, activate};

static void stays_local(void)
{
    Fixture f = {0};
    WakeListener *w = wake_listener_new(&ops, &f);
    g_autoptr(GBytes) pcm = g_bytes_new_static("\0\0", 2);
    wake_listener_target(w, &f, 1, 1);
    wake_listener_locked(w, FALSE);
    wake_listener_feed(w, pcm);
    g_assert_cmpuint(f.frames, ==, 0);
    wake_listener_enabled(w, TRUE);
    g_assert_true(f.listening);
    wake_listener_feed(w, pcm);
    g_assert_cmpuint(f.frames, ==, 1);
    g_assert_cmpuint(f.sends, ==, 0);
    f.match = 1;
    wake_listener_feed(w, pcm);
    wake_listener_feed(w, pcm);
    g_assert_cmpuint(f.frames, ==, 2);
    g_assert_cmpuint(f.sends, ==, 1);
    wake_listener_free(w);
}
static void stops_when_locked(void)
{
    Fixture f = {0};
    WakeListener *w = wake_listener_new(&ops, &f);
    g_autoptr(GBytes) pcm = g_bytes_new_static("\0\0", 2);
    wake_listener_target(w, &f, 1, 1);
    wake_listener_enabled(w, TRUE);
    g_assert_false(f.capturing);
    wake_listener_locked(w, FALSE);
    g_assert_true(f.listening);
    wake_listener_locked(w, TRUE);
    g_assert_false(f.capturing);
    g_assert_false(f.listening);
    f.match = 1;
    wake_listener_feed(w, pcm);
    g_assert_cmpuint(f.frames, ==, 0);
    g_assert_cmpuint(f.sends, ==, 0);
    wake_listener_locked(w, FALSE);
    g_assert_true(f.capturing);
    wake_listener_enabled(w, FALSE);
    wake_listener_locked(w, TRUE);
    wake_listener_locked(w, FALSE);
    g_assert_false(f.capturing);
    wake_listener_free(w);
}
static void profile_switch(void)
{
    Fixture f = {0};
    const char other = 0;
    WakeListener *w = wake_listener_new(&ops, &f);
    wake_listener_target(w, &f, 1, 1);
    wake_listener_enabled(w, TRUE);
    wake_listener_locked(w, FALSE);
    g_assert_cmpuint(f.starts, ==, 1);
    /* Socket counters are controller-local; another profile can have the same pair. */
    wake_listener_target(w, &other, 1, 1);
    g_assert_cmpuint(f.stops, ==, 1);
    g_assert_cmpuint(f.starts, ==, 2);
    wake_listener_free(w);
}

int main(int argc, char **argv)
{
    g_test_init(&argc, &argv, NULL);
    g_test_add_func("/voice/WakeWordAudioStaysOnDevice", stays_local);
    g_test_add_func("/voice/WakeWordStopsWhenLocked", stops_when_locked);
    g_test_add_func("/voice/WakeWordDiscardsCaptureOnProfileSwitch", profile_switch);
    return g_test_run();
}
