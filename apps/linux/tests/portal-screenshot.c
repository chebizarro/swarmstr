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

static PrivateBus dbus;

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
    if (!dbus.daemon) { g_test_skip("dbus-daemon unavailable"); return; }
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
    g_assert_cmpuint(fixture.requests, ==, 2);
    g_assert_cmpint(g_remove(input), ==, 0);
    g_assert_cmpint(g_remove(staging), ==, 0);
    g_assert_cmpint(g_rmdir(dir), ==, 0);
}

#ifdef HAVE_PIPEWIRE
#include "metiq-portal-private.h"
#include <unistd.h>

#define CAMERA "org.freedesktop.portal.Camera"
#define SCREENCAST "org.freedesktop.portal.ScreenCast"
#define SESSION "org.freedesktop.portal.Session"
#define IN(t) "<arg type='" t "' direction='in'/>"
#define OUT(t) "<arg type='" t "' direction='out'/>"
#define PROP(n,t) "<property name='" n "' type='" t "' access='read'/>"

typedef enum { APPROVE, DENY, CANCEL } Outcome;
typedef struct {
    gboolean screen, done;
    Outcome outcome;
    guint step, request_close, session_close;
    guint request_id, session_id;
    gchar *session, *request;
    const gchar *staging;
    GCancellable *cancel;
    GMainLoop *loop;
    GDBusNodeInfo *schema;
} StillFixture;

static void still_maybe_done(StillFixture *f)
{
    if (f->done && f->request_close == (f->outcome == CANCEL) &&
        f->session_close == (guint)f->screen) g_main_loop_quit(f->loop);
}

static void still_method(GDBusConnection *, const gchar *, const gchar *, const gchar *,
    const gchar *, GVariant *, GDBusMethodInvocation *, gpointer);

static GVariant *still_property(GDBusConnection *bus, const gchar *sender, const gchar *path,
    const gchar *interface, const gchar *property, GError **error, gpointer data)
{
    (void)bus; (void)sender; (void)path; (void)interface; (void)error; (void)data;
    if (!strcmp(property, "IsCameraPresent")) return g_variant_new_boolean(TRUE);
    if (!strcmp(property, "AvailableSourceTypes")) return g_variant_new_uint32(5);
    return g_variant_new_uint32(1);
}

static const GDBusInterfaceVTable still_vtable = {.method_call = still_method, .get_property = still_property};

static void still_method(GDBusConnection *bus, const gchar *sender, const gchar *path,
    const gchar *interface, const gchar *method, GVariant *params, GDBusMethodInvocation *inv, gpointer data)
{
    StillFixture *f = data;
    g_autoptr(GError) error = NULL;
    if (!strcmp(method, "Close")) {
        if (!strcmp(interface, REQUEST)) {
            g_assert_cmpstr(path, ==, f->request);
            g_assert_cmpuint(++f->request_close, ==, 1);
        } else {
            g_assert_cmpstr(path, ==, f->session);
            g_assert_cmpuint(++f->session_close, ==, 1);
        }
        g_dbus_method_invocation_return_value(inv, NULL);
        still_maybe_done(f);
        return;
    }
    const gchar *screen_steps[] = {"CreateSession", "SelectSources", "Start", "OpenPipeWireRemote"};
    const gchar *camera_steps[] = {"AccessCamera", "OpenPipeWireRemote"};
    g_assert_cmpuint(f->step, <, f->screen ? 4 : 2);
    g_assert_cmpstr(method, ==, f->screen ? screen_steps[f->step] : camera_steps[f->step]);
    guint step = f->step++;
    if (f->screen && step > 0) {
        const gchar *session;
        g_variant_get_child(params, 0, "&o", &session);
        g_assert_cmpstr(session, ==, f->session);
    }
    if (!strcmp(method, "OpenPipeWireRemote")) {
        g_assert_cmpint(f->outcome, ==, APPROVE);
        int pipefd[2];
        g_assert_cmpint(pipe(pipefd), ==, 0);
        g_assert_cmpint(write(pipefd[1], "F", 1), ==, 1);
        close(pipefd[1]);
        g_autoptr(GUnixFDList) fds = g_unix_fd_list_new();
        gint index = g_unix_fd_list_append(fds, pipefd[0], &error);
        close(pipefd[0]);
        g_assert_no_error(error);
        g_dbus_method_invocation_return_value_with_unix_fd_list(inv, g_variant_new("(h)", index), fds);
        return;
    }
    g_autoptr(GVariant) opts = g_variant_get_child_value(params, g_variant_n_children(params) - 1);
    g_autofree gchar *normalized = g_strdup(sender + 1);
    g_strdelimit(normalized, ".", '_');
    const gchar *token;
    g_assert_true(g_variant_lookup(opts, "handle_token", "&s", &token));
    g_autofree gchar *request = g_strdup_printf(DESKTOP "/request/%s/%s", normalized, token);
    gboolean prompt = !f->screen || step == 2;
    if (prompt && f->outcome == CANCEL) {
        f->request = g_strdup(request);
        f->request_id = g_dbus_connection_register_object(bus, request, f->schema->interfaces[2],
            &still_vtable, f, NULL, &error);
        g_assert_no_error(error);
        /* Leave the request pending until the worker closes it. */
        g_dbus_method_invocation_return_value(inv, g_variant_new("(o)", request));
        g_cancellable_cancel(f->cancel);
        return;
    }

    GVariantBuilder result;
    g_variant_builder_init(&result, G_VARIANT_TYPE_VARDICT);
    if (f->screen && step == 0) {
        g_assert_true(g_variant_lookup(opts, "session_handle_token", "&s", &token));
        f->session = g_strdup_printf(DESKTOP "/session/%s/%s", normalized, token);
        f->session_id = g_dbus_connection_register_object(bus, f->session, f->schema->interfaces[3],
            &still_vtable, f, NULL, &error);
        g_assert_no_error(error);
        g_variant_builder_add(&result, "{sv}", "session_handle", g_variant_new_string(f->session));
    } else if (f->screen && step == 1) {
        guint32 types;
        gboolean multiple;
        g_assert_true(g_variant_lookup(opts, "types", "u", &types));
        g_assert_cmpuint(types, ==, 1);
        g_assert_true(g_variant_lookup(opts, "multiple", "b", &multiple));
        g_assert_false(multiple);
    } else if (f->screen && f->outcome == APPROVE) {
        GVariantBuilder streams, props;
        g_variant_builder_init(&streams, G_VARIANT_TYPE("a(ua{sv})"));
        g_variant_builder_init(&props, G_VARIANT_TYPE_VARDICT);
        g_variant_builder_add(&props, "{sv}", "pipewire-serial", g_variant_new_uint64(123));
        g_variant_builder_add(&streams, "(ua{sv})", 42u, &props);
        g_variant_builder_add(&result, "{sv}", "streams", g_variant_builder_end(&streams));
    }
    g_assert_true(g_dbus_connection_emit_signal(bus, sender, request, REQUEST, "Response",
        g_variant_new("(ua{sv})", prompt && f->outcome == DENY ? 1u : 0u, &result), &error));
    g_dbus_method_invocation_return_value(inv, g_variant_new("(o)", request));
}

static GdkPixbuf *fixture_image(int fd)
{
    char marker;
    g_assert_cmpint(read(fd, &marker, 1), ==, 1);
    g_assert_cmpint(marker, ==, 'F');
    close(fd);
    GdkPixbuf *image = gdk_pixbuf_new(GDK_COLORSPACE_RGB, FALSE, 8, 2, 2);
    gdk_pixbuf_fill(image, 0xff0000ff);
    return image;
}

static GdkPixbuf *fake_screen(int fd, guint32 node, guint64 serial, GMainContext *context,
    GCancellable *cancel, GError **error)
{
    (void)context; (void)cancel; (void)error;
    g_assert_cmpuint(node, ==, 42);
    g_assert_cmpuint(serial, ==, 123);
    return fixture_image(fd);
}

static GdkPixbuf *fake_camera(int fd, guint32 node, guint64 serial, GMainContext *context,
    GCancellable *cancel, GError **error)
{
    (void)context; (void)cancel; (void)error;
    g_assert_cmpuint(node, ==, G_MAXUINT32);
    g_assert_cmpuint(serial, ==, 0);
    return fixture_image(fd);
}

static void still_invoke(GTask *task, gpointer source, gpointer data, GCancellable *unused)
{
    (void)source; (void)unused;
    const StillFixture *f = data;
    g_autoptr(GError) error = NULL;
    json_t *args = json_object();
    g_autofree gchar *mime = metiq_portal_capture_still(f->screen, args, f->staging, f->cancel,
        f->screen ? fake_screen : fake_camera, &error);
    json_decref(args);
    if (f->outcome == APPROVE) {
        g_assert_no_error(error);
        g_assert_cmpstr(mime, ==, "image/jpeg");
        g_autoptr(GdkPixbuf) image = gdk_pixbuf_new_from_file(f->staging, &error);
        g_assert_no_error(error);
        g_assert_cmpint(gdk_pixbuf_get_width(image), ==, 2);
        GStatBuf info;
        g_assert_cmpint(g_stat(f->staging, &info), ==, 0);
        g_assert_cmpint(info.st_size, <=, 512u << 10);
    } else {
        int code = f->outcome == DENY ? G_IO_ERROR_PERMISSION_DENIED : G_IO_ERROR_CANCELLED;
        g_assert_error(error, G_IO_ERROR, code);
        g_assert_null(mime);
        g_assert_false(g_file_test(f->staging, G_FILE_TEST_EXISTS));
    }
    g_task_return_boolean(task, TRUE);
}

static void still_finished(GObject *object, GAsyncResult *result, gpointer data)
{
    (void)object;
    StillFixture *f = data;
    g_assert_true(g_task_propagate_boolean(G_TASK(result), NULL));
    f->done = TRUE;
    still_maybe_done(f);
}

static void portal_still(gconstpointer data)
{
    guint test = GPOINTER_TO_UINT(data);
    if (!dbus.daemon) { g_test_skip("dbus-daemon unavailable"); return; }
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
    g_autoptr(GDBusNodeInfo) schema = g_dbus_node_info_new_for_xml(
        "<node><interface name='" CAMERA "'>" PROP("version","u") PROP("IsCameraPresent","b")
        "<method name='AccessCamera'>" IN("a{sv}") OUT("o") "</method>"
        "<method name='OpenPipeWireRemote'>" IN("a{sv}") OUT("h") "</method></interface>"
        "<interface name='" SCREENCAST "'>" PROP("version","u") PROP("AvailableSourceTypes","u")
        "<method name='CreateSession'>" IN("a{sv}") OUT("o") "</method>"
        "<method name='SelectSources'>" IN("o") IN("a{sv}") OUT("o") "</method>"
        "<method name='Start'>" IN("o") IN("s") IN("a{sv}") OUT("o") "</method>"
        "<method name='OpenPipeWireRemote'>" IN("o") IN("a{sv}") OUT("h") "</method></interface>"
        "<interface name='" REQUEST "'><method name='Close'/></interface>"
        "<interface name='" SESSION "'><method name='Close'/></interface></node>", &error);
    g_assert_no_error(error);
    g_autofree gchar *staging = g_build_filename(dbus.dir, "still-staging", NULL);
    g_autoptr(GCancellable) cancel = g_cancellable_new();
    g_autoptr(GMainLoop) loop = g_main_loop_new(NULL, FALSE);
    StillFixture fixture = {.screen = test >= 3, .outcome = test % 3,
        .staging = staging, .cancel = cancel, .loop = loop, .schema = schema};
    guint id = g_dbus_connection_register_object(service, DESKTOP, schema->interfaces[fixture.screen],
        &still_vtable, &fixture, NULL, &error);
    g_assert_no_error(error);
    g_autoptr(GTask) task = g_task_new(NULL, NULL, still_finished, &fixture);
    g_task_set_task_data(task, &fixture, NULL);
    g_task_run_in_thread(task, still_invoke);
    g_main_loop_run(loop);
    g_dbus_connection_unregister_object(service, id);
    if (fixture.request_id) g_dbus_connection_unregister_object(service, fixture.request_id);
    if (fixture.session_id) g_dbus_connection_unregister_object(service, fixture.session_id);
    if (fixture.outcome == APPROVE) g_assert_cmpint(g_remove(staging), ==, 0);
    g_free(fixture.request);
    g_free(fixture.session);
    g_assert_true(g_dbus_connection_close_sync(service, NULL, &error));
}
#endif

int main(int argc, char **argv)
{
    g_test_init(&argc, &argv, NULL);
    g_autofree gchar *daemon = g_find_program_in_path("dbus-daemon");
    g_autoptr(GDBusConnection) client = NULL;
    if (daemon) {
        private_bus_up(&dbus, daemon);
        g_autoptr(GError) error = NULL;
        client = g_bus_get_sync(G_BUS_TYPE_SESSION, NULL, &error);
        g_assert_no_error(error);
        g_dbus_connection_set_exit_on_close(client, FALSE);
    }
    g_test_add_func("/portal/interactive-screenshot", interactive_screenshot);
#ifdef HAVE_PIPEWIRE
    const gchar *camera[] = {"/portal/camera/approve", "/portal/camera/deny", "/portal/camera/cancel"};
    const gchar *screen[] = {"/portal/screencast/approve", "/portal/screencast/deny", "/portal/screencast/cancel"};
    for (guint i = 0; i < G_N_ELEMENTS(camera); i++) {
        g_test_add_data_func(camera[i], GUINT_TO_POINTER(i), portal_still);
        g_test_add_data_func(screen[i], GUINT_TO_POINTER(i + 3), portal_still);
    }
#endif
    int result = g_test_run();
    if (dbus.daemon) private_bus_down(&dbus);
    return result;
}
