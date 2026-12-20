#include "metiq-portal-private.h"

#define SCREENSHOT "org.freedesktop.portal.Screenshot"

gchar *metiq_portal_owner(GDBusConnection *bus, GCancellable *cancel, GError **error)
{
    g_autoptr(GError) lookup_error = NULL;
    g_autoptr(GVariant) owner_reply = g_dbus_connection_call_sync(bus, "org.freedesktop.DBus",
        "/org/freedesktop/DBus", "org.freedesktop.DBus", "GetNameOwner",
        g_variant_new("(s)", PORTAL), G_VARIANT_TYPE("(s)"), G_DBUS_CALL_FLAGS_NONE, 5000, cancel, &lookup_error);
    if (!owner_reply) {
        if (!g_error_matches(lookup_error, G_DBUS_ERROR, G_DBUS_ERROR_NAME_HAS_NO_OWNER)) {
            g_propagate_error(error, g_steal_pointer(&lookup_error));
            return NULL;
        }
        g_autoptr(GVariant) started = g_dbus_connection_call_sync(bus, "org.freedesktop.DBus",
            "/org/freedesktop/DBus", "org.freedesktop.DBus", "StartServiceByName",
            g_variant_new("(su)", PORTAL, 0u), G_VARIANT_TYPE("(u)"), G_DBUS_CALL_FLAGS_NONE, 5000, cancel, error);
        if (!started) return NULL;
        owner_reply = g_dbus_connection_call_sync(bus, "org.freedesktop.DBus",
            "/org/freedesktop/DBus", "org.freedesktop.DBus", "GetNameOwner",
            g_variant_new("(s)", PORTAL), G_VARIANT_TYPE("(s)"), G_DBUS_CALL_FLAGS_NONE, 5000, cancel, error);
        if (!owner_reply) return NULL;
    }
    const gchar *owner;
    g_variant_get(owner_reply, "(&s)", &owner);
    return g_strdup(owner);
}

static gchar *screenshot_owner(GDBusConnection *bus, GCancellable *cancel, GError **error)
{
    g_autofree gchar *owner = metiq_portal_owner(bus, cancel, error);
    if (!owner) return NULL;
    g_autoptr(GVariant) reply = g_dbus_connection_call_sync(bus, owner, DESKTOP,
        "org.freedesktop.DBus.Properties", "Get", g_variant_new("(ss)", SCREENSHOT, "version"),
        G_VARIANT_TYPE("(v)"), G_DBUS_CALL_FLAGS_NONE, 5000, cancel, error);
    if (!reply) return NULL;
    g_autoptr(GVariant) version = NULL;
    g_variant_get(reply, "(v)", &version);
    if (!g_variant_is_of_type(version, G_VARIANT_TYPE_UINT32) || g_variant_get_uint32(version) < 2) {
        g_set_error_literal(error, G_IO_ERROR, G_IO_ERROR_NOT_SUPPORTED, "interactive Screenshot portal unavailable");
        return NULL;
    }
    return g_steal_pointer(&owner);
}

static void screenshot_response(GDBusConnection *bus, const gchar *sender, const gchar *path,
    const gchar *interface, const gchar *signal, GVariant *params, gpointer data)
{
    (void)bus; (void)sender; (void)path; (void)interface; (void)signal;
    GVariant **response = data;
    if (!*response && g_variant_is_of_type(params, G_VARIANT_TYPE("(ua{sv})")))
        *response = g_variant_ref(params);
}

static gboolean capture_cancelled(GCancellable *cancel, gpointer data)
{
    (void)cancel; (void)data;
    return G_SOURCE_REMOVE;
}

static gchar *capture(const json_t *args, const gchar *staging, GCancellable *cancel,
    gpointer data, GError **error)
{
    (void)data;
    if (json_object_size(args)) {
        g_set_error_literal(error, G_IO_ERROR, G_IO_ERROR_INVALID_ARGUMENT, "screen.capture accepts no arguments");
        return NULL;
    }
    g_autoptr(GDBusConnection) bus = g_bus_get_sync(G_BUS_TYPE_SESSION, cancel, error);
    if (!bus) return NULL;
    g_autofree gchar *owner = screenshot_owner(bus, cancel, error);
    if (!owner) return NULL;
    g_autofree gchar *sender = g_strdup(g_dbus_connection_get_unique_name(bus) + 1);
    g_strdelimit(sender, ".", '_');
    g_autofree gchar *token = g_uuid_string_random();
    g_strdelimit(token, "-", '_');
    g_autofree gchar *path = g_strdup_printf(DESKTOP "/request/%s/%s", sender, token);

    g_autoptr(GMainContext) context = g_main_context_new();
    g_main_context_push_thread_default(context);
    g_autoptr(GVariant) response = NULL;
    guint sub = g_dbus_connection_signal_subscribe(bus, owner, REQUEST, "Response", path, NULL,
        G_DBUS_SIGNAL_FLAGS_NONE, screenshot_response, &response, NULL);
    g_autoptr(GSource) cancelled = g_cancellable_source_new(cancel);
    g_source_set_callback(cancelled, G_SOURCE_FUNC(capture_cancelled), NULL, NULL);
    g_source_attach(cancelled, context);
    GVariantBuilder options;
    g_variant_builder_init(&options, G_VARIANT_TYPE_VARDICT);
    g_variant_builder_add(&options, "{sv}", "handle_token", g_variant_new_string(token));
    g_variant_builder_add(&options, "{sv}", "interactive", g_variant_new_boolean(TRUE));
    g_autoptr(GVariant) handle = g_dbus_connection_call_sync(bus, owner, DESKTOP, SCREENSHOT, "Screenshot",
        g_variant_new("(sa{sv})", "", &options), G_VARIANT_TYPE("(o)"), G_DBUS_CALL_FLAGS_NONE, 5000, cancel, error);
    const gchar *actual = NULL;
    if (handle) g_variant_get(handle, "(&o)", &actual);
    if (actual && !g_strcmp0(actual, path)) {
        while (!response && !g_cancellable_is_cancelled(cancel))
            g_main_context_iteration(context, TRUE);
    } else if (actual) {
        g_set_error_literal(error, G_IO_ERROR, G_IO_ERROR_NOT_SUPPORTED, "unexpected portal request path");
    }
    g_source_destroy(cancelled);
    g_dbus_connection_signal_unsubscribe(bus, sub);
    g_main_context_pop_thread_default(context);
    if (!response) {
        g_dbus_connection_call(bus, owner, actual ? actual : path, REQUEST, "Close", NULL, NULL,
            G_DBUS_CALL_FLAGS_NONE, 5000, NULL, NULL, NULL);
        if (handle && !g_strcmp0(actual, path)) g_cancellable_set_error_if_cancelled(cancel, error);
        return NULL;
    }
    if (g_cancellable_set_error_if_cancelled(cancel, error)) return NULL;
    guint32 status;
    g_autoptr(GVariant) results = NULL;
    g_variant_get(response, "(u@a{sv})", &status, &results);
    const gchar *uri;
    if (status || !g_variant_lookup(results, "uri", "&s", &uri) || !g_str_has_prefix(uri, "file://")) {
        g_set_error_literal(error, G_IO_ERROR, G_IO_ERROR_PERMISSION_DENIED, "portal did not grant a screenshot");
        return NULL;
    }
    g_autoptr(GFile) file = g_file_new_for_uri(uri);
    if (!g_file_is_native(file)) {
        g_set_error_literal(error, G_IO_ERROR, G_IO_ERROR_INVALID_DATA, "portal screenshot is not local");
        return NULL;
    }
    g_autoptr(GFileInputStream) input = g_file_read(file, cancel, error);
    if (!input) return NULL;
    g_autoptr(GdkPixbuf) pixbuf = gdk_pixbuf_new_from_stream_at_scale(G_INPUT_STREAM(input), 1280, 1280, TRUE, cancel, error);
    if (!pixbuf) return NULL;
    return metiq_portal_stage_jpeg(pixbuf, staging, cancel, error);
}

gchar *metiq_portal_stage_jpeg(GdkPixbuf *pixbuf, const gchar *staging, GCancellable *cancel, GError **error)
{
    for (guint i = 0; i < 3; i++) {
        const gchar *quality[] = {"80", "55", "30"};
        g_autofree gchar *encoded = NULL;
        gsize size;
        if (g_cancellable_set_error_if_cancelled(cancel, error) ||
            !gdk_pixbuf_save_to_buffer(pixbuf, &encoded, &size, "jpeg", error, "quality", quality[i], NULL)) return NULL;
        if (size && size <= (512u << 10)) {
            if (g_cancellable_set_error_if_cancelled(cancel, error)) return NULL;
            return g_file_set_contents(staging, encoded, (gssize)size, error) ? g_strdup("image/jpeg") : NULL;
        }
    }
    g_set_error_literal(error, G_IO_ERROR, G_IO_ERROR_NO_SPACE, "capture exceeds artifact size");
    return NULL;
}

gboolean metiq_node_portal_screenshot_adapter(MetiqNodeAdapter *adapter, GCancellable *cancel, GError **error)
{
    g_return_val_if_fail(adapter, FALSE);
    *adapter = (MetiqNodeAdapter){0};
    g_autoptr(GDBusConnection) bus = g_bus_get_sync(G_BUS_TYPE_SESSION, cancel, error);
    if (!bus) return FALSE;
    g_autofree gchar *owner = screenshot_owner(bus, cancel, error);
    if (!owner) return FALSE;
    *adapter = (MetiqNodeAdapter){"screen", "screen.capture", capture};
    return TRUE;
}
