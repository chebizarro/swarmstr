#include "wake-word.h"
#include "audio.h"
#include <glib-unix.h>
#include <gmodule.h>
#include <unistd.h>

struct WakeListener {
    const WakeOps *ops;
    gpointer data;
    gconstpointer context;
    guint64 owner, generation;
    gboolean enabled, unlocked, listening;
};

WakeListener *wake_listener_new(const WakeOps *ops, gpointer data)
{
    WakeListener *w = g_new0(WakeListener, 1);
    w->ops = ops;
    w->data = data;
    return w;
}

static void stop(WakeListener *w)
{
    if (!w->listening) return;
    w->listening = FALSE;
    w->ops->stop(w->data);
    w->ops->state(FALSE, w->data);
}

static void reconcile(WakeListener *w)
{
    if (!w->listening && w->enabled && w->unlocked && w->context && w->owner && w->ops->start(w, w->data)) {
        w->listening = TRUE;
        w->ops->state(TRUE, w->data);
    }
}

void wake_listener_free(WakeListener *w) { stop(w); g_free(w); }

void wake_listener_target(WakeListener *w, gconstpointer context, guint64 owner, guint64 generation)
{
    if (w->context == context && w->owner == owner && w->generation == generation) return;
    stop(w);
    w->context = context;
    w->owner = owner;
    w->generation = generation;
    reconcile(w);
}

void wake_listener_enabled(WakeListener *w, gboolean enabled)
{
    if (enabled == w->enabled) return;
    w->enabled = enabled;
    if (enabled) reconcile(w); else stop(w);
}

void wake_listener_locked(WakeListener *w, gboolean locked)
{
    if (w->unlocked == !locked) return;
    w->unlocked = !locked;
    if (locked) stop(w); else reconcile(w);
}

void wake_listener_feed(WakeListener *w, GBytes *pcm)
{
    if (!w->listening) return;
    int match = w->ops->detect(pcm, w->data);
    if (match) stop(w);
    if (match > 0) w->ops->activate(w->data);
}

void wake_listener_failed(WakeListener *w) { stop(w); }

struct WakeCapture {
    WakeListener *listener;
    TalkAudio *audio;
    GDBusProxy *session;
    guint input;
    GModule *module;
    void *spotter;
    void *(*open)(const char *, const char *);
    int (*feed)(void *, const gint16 *, gsize);
    void (*close)(void *);
    void (*state)(gboolean, gpointer);
    void (*activate)(gpointer);
    gpointer data;
};

static void capture_stop(gpointer data)
{
    WakeCapture *w = data;
    g_clear_handle_id(&w->input, g_source_remove);
    g_clear_pointer(&w->audio, talk_audio_close);
    if (w->spotter) w->close(w->spotter);
    w->spotter = NULL;
    g_clear_pointer(&w->module, g_module_close);
}

static gboolean input_error(gpointer data)
{
    WakeCapture *w = data;
    wake_listener_failed(w->listener);
    return G_SOURCE_REMOVE;
}

static gboolean input_ready(gint fd G_GNUC_UNUSED, GIOCondition condition, gpointer data)
{
    WakeCapture *w = data;
    if (condition & (G_IO_HUP | G_IO_ERR | G_IO_NVAL)) return input_error(w);
    g_autoptr(GBytes) bytes = talk_audio_pull(w->audio);
    if (bytes) wake_listener_feed(w->listener, bytes);
    return w->input ? G_SOURCE_CONTINUE : G_SOURCE_REMOVE;
}

static gboolean capture_start(WakeListener *listener G_GNUC_UNUSED, gpointer data)
{
    WakeCapture *w = data;
#ifdef METIQ_WAKE_PACKAGE
    w->module = g_module_open(METIQ_WAKE_PACKAGE "/libmetiq-wake.so", G_MODULE_BIND_LOCAL);
    if (w->module &&
        g_module_symbol(w->module, "wake_spotter_open", (gpointer *)&w->open) &&
        g_module_symbol(w->module, "wake_spotter_feed", (gpointer *)&w->feed) &&
        g_module_symbol(w->module, "wake_spotter_close", (gpointer *)&w->close)) {
        w->spotter = w->open(METIQ_WAKE_PACKAGE "/acoustic", METIQ_WAKE_PACKAGE "/pronunciation.dict");
        if (w->spotter) w->audio = talk_audio_open((TalkFormat){16000, 1}, (TalkFormat){0});
        if (w->audio) {
            talk_audio_on_error(w->audio, input_error, w);
            w->input = g_unix_fd_add(talk_audio_fd(w->audio), G_IO_IN | G_IO_ERR | G_IO_HUP, input_ready, w);
            talk_audio_record(w->audio, TRUE);
            return TRUE;
        }
    }
#endif
    capture_stop(w);
    return FALSE;
}

static int capture_detect(GBytes *bytes, gpointer data)
{
    WakeCapture *w = data;
    gsize n;
    const gint16 *samples = g_bytes_get_data(bytes, &n);
    if (n % sizeof(*samples)) return -1;
#if G_BYTE_ORDER != G_LITTLE_ENDIAN
    return -1;
#else
    return w->feed(w->spotter, samples, n / sizeof(*samples));
#endif
}
static void capture_state(gboolean on, gpointer data) { WakeCapture *w = data; w->state(on, w->data); }
static void capture_activate(gpointer data) { WakeCapture *w = data; w->activate(w->data); }

static void sync_lock(WakeCapture *w)
{
    g_autofree char *owner = g_dbus_proxy_get_name_owner(w->session);
    g_autoptr(GVariant) locked = g_dbus_proxy_get_cached_property(w->session, "LockedHint");
    g_autoptr(GVariant) active = g_dbus_proxy_get_cached_property(w->session, "Active");
    wake_listener_locked(w->listener, !owner || !locked || !active ||
        !g_variant_is_of_type(locked, G_VARIANT_TYPE_BOOLEAN) ||
        !g_variant_is_of_type(active, G_VARIANT_TYPE_BOOLEAN) ||
        g_variant_get_boolean(locked) || !g_variant_get_boolean(active));
}
static void lock_properties(GDBusProxy *proxy G_GNUC_UNUSED, GVariant *changed,
    const gchar *const *invalidated, gpointer data)
{
    gboolean value;
    if (g_variant_lookup(changed, "LockedHint", "b", &value) ||
        g_variant_lookup(changed, "Active", "b", &value) ||
        (invalidated && (g_strv_contains(invalidated, "LockedHint") || g_strv_contains(invalidated, "Active"))))
        sync_lock(data);
}
static void lock_owner(GObject *o G_GNUC_UNUSED, GParamSpec *ps G_GNUC_UNUSED, gpointer data)
{
    WakeCapture *w = data;
    /* The original session identity is no longer authoritative after a restart. */
    wake_listener_locked(w->listener, TRUE);
    g_clear_object(&w->session);
}
static void lock_signal(GDBusProxy *p G_GNUC_UNUSED, const char *sender G_GNUC_UNUSED,
                        const char *signal, GVariant *v G_GNUC_UNUSED, gpointer data)
{
    WakeCapture *w = data;
    if (g_str_equal(signal, "Lock")) wake_listener_locked(w->listener, TRUE);
    /* Unlock is a request; wait for the desktop to clear LockedHint. */
}

static void listen_for_lock(WakeCapture *w)
{
    g_autoptr(GDBusConnection) bus = g_bus_get_sync(G_BUS_TYPE_SYSTEM, NULL, NULL);
    if (!bus) return;
    g_autoptr(GVariant) reply = g_dbus_connection_call_sync(bus, "org.freedesktop.login1",
        "/org/freedesktop/login1", "org.freedesktop.login1.Manager", "GetSessionByPID",
        g_variant_new("(u)", (guint)getpid()), G_VARIANT_TYPE("(o)"),
        G_DBUS_CALL_FLAGS_NO_AUTO_START, 2000, NULL, NULL);
    if (!reply) return;
    const char *path;
    g_variant_get(reply, "(&o)", &path);
    w->session = g_dbus_proxy_new_sync(bus, G_DBUS_PROXY_FLAGS_DO_NOT_AUTO_START, NULL, "org.freedesktop.login1",
        path, "org.freedesktop.login1.Session", NULL, NULL);
    if (!w->session) return;
    g_signal_connect(w->session, "g-properties-changed", G_CALLBACK(lock_properties), w);
    g_signal_connect(w->session, "notify::g-name-owner", G_CALLBACK(lock_owner), w);
    g_signal_connect(w->session, "g-signal", G_CALLBACK(lock_signal), w);
    sync_lock(w);
}

WakeCapture *wake_capture_new(void (*state)(gboolean, gpointer), void (*activate)(gpointer), gpointer data)
{
    static const WakeOps ops = {capture_start, capture_stop, capture_detect, capture_state, capture_activate};
    WakeCapture *w = g_new0(WakeCapture, 1);
    w->state = state; w->activate = activate; w->data = data;
    w->listener = wake_listener_new(&ops, w);
    return w;
}

void wake_capture_enable(WakeCapture *w, gboolean enabled)
{
    if (enabled && !w->session && wake_capture_available()) listen_for_lock(w);
    wake_listener_enabled(w->listener, enabled);
    if (!enabled) {
        wake_listener_locked(w->listener, TRUE);
        g_clear_object(&w->session);
    }
}

void wake_capture_target(WakeCapture *w, gconstpointer context, guint64 owner, guint64 generation)
{
    if (w) wake_listener_target(w->listener, context, owner, generation);
}

void wake_capture_free(WakeCapture *w)
{
    if (!w) return;
    wake_listener_free(w->listener);
    g_clear_object(&w->session);
    g_free(w);
}

gboolean wake_capture_available(void)
{
#ifdef METIQ_WAKE_PACKAGE
    return g_file_test(METIQ_WAKE_PACKAGE "/libmetiq-wake.so", G_FILE_TEST_IS_REGULAR) && talk_audio_available();
#else
    return FALSE;
#endif
}
