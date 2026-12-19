#include <signal.h>
#include "metiq-node.h"
#include <glib/gstdio.h>

#define PORTAL "org.freedesktop.portal.Desktop"
#define DESKTOP "/org/freedesktop/portal/desktop"
#define SCREENSHOT "org.freedesktop.portal.Screenshot"

typedef struct {
    gchar *uri, *staging;
    guint requests;
} Fixture;

static void screenshot(GDBusConnection *bus, const gchar *sender, const gchar *object_path,
    const gchar *interface, const gchar *method, GVariant *params, GDBusMethodInvocation *inv, gpointer data)
{
    (void)object_path; (void)interface; (void)method;
    Fixture *fixture = data;
    gboolean denied = fixture->requests++ == 0;
    const gchar *token;
    gboolean interactive = FALSE;
    g_autoptr(GVariant) options = g_variant_get_child_value(params, 1);
    g_assert_true(g_variant_lookup(options, "handle_token", "&s", &token));
    g_assert_true(g_variant_lookup(options, "interactive", "b", &interactive));
    g_assert_true(interactive);
    g_autofree gchar *normalized = g_strdup(sender + 1);
    g_strdelimit(normalized, ".", '_');
    g_autofree gchar *path = g_strdup_printf(DESKTOP "/request/%s/%s", normalized, token);
    // Respond before returning the handle to exercise subscription ordering.
    GVariantBuilder result;
    g_variant_builder_init(&result, G_VARIANT_TYPE_VARDICT);
    if (!denied) g_variant_builder_add(&result, "{sv}", "uri", g_variant_new_string(fixture->uri));
    g_autoptr(GError) error = NULL;
    g_assert_true(g_dbus_connection_emit_signal(bus, sender, path, "org.freedesktop.portal.Request", "Response",
        g_variant_new("(ua{sv})", denied ? 1u : 0u, &result), &error));
    g_dbus_method_invocation_return_value(inv, g_variant_new("(o)", path));
}

static GVariant *version(GDBusConnection *bus, const gchar *sender, const gchar *path,
    const gchar *interface, const gchar *property, GError **error, gpointer data)
{
    (void)bus; (void)sender; (void)path; (void)interface; (void)property; (void)error; (void)data;
    return g_variant_new_uint32(2);
}

static void invoke(GTask *task, gpointer source, gpointer data, GCancellable *cancel)
{
    (void)source;
    const Fixture *fixture = data;
    MetiqNodeAdapter adapter;
    g_autoptr(GError) error = NULL;
    gboolean available = metiq_node_portal_screenshot_adapter(&adapter, cancel, &error);
    g_assert_no_error(error);
    g_assert_true(available);
    g_assert_cmpstr(adapter.command, ==, "screen.capture");
    json_t *args = json_object();
    g_autofree gchar *denied = adapter.capture(args, fixture->staging, cancel, NULL, &error);
    g_assert_null(denied);
    g_assert_error(error, G_IO_ERROR, G_IO_ERROR_PERMISSION_DENIED);
    g_assert_false(g_file_test(fixture->staging, G_FILE_TEST_EXISTS));
    g_clear_error(&error);
    g_autofree gchar *mime = adapter.capture(args, fixture->staging, cancel, NULL, &error);
    json_decref(args);
    g_assert_no_error(error);
    g_assert_cmpstr(mime, ==, "image/jpeg");
    g_autofree gchar *encoded = NULL;
    gsize size = 0;
    g_assert_true(g_file_get_contents(fixture->staging, &encoded, &size, &error));
    g_assert_cmpuint(size, >=, 2);
    g_assert_cmpuint(size, <=, 512u << 10);
    g_assert_cmphex((guint8)encoded[0], ==, 0xff);
    g_assert_cmphex((guint8)encoded[1], ==, 0xd8);
    g_task_return_boolean(task, TRUE);
}

static void finished(GObject *object, GAsyncResult *result, gpointer data)
{
    (void)object;
    g_assert_true(g_task_propagate_boolean(G_TASK(result), NULL));
    g_main_loop_quit(data);
}

/* GTestDBus forks a watcher copy of this binary that, on macOS, outlives the
 * test and keeps meson's stdout pipe open. Own the private bus instead. */
typedef struct {
    GSubprocess *daemon;
    gchar *dir;
    gchar *address;
} PrivateBus;

static void private_bus_up(PrivateBus *bus, const gchar *daemon)
{
    g_autoptr(GError) error = NULL;
    bus->dir = g_dir_make_tmp("portal-bus-XXXXXX", &error);
    g_assert_no_error(error);
    g_autofree gchar *config = g_build_filename(bus->dir, "bus.conf", NULL);
    /* Like GTestDBus, listen in /tmp: TMPDIR may exceed the unix socket path limit. */
    const gchar *xml = "<busconfig><type>session</type><listen>unix:tmpdir=/tmp</listen>"
        "<policy context='default'><allow send_destination='*' eavesdrop='true'/><allow eavesdrop='true'/>"
        "<allow own='*'/></policy></busconfig>";
    g_assert_true(g_file_set_contents(config, xml, -1, &error));
    g_autofree gchar *config_arg = g_strdup_printf("--config-file=%s", config);
    bus->daemon = g_subprocess_new(G_SUBPROCESS_FLAGS_STDOUT_PIPE | G_SUBPROCESS_FLAGS_STDERR_SILENCE, &error,
        daemon, config_arg, "--nofork", "--print-address=1", NULL);
    g_assert_no_error(error);
    g_autoptr(GDataInputStream) out = g_data_input_stream_new(g_subprocess_get_stdout_pipe(bus->daemon));
    bus->address = g_data_input_stream_read_line(out, NULL, NULL, &error);
    g_assert_no_error(error);
    g_assert_nonnull(bus->address);
    g_strstrip(bus->address);
    g_setenv("DBUS_SESSION_BUS_ADDRESS", bus->address, TRUE);
}

static void private_bus_down(PrivateBus *bus)
{
    g_subprocess_send_signal(bus->daemon, SIGTERM); /* lets the daemon unlink its socket */
    g_assert_true(g_subprocess_wait(bus->daemon, NULL, NULL));
    g_clear_object(&bus->daemon);
    g_unsetenv("DBUS_SESSION_BUS_ADDRESS");
    g_autoptr(GDir) entries = g_dir_open(bus->dir, 0, NULL);
    for (const gchar *name; entries && (name = g_dir_read_name(entries));) {
        g_autofree gchar *child = g_build_filename(bus->dir, name, NULL);
        g_remove(child);
    }
    g_rmdir(bus->dir);
    g_clear_pointer(&bus->dir, g_free);
    g_clear_pointer(&bus->address, g_free);
}

static void interactive_screenshot(void)
{
    g_autofree gchar *daemon = g_find_program_in_path("dbus-daemon");
    if (!daemon) { g_test_skip("dbus-daemon unavailable"); return; }
    PrivateBus dbus = {0};
    private_bus_up(&dbus, daemon);
    g_autoptr(GError) error = NULL;
    g_autoptr(GDBusConnection) service = g_dbus_connection_new_for_address_sync(dbus.address,
        G_DBUS_CONNECTION_FLAGS_AUTHENTICATION_CLIENT | G_DBUS_CONNECTION_FLAGS_MESSAGE_BUS_CONNECTION,
        NULL, NULL, &error);
    g_assert_no_error(error);
    g_autoptr(GVariant) owned = g_dbus_connection_call_sync(service, "org.freedesktop.DBus", "/org/freedesktop/DBus",
        "org.freedesktop.DBus", "RequestName", g_variant_new("(su)", PORTAL, 0u), G_VARIANT_TYPE("(u)"),
        G_DBUS_CALL_FLAGS_NONE, 2000, NULL, &error);
    g_assert_no_error(error);
    g_assert_nonnull(owned);
    g_autoptr(GDBusNodeInfo) schema = g_dbus_node_info_new_for_xml("<node><interface name='" SCREENSHOT "'>"
        "<property name='version' type='u' access='read'/><method name='Screenshot'>"
        "<arg type='s' direction='in'/><arg type='a{sv}' direction='in'/><arg type='o' direction='out'/>"
        "</method></interface></node>", &error);
    g_assert_no_error(error);
    g_autofree gchar *dir = g_dir_make_tmp("portal-screenshot-test-XXXXXX", &error);
    g_assert_no_error(error);
    g_autofree gchar *input = g_build_filename(dir, "input.png", NULL);
    g_autofree gchar *staging = g_build_filename(dir, "staging", NULL);
    gsize len;
    g_autofree guchar *png = g_base64_decode("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAIAAACQd1PeAAAADElEQVR4nGP4z8AAAAMBAQDJ/pLvAAAAAElFTkSuQmCC", &len);
    g_assert_true(g_file_set_contents(input, (const gchar *)png, (gssize)len, &error));
    g_autofree gchar *uri = g_filename_to_uri(input, NULL, &error);
    g_assert_no_error(error);
    Fixture fixture = {.uri = uri, .staging = staging};
    const GDBusInterfaceVTable vtable = {.method_call = screenshot, .get_property = version};
    guint id = g_dbus_connection_register_object(service, DESKTOP, schema->interfaces[0], &vtable, &fixture, NULL, &error);
    g_assert_no_error(error);
    g_autoptr(GCancellable) cancel = g_cancellable_new();
    g_autoptr(GMainLoop) loop = g_main_loop_new(NULL, FALSE);
    g_autoptr(GTask) task = g_task_new(NULL, cancel, finished, loop);
    g_task_set_task_data(task, &fixture, NULL);
    g_task_run_in_thread(task, invoke);
    g_main_loop_run(loop);
    g_dbus_connection_unregister_object(service, id);
    g_assert_true(g_dbus_connection_close_sync(service, NULL, &error));
    private_bus_down(&dbus);
    g_assert_cmpuint(fixture.requests, ==, 2);
    g_assert_cmpint(g_remove(input), ==, 0);
    g_assert_cmpint(g_remove(staging), ==, 0);
    g_assert_cmpint(g_rmdir(dir), ==, 0);
}

int main(int argc, char **argv)
{
    g_test_init(&argc, &argv, NULL);
    g_test_add_func("/portal/interactive-screenshot", interactive_screenshot);
    return g_test_run();
}
