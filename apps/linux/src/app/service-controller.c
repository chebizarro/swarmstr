#define _POSIX_C_SOURCE 200809L
#include "service-controller.h"
#include "helper-trust.h"
#include "helper-release-config.h"
#include <jansson.h>
#include <pwd.h>
#include <sys/stat.h>
#include <unistd.h>

struct _MetiqServiceController {
    GObject parent_instance;
    char *helper;
    char *cli_pin, *daemon_pin, *identity;
    uid_t owner;
    gint busy;
    gboolean needs_status;
};

G_DEFINE_FINAL_TYPE(MetiqServiceController, metiq_service_controller, G_TYPE_OBJECT)

static const char *const verbs[] = {"status", "install", "start", "stop", "restart", "uninstall"};
static const char *const states[] = {"not-installed", "stopped", "starting", "running", "failed", "stopping"};

static void metiq_service_controller_finalize(GObject *object)
{
    MetiqServiceController *self = METIQ_SERVICE_CONTROLLER(object);
    g_free(self->helper);
    g_free(self->cli_pin);
    g_free(self->daemon_pin);
    g_free(self->identity);
    G_OBJECT_CLASS(metiq_service_controller_parent_class)->finalize(object);
}

static void metiq_service_controller_class_init(MetiqServiceControllerClass *klass)
{
    G_OBJECT_CLASS(klass)->finalize = metiq_service_controller_finalize;
}

static void metiq_service_controller_init(MetiqServiceController *self G_GNUC_UNUSED) {}

MetiqServiceController *metiq_service_controller_new(const char *helper, uid_t owner,
    const char *cli_pin, const char *daemon_pin, const char *identity)
{
    MetiqServiceController *self = g_object_new(METIQ_TYPE_SERVICE_CONTROLLER, NULL);
    self->helper = g_strdup(helper);
    self->owner = owner;
    self->cli_pin = g_strdup(cli_pin);
    self->daemon_pin = g_strdup(daemon_pin);
    self->identity = g_strdup(identity);
    return self;
}

static char *account_home(void)
{
    char buffer[16384];
    struct passwd pw, *user;
    if (getpwuid_r(getuid(), &pw, buffer, sizeof buffer, &user) != 0 || !user ||
        !g_path_is_absolute(user->pw_dir)) return NULL;
    return g_strdup(user->pw_dir);
}

MetiqServiceController *metiq_service_controller_local(void)
{
    static gsize local;
    if (g_once_init_enter(&local)) {
        g_autofree char *home = account_home();
        gboolean packaged = *METIQ_PACKAGE_CLI_PIN != '\0';
        g_autofree char *helper = packaged ? g_strdup("/usr/bin/metiq") :
            home ? g_build_filename(home, ".local", "bin", "metiq", NULL) : NULL;
        MetiqServiceController *self = metiq_service_controller_new(helper, packaged ? 0 : getuid(),
            METIQ_PACKAGE_CLI_PIN, METIQ_PACKAGE_DAEMON_PIN, METIQ_RELEASE_IDENTITY);
        g_once_init_leave(&local, (gsize)self);
    }
    return (MetiqServiceController *)local;
}

static char *verified_helper(MetiqServiceController *self, gboolean paired, char **stable_dir)
{
    if (!self->helper) return NULL;
    char *exe = metiq_helper_verify(self->helper, self->owner, paired, self->cli_pin, self->daemon_pin, self->identity);
    if (exe) {
        *stable_dir = g_path_get_dirname(self->helper);
        return exe;
    }
    if (!self->cli_pin || !*self->cli_pin || self != metiq_service_controller_local()) return NULL;
    g_autofree char *home = account_home();
    if (!home) return NULL;
    g_autofree char *launcher = g_build_filename(home, ".local", "bin", "metiq", NULL);
    exe = metiq_helper_verify(launcher, getuid(), paired, NULL, NULL, self->identity);
    if (exe) *stable_dir = g_path_get_dirname(launcher);
    return exe;
}

gboolean metiq_service_onboarding_install(GCancellable *cancel)
{
    MetiqServiceController *self = metiq_service_controller_local();
    if (!self->cli_pin || !*self->cli_pin) return FALSE;
    g_autofree char *exe = metiq_helper_verify("/usr/libexec/metiq-bootstrap/metiq",
        0, FALSE, self->cli_pin, NULL, self->identity);
    g_autofree char *home = account_home();
    if (!exe || !home || g_cancellable_is_cancelled(cancel)) return FALSE;
    g_autoptr(GSubprocessLauncher) launcher = g_subprocess_launcher_new(
        G_SUBPROCESS_FLAGS_STDOUT_SILENCE | G_SUBPROCESS_FLAGS_STDERR_SILENCE);
    gchar *empty[] = {NULL};
    g_subprocess_launcher_set_environ(launcher, empty);
    g_subprocess_launcher_setenv(launcher, "HOME", home, TRUE);
    g_subprocess_launcher_setenv(launcher, "PATH", "/usr/bin:/bin", TRUE);
    g_autoptr(GSubprocess) child = g_subprocess_launcher_spawn(launcher, NULL, exe, "desktop-install-helpers", NULL);
    /* A dispatched transaction must settle; cancellation only prevents setup. */
    return child && g_subprocess_wait_check(child, NULL, NULL) && !g_cancellable_is_cancelled(cancel);
}

GSubprocess *metiq_service_onboarding_launch(const char *metadata, gboolean *needs_helpers)
{
    MetiqServiceController *self = metiq_service_controller_local();
    g_autofree char *dir = NULL;
    g_autofree char *executable = verified_helper(self, TRUE, &dir);
    g_autofree char *home = account_home();
    if (needs_helpers) *needs_helpers = home && !executable;
    if (!executable || !home) return NULL;
    g_autoptr(GSubprocessLauncher) launcher = g_subprocess_launcher_new(G_SUBPROCESS_FLAGS_STDIN_PIPE |
        G_SUBPROCESS_FLAGS_STDOUT_PIPE | G_SUBPROCESS_FLAGS_STDERR_SILENCE);
    gchar *empty[] = {NULL};
    g_subprocess_launcher_set_environ(launcher, empty);
    g_subprocess_launcher_setenv(launcher, "HOME", home, TRUE);
    g_subprocess_launcher_setenv(launcher, "PATH", "/usr/bin:/bin", TRUE);
    g_subprocess_launcher_set_cwd(launcher, dir);
    return g_subprocess_launcher_spawn(launcher, NULL, executable, "desktop-onboard", metadata, NULL);
}

typedef struct {
    GMainLoop *loop;
    GBytes *output;
    gboolean finished;
} Command;

static void command_done(GObject *source, GAsyncResult *result, gpointer data)
{
    Command *command = data;
    command->finished = g_subprocess_communicate_finish(G_SUBPROCESS(source), result, &command->output, NULL, NULL);
    g_main_loop_quit(command->loop);
}

static gboolean deadline(gpointer data)
{
    g_cancellable_cancel(data);
    return G_SOURCE_REMOVE;
}

static void cancel_io(GCancellable *source G_GNUC_UNUSED, gpointer data)
{
    g_cancellable_cancel(data);
}

static MetiqServiceResult invoke(MetiqServiceController *self, MetiqServiceOperation op, gboolean autostart, GCancellable *cancel)
{
    g_autofree char *dir = NULL;
    g_autofree char *executable = verified_helper(self, op == METIQ_SERVICE_INSTALL, &dir);
    if (!executable) return (MetiqServiceResult){METIQ_SERVICE_UNTRUSTED, NULL};
    g_autofree char *daemon = g_build_filename(dir, "metiqd", NULL);

    g_autoptr(GSubprocessLauncher) launcher = g_subprocess_launcher_new(
        G_SUBPROCESS_FLAGS_STDOUT_PIPE | G_SUBPROCESS_FLAGS_STDERR_SILENCE);
    g_subprocess_launcher_set_cwd(launcher, dir);
    g_subprocess_launcher_setenv(launcher, "PATH", "/usr/bin:/bin", TRUE);
    g_auto(GStrv) names = g_listenv();
    for (gsize i = 0; names[i]; i++) {
        if (g_str_has_prefix(names[i], "LD_")) g_subprocess_launcher_unsetenv(launcher, names[i]);
    }
    g_autofree char *home = account_home();
    if (!home) return (MetiqServiceResult){METIQ_SERVICE_UNTRUSTED, NULL};
    g_subprocess_launcher_setenv(launcher, "HOME", home, TRUE);
    const char *args[] = {executable, "daemon", "--service", "--json", verbs[op],
                         op == METIQ_SERVICE_INSTALL ? "--bin" : NULL, daemon,
                         op == METIQ_SERVICE_INSTALL && autostart ? "--autostart" : NULL, NULL};
    if (g_cancellable_is_cancelled(cancel)) return (MetiqServiceResult){METIQ_SERVICE_CANCELLED, NULL};
    g_autoptr(GSubprocess) child = g_subprocess_launcher_spawnv(launcher, args, NULL);
    if (!child) return (MetiqServiceResult){METIQ_SERVICE_UNKNOWN, NULL};

    g_autoptr(GMainContext) context = g_main_context_new();
    g_autoptr(GMainLoop) loop = g_main_loop_new(context, FALSE);
    g_autoptr(GCancellable) io = g_cancellable_new();
    g_autoptr(GSource) timeout = g_timeout_source_new_seconds(70); /* CLI deadline is 60s. */
    g_source_set_callback(timeout, deadline, io, NULL);
    g_source_attach(timeout, context);
    gulong handler = cancel ? g_cancellable_connect(cancel, G_CALLBACK(cancel_io), io, NULL) : 0;
    Command command = { .loop = loop };
    g_main_context_push_thread_default(context);
    g_subprocess_communicate_async(child, NULL, io, command_done, &command);
    g_main_loop_run(loop);
    g_main_context_pop_thread_default(context);
    g_source_destroy(timeout);
    if (handler) g_cancellable_disconnect(cancel, handler);
    g_autoptr(GBytes) output = command.output;
    if (!command.finished) {
        g_subprocess_force_exit(child);
        g_subprocess_wait(child, NULL, NULL);
    }
    if (!output || !g_subprocess_get_successful(child) || g_cancellable_is_cancelled(io))
        return (MetiqServiceResult){METIQ_SERVICE_UNKNOWN, NULL};

    gsize len;
    const char *bytes = g_bytes_get_data(output, &len);
    json_t *receipt = len && len <= 65536 ? json_loadb(bytes, len, JSON_REJECT_DUPLICATES, NULL) : NULL;
    const char *mode = json_string_value(json_object_get(receipt, "mode"));
    const char *verb = json_string_value(json_object_get(receipt, "operation"));
    const char *state = json_string_value(json_object_get(json_object_get(receipt, "status"), "state"));
    MetiqServiceResult result = {METIQ_SERVICE_UNKNOWN, NULL};
    if (json_integer_value(json_object_get(receipt, "schema_version")) == 1 &&
        !g_strcmp0(mode, "service") && !g_strcmp0(verb, verbs[op]) && json_is_true(json_object_get(receipt, "ok")) &&
        !json_object_get(receipt, "error")) {
        for (gsize i = 0; i < G_N_ELEMENTS(states); i++) {
            if (!g_strcmp0(state, states[i])) result = (MetiqServiceResult){METIQ_SERVICE_OBSERVED, states[i]};
        }
    }
    json_decref(receipt);
    return result;
}

static void call_worker(GTask *task, gpointer object, gpointer data, GCancellable *cancel)
{
    MetiqServiceController *self = object;
    guint flags = GPOINTER_TO_UINT(data);
    MetiqServiceOperation op = flags & 0xffu;
    MetiqServiceResult *out = g_new(MetiqServiceResult, 1);
    if (self->needs_status && op != METIQ_SERVICE_STATUS) {
        *out = (MetiqServiceResult){METIQ_SERVICE_UNKNOWN, NULL};
    } else {
        *out = invoke(self, op, (flags & 0x100u) != 0, cancel);
        if (op != METIQ_SERVICE_STATUS && out->outcome == METIQ_SERVICE_UNKNOWN) {
            /* Even a CLI error may be emitted after a mutation and before its status receipt. */
            MetiqServiceResult status = invoke(self, METIQ_SERVICE_STATUS, FALSE, NULL);
            if (status.state) *out = (MetiqServiceResult){METIQ_SERVICE_RECONCILED, status.state};
        }
        if (out->state) self->needs_status = FALSE;
        else if (out->outcome == METIQ_SERVICE_UNKNOWN) self->needs_status = TRUE;
    }
    g_atomic_int_set(&self->busy, 0);
    g_task_return_pointer(task, out, g_free);
}

static void call(MetiqServiceController *self, MetiqServiceOperation op, gboolean autostart, GCancellable *cancel,
                        GAsyncReadyCallback callback, gpointer data)
{
    g_return_if_fail(op >= METIQ_SERVICE_STATUS && op < METIQ_SERVICE_N_OPERATIONS);
    g_autoptr(GTask) task = g_task_new(self, cancel, callback, data);
    g_task_set_check_cancellable(task, FALSE); /* Deliver the reconciled result, even after cancellation. */
    if (!g_atomic_int_compare_and_exchange(&self->busy, 0, 1)) {
        MetiqServiceResult *out = g_new(MetiqServiceResult, 1);
        *out = (MetiqServiceResult){METIQ_SERVICE_BUSY, NULL};
        g_task_return_pointer(task, out, g_free);
        return;
    }
    g_task_set_task_data(task, GUINT_TO_POINTER(op | (autostart ? 0x100u : 0)), NULL);
    g_task_run_in_thread(task, call_worker);
}

void metiq_service_call(MetiqServiceController *self, MetiqServiceOperation op, GCancellable *cancel,
                        GAsyncReadyCallback callback, gpointer data)
{
    call(self, op, FALSE, cancel, callback, data);
}

void metiq_service_install(MetiqServiceController *self, gboolean autostart, GCancellable *cancel,
                           GAsyncReadyCallback callback, gpointer data)
{
    call(self, METIQ_SERVICE_INSTALL, autostart, cancel, callback, data);
}

MetiqServiceResult metiq_service_finish(MetiqServiceController *self, GAsyncResult *result)
{
    g_return_val_if_fail(g_task_is_valid(result, self), ((MetiqServiceResult){METIQ_SERVICE_UNKNOWN, NULL}));
    g_autofree MetiqServiceResult *out = g_task_propagate_pointer(G_TASK(result), NULL);
    return *out;
}
