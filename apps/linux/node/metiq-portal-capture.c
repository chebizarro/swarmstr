#include "metiq-portal-capture.h"
#include "metiq-portal-private.h"

#define CAMERA "org.freedesktop.portal.Camera"
#define SCREENCAST "org.freedesktop.portal.ScreenCast"
#define SESSION "org.freedesktop.portal.Session"

typedef struct {
    GDBusConnection *bus;
    const gchar *owner, *sender, *interface;
    GMainContext *context;
    GCancellable *cancel;
    gchar *session;
    guint session_sub;
} Portal;

static GVariant *property(Portal *p, const gchar *name, GError **error)
{
    g_autoptr(GVariant) reply = g_dbus_connection_call_sync(p->bus, p->owner, DESKTOP,
        "org.freedesktop.DBus.Properties", "Get", g_variant_new("(ss)", p->interface, name),
        G_VARIANT_TYPE("(v)"), G_DBUS_CALL_FLAGS_NONE, 5000, p->cancel, error);
    GVariant *value = NULL;
    if (reply) g_variant_get(reply, "(v)", &value);
    return value;
}

static gboolean portal_available(Portal *p, guint32 *types, GError **error)
{
    gboolean screen = !g_strcmp0(p->interface, SCREENCAST);
    g_autoptr(GVariant) version = property(p, "version", error);
    if (!version) return FALSE;
    if (g_variant_is_of_type(version, G_VARIANT_TYPE_UINT32) && g_variant_get_uint32(version) >= 1) {
        g_autoptr(GVariant) sources = property(p, screen ? "AvailableSourceTypes" : "IsCameraPresent", error);
        if (!sources) return FALSE;
        if (screen && g_variant_is_of_type(sources, G_VARIANT_TYPE_UINT32)) {
            *types = g_variant_get_uint32(sources) & 3u; /* monitor/window, not virtual */
            if (*types) return TRUE;
        }
        if (!screen && g_variant_is_of_type(sources, G_VARIANT_TYPE_BOOLEAN) &&
            g_variant_get_boolean(sources)) return TRUE;
    }
    g_set_error_literal(error, G_IO_ERROR, G_IO_ERROR_NOT_SUPPORTED, "portal capture source unavailable");
    return FALSE;
}

static gchar *token_new(void)
{
    gchar *token = g_uuid_string_random();
    return g_strdelimit(token, "-", '_');
}

static void response_signal(GDBusConnection *bus, const gchar *sender, const gchar *path,
    const gchar *interface, const gchar *signal, GVariant *params, gpointer data)
{
    (void)bus; (void)sender; (void)path; (void)interface; (void)signal;
    GVariant **response = data;
    if (!*response && g_variant_is_of_type(params, G_VARIANT_TYPE("(ua{sv})")))
        *response = g_variant_ref(params);
}

static void close_portal(Portal *p, const gchar *path, const gchar *interface)
{
    g_dbus_connection_call(p->bus, p->owner, path, interface, "Close", NULL, NULL,
        G_DBUS_CALL_FLAGS_NONE, 5000, NULL, NULL, NULL);
}

static gboolean wake_cancel(GCancellable *cancel, gpointer data)
{
    (void)cancel; (void)data;
    return G_SOURCE_REMOVE;
}

static GVariant *request(Portal *p, const gchar *method, GVariantBuilder *options, GError **error)
{
    g_autofree gchar *token = token_new();
    g_autofree gchar *path = g_strdup_printf(DESKTOP "/request/%s/%s", p->sender, token);
    g_variant_builder_add(options, "{sv}", "handle_token", g_variant_new_string(token));
    GVariant *params;
    if (!strcmp(method, "SelectSources")) params = g_variant_new("(oa{sv})", p->session, options);
    else if (!strcmp(method, "Start")) params = g_variant_new("(osa{sv})", p->session, "", options);
    else params = g_variant_new("(a{sv})", options);

    g_autoptr(GVariant) response = NULL;
    guint sub = g_dbus_connection_signal_subscribe(p->bus, p->owner, REQUEST, "Response", path, NULL,
        G_DBUS_SIGNAL_FLAGS_NONE, response_signal, &response, NULL);
    g_autoptr(GSource) wake = g_cancellable_source_new(p->cancel);
    g_source_set_callback(wake, G_SOURCE_FUNC(wake_cancel), NULL, NULL);
    g_source_attach(wake, p->context);
    g_autoptr(GVariant) handle = g_dbus_connection_call_sync(p->bus, p->owner, DESKTOP, p->interface,
        method, params, G_VARIANT_TYPE("(o)"), G_DBUS_CALL_FLAGS_NONE, 5000, p->cancel, error);
    const gchar *actual = NULL;
    if (handle) {
        g_variant_get(handle, "(&o)", &actual);
        if (!strcmp(actual, path)) {
            while (!response && !g_cancellable_is_cancelled(p->cancel))
                g_main_context_iteration(p->context, TRUE);
            g_cancellable_set_error_if_cancelled(p->cancel, error);
        } else {
            g_set_error_literal(error, G_IO_ERROR, G_IO_ERROR_INVALID_DATA, "unexpected portal request path");
        }
    }
    g_source_destroy(wake);
    g_dbus_connection_signal_unsubscribe(p->bus, sub);
    if (!response) close_portal(p, actual ? actual : path, REQUEST);
    if (!response || g_cancellable_is_cancelled(p->cancel)) return NULL;

    guint32 status;
    g_autoptr(GVariant) results = NULL;
    g_variant_get(response, "(u@a{sv})", &status, &results);
    if (status) {
        g_set_error(error, G_IO_ERROR, G_IO_ERROR_PERMISSION_DENIED, "%s was not granted (portal status %u)", method, status);
        return NULL;
    }
    return g_steal_pointer(&results);
}

static void session_closed(GDBusConnection *bus, const gchar *sender, const gchar *path,
    const gchar *interface, const gchar *signal, GVariant *params, gpointer cancel)
{
    (void)bus; (void)sender; (void)path; (void)interface; (void)signal; (void)params;
    g_cancellable_cancel(cancel);
}

static void owner_vanished(GDBusConnection *bus, const gchar *name, gpointer cancel)
{
    (void)bus; (void)name;
    g_cancellable_cancel(cancel);
}

static gboolean select_stream(Portal *p, guint32 types, guint32 *node, guint64 *serial, GError **error)
{
    g_autofree gchar *token = token_new();
    p->session = g_strdup_printf(DESKTOP "/session/%s/%s", p->sender, token);
    p->session_sub = g_dbus_connection_signal_subscribe(p->bus, p->owner, SESSION, "Closed",
        p->session, NULL, G_DBUS_SIGNAL_FLAGS_NONE, session_closed, p->cancel, NULL);

    GVariantBuilder options;
    g_variant_builder_init(&options, G_VARIANT_TYPE_VARDICT);
    g_variant_builder_add(&options, "{sv}", "session_handle_token", g_variant_new_string(token));
    g_autoptr(GVariant) created = request(p, "CreateSession", &options, error);
    if (!created) return FALSE;
    const gchar *actual = NULL;
    if ((!g_variant_lookup(created, "session_handle", "&s", &actual) &&
         !g_variant_lookup(created, "session_handle", "&o", &actual)) || strcmp(actual, p->session)) {
        g_set_error_literal(error, G_IO_ERROR, G_IO_ERROR_INVALID_DATA, "unexpected ScreenCast session handle");
        return FALSE;
    }
    g_variant_builder_init(&options, G_VARIANT_TYPE_VARDICT);
    g_variant_builder_add(&options, "{sv}", "types", g_variant_new_uint32(types));
    g_variant_builder_add(&options, "{sv}", "multiple", g_variant_new_boolean(FALSE));
    g_autoptr(GVariant) selected = request(p, "SelectSources", &options, error);
    if (!selected) return FALSE;
    g_variant_builder_init(&options, G_VARIANT_TYPE_VARDICT);
    g_autoptr(GVariant) started = request(p, "Start", &options, error);
    if (!started) return FALSE;
    g_autoptr(GVariant) streams = g_variant_lookup_value(started, "streams", G_VARIANT_TYPE("a(ua{sv})"));
    if (!streams || g_variant_n_children(streams) != 1) {
        g_set_error_literal(error, G_IO_ERROR, G_IO_ERROR_INVALID_DATA, "expected one ScreenCast stream");
        return FALSE;
    }
    g_autoptr(GVariant) props = NULL;
    g_variant_get_child(streams, 0, "(u@a{sv})", node, &props);
    g_variant_lookup(props, "pipewire-serial", "t", serial);
    if (*node == G_MAXUINT32) {
        g_set_error_literal(error, G_IO_ERROR, G_IO_ERROR_INVALID_DATA, "invalid ScreenCast node ID");
        return FALSE;
    }
    return TRUE;
}

static GdkPixbuf *portal_frame(Portal *p, gboolean screen, MetiqPortalFrame frame, GError **error)
{
    guint32 types = 0, node = G_MAXUINT32;
    guint64 serial = 0;
    if (!portal_available(p, &types, error)) return NULL;
    if (screen) {
        if (!select_stream(p, types, &node, &serial, error)) return NULL;
    } else {
        GVariantBuilder options;
        g_variant_builder_init(&options, G_VARIANT_TYPE_VARDICT);
        g_autoptr(GVariant) granted = request(p, "AccessCamera", &options, error);
        if (!granted) return NULL;
    }
    GVariantBuilder empty;
    g_variant_builder_init(&empty, G_VARIANT_TYPE_VARDICT);
    g_autoptr(GUnixFDList) fds = NULL;
    g_autoptr(GVariant) reply = g_dbus_connection_call_with_unix_fd_list_sync(p->bus, p->owner, DESKTOP,
        p->interface, "OpenPipeWireRemote", screen ? g_variant_new("(oa{sv})", p->session, &empty)
        : g_variant_new("(a{sv})", &empty), G_VARIANT_TYPE("(h)"), G_DBUS_CALL_FLAGS_NONE, 5000,
        NULL, &fds, p->cancel, error);
    if (!reply) return NULL;
    gint index;
    g_variant_get(reply, "(h)", &index);
    if (!fds || index < 0 || index >= g_unix_fd_list_get_length(fds)) {
        g_set_error_literal(error, G_IO_ERROR, G_IO_ERROR_INVALID_DATA, "missing portal PipeWire fd");
        return NULL;
    }
    int fd = g_unix_fd_list_get(fds, index, error);
    return fd >= 0 ? frame(fd, node, serial, p->context, p->cancel, error) : NULL;
}

static void forward_cancel(GCancellable *source, gpointer cancel)
{
    (void)source;
    g_cancellable_cancel(cancel);
}

gchar *metiq_portal_capture_still(gboolean screen, const json_t *args, const gchar *staging,
    GCancellable *cancel, MetiqPortalFrame frame, GError **error)
{
    if (json_object_size(args)) {
        g_set_error_literal(error, G_IO_ERROR, G_IO_ERROR_INVALID_ARGUMENT, "capture accepts no arguments");
        return NULL;
    }
    g_autoptr(GDBusConnection) bus = g_bus_get_sync(G_BUS_TYPE_SESSION, cancel, error);
    if (!bus) return NULL;
    g_autofree gchar *owner = metiq_portal_owner(bus, cancel, error);
    if (!owner) return NULL;
    g_autofree gchar *sender = g_strdup(g_dbus_connection_get_unique_name(bus) + 1);
    g_strdelimit(sender, ".", '_');
    g_autoptr(GMainContext) context = g_main_context_new();
    g_autoptr(GCancellable) local = g_cancellable_new();
    gulong connection = g_cancellable_connect(cancel, G_CALLBACK(forward_cancel), local, NULL);
    Portal p = {bus, owner, sender, screen ? SCREENCAST : CAMERA, context, local, NULL, 0};

    g_main_context_push_thread_default(context);
    guint watch = g_bus_watch_name_on_connection(bus, owner, G_BUS_NAME_WATCHER_FLAGS_NONE,
        NULL, owner_vanished, g_object_ref(local), g_object_unref);
    g_autoptr(GdkPixbuf) pixbuf = portal_frame(&p, screen, frame, error);
    if (p.session) {
        g_dbus_connection_signal_unsubscribe(bus, p.session_sub);
        close_portal(&p, p.session, SESSION);
        g_free(p.session);
    }
    g_bus_unwatch_name(watch);
    g_main_context_pop_thread_default(context);
    g_cancellable_disconnect(cancel, connection);
    return pixbuf ? metiq_portal_stage_jpeg(pixbuf, staging, cancel, error) : NULL;
}

static gchar *camera_capture(const json_t *args, const gchar *staging, GCancellable *cancel,
    gpointer data, GError **error)
{
    (void)data;
    return metiq_portal_capture_still(FALSE, args, staging, cancel, metiq_pipewire_frame, error);
}

static gchar *screen_capture(const json_t *args, const gchar *staging, GCancellable *cancel,
    gpointer data, GError **error)
{
    (void)data;
    return metiq_portal_capture_still(TRUE, args, staging, cancel, metiq_pipewire_frame, error);
}

static gboolean adapter_init(gboolean screen, MetiqNodeAdapter *adapter, GCancellable *cancel, GError **error)
{
    g_return_val_if_fail(adapter, FALSE);
    *adapter = (MetiqNodeAdapter){0};
    g_autoptr(GDBusConnection) bus = g_bus_get_sync(G_BUS_TYPE_SESSION, cancel, error);
    if (!bus) return FALSE;
    g_autofree gchar *owner = metiq_portal_owner(bus, cancel, error);
    if (!owner) return FALSE;
    Portal p = {.bus = bus, .owner = owner, .interface = screen ? SCREENCAST : CAMERA, .cancel = cancel};
    guint32 types = 0;
    if (!portal_available(&p, &types, error) || !metiq_pipewire_available(cancel, error)) return FALSE;
    *adapter = screen ? (MetiqNodeAdapter){"screen", "screen.capture", screen_capture}
                      : (MetiqNodeAdapter){"camera", "camera.snap", camera_capture};
    return TRUE;
}

gboolean metiq_node_portal_camera_adapter(MetiqNodeAdapter *adapter, GCancellable *cancel, GError **error)
{
    return adapter_init(FALSE, adapter, cancel, error);
}

gboolean metiq_node_portal_screencast_adapter(MetiqNodeAdapter *adapter, GCancellable *cancel, GError **error)
{
    return adapter_init(TRUE, adapter, cancel, error);
}
