#define _XOPEN_SOURCE 700
#include "service-controller.h"
#include <glib/gstdio.h>
#include <pwd.h>
#include <stdlib.h>
#include <sys/stat.h>
#include <unistd.h>

static char *dir, *helper, *daemon, *logfile, *bad, *block, *entered, *release;
static MetiqServiceController *service;
static char *cli_pin, *daemon_pin;

static char *file_digest(const char *path)
{
    g_autofree char *data = NULL;
    gsize len;
    g_assert_true(g_file_get_contents(path, &data, &len, NULL));
    return g_compute_checksum_for_data(G_CHECKSUM_SHA256, (const guchar *)data, len);
}

typedef struct { GMainLoop *loop; MetiqServiceResult result; } Call;

static void done(GObject *source, GAsyncResult *result, gpointer data)
{
    Call *call = data;
    call->result = metiq_service_finish(METIQ_SERVICE_CONTROLLER(source), result);
    g_main_loop_quit(call->loop);
}

static MetiqServiceResult run(MetiqServiceController *controller, MetiqServiceOperation op)
{
    g_autoptr(GMainLoop) loop = g_main_loop_new(NULL, FALSE);
    Call call = {.loop = loop};
    metiq_service_call(controller, op, NULL, done, &call);
    g_main_loop_run(loop);
    return call.result;
}

static void write_file(const char *path, const char *text)
{
    g_assert_true(g_file_set_contents(path, text, -1, NULL));
}

static void expect_log(const char *want)
{
    g_autofree char *got = NULL;
    g_assert_true(g_file_get_contents(logfile, &got, NULL, NULL));
    g_assert_cmpstr(got, ==, want);
    write_file(logfile, "");
}

static void operations(void)
{
    const char *states[] = {"stopped", "stopped", "running", "stopped", "running", "not-installed"};
    for (int i = 0; i < METIQ_SERVICE_N_OPERATIONS; i++) {
        MetiqServiceResult result = run(service, i);
        g_assert_cmpint(result.outcome, ==, METIQ_SERVICE_OBSERVED);
        g_assert_cmpstr(result.state, ==, states[i]);
    }
    expect_log("status\ninstall\nstart\nstop\nrestart\nuninstall\n");
}

static void unknown(void)
{
    write_file(bad, "malformed");
    MetiqServiceResult result = run(service, METIQ_SERVICE_START);
    g_assert_cmpint(result.outcome, ==, METIQ_SERVICE_RECONCILED);
    g_assert_cmpstr(result.state, ==, "stopped");
    expect_log("start\nstatus\n");
    write_file(bad, "crash");
    g_assert_cmpint(run(service, METIQ_SERVICE_RESTART).outcome, ==, METIQ_SERVICE_RECONCILED);
    expect_log("restart\nstatus\n");
    write_file(bad, "all");
    g_assert_cmpint(run(service, METIQ_SERVICE_STOP).outcome, ==, METIQ_SERVICE_UNKNOWN);
    g_assert_cmpint(run(service, METIQ_SERVICE_INSTALL).outcome, ==, METIQ_SERVICE_UNKNOWN);
    expect_log("stop\nstatus\n");
    g_unlink(bad);
    g_assert_cmpint(run(service, METIQ_SERVICE_STATUS).outcome, ==, METIQ_SERVICE_OBSERVED);
    expect_log("status\n");
}

static void reject(void)
{
    g_assert_cmpint(g_chmod(helper, 0777), ==, 0);
    g_assert_cmpint(run(service, METIQ_SERVICE_STATUS).outcome, ==, METIQ_SERVICE_UNTRUSTED);
    g_assert_cmpint(g_chmod(helper, 0700), ==, 0);
    g_assert_cmpint(g_chmod(dir, 0777), ==, 0);
    g_assert_cmpint(run(service, METIQ_SERVICE_STOP).outcome, ==, METIQ_SERVICE_UNTRUSTED);
    g_assert_cmpint(g_chmod(dir, 0700), ==, 0);
    g_autoptr(MetiqServiceController) wrong = metiq_service_controller_new(helper, geteuid() + 1, cli_pin, daemon_pin, NULL);
    g_assert_cmpint(run(wrong, METIQ_SERVICE_STATUS).outcome, ==, METIQ_SERVICE_UNTRUSTED);
    expect_log("");
}

static void signed_generation(void)
{
    const char *args[] = {"python3", "-B", g_getenv("METIQ_SERVICE_FIXTURE"), dir, NULL};
    g_assert_nonnull(args[2]);
    g_autofree char *identity = NULL;
    g_autoptr(GError) error = NULL;
    int status;
    g_assert_true(g_spawn_sync(NULL, (char **)args, NULL, G_SPAWN_SEARCH_PATH, NULL, NULL, &identity, NULL, &status, &error));
    g_assert_true(g_spawn_check_wait_status(status, &error));
    g_autofree char *bin = g_build_filename(dir, "bin", NULL);
    g_autofree char *local = g_build_filename(bin, "metiq", NULL);
    g_autofree char *stable_daemon = g_build_filename(bin, "metiqd", NULL);
    g_autofree char *calls = g_build_filename(bin, "calls", NULL);
    g_autofree char *root = g_build_filename(dir, ".metiq-install", NULL);
    g_autofree char *gen = g_build_filename(root, "gen-1", NULL);
    g_autofree char *active = g_build_filename(root, "active", NULL);
    g_autofree char *cli = g_build_filename(gen, "metiq", NULL);
    g_autofree char *metiqd = g_build_filename(gen, "metiqd", NULL);
    g_autofree char *manifest = g_build_filename(gen, "manifest.json", NULL);
    g_autofree char *signature = g_build_filename(gen, "manifest.json.sig", NULL);
    g_autofree char *saved = g_build_filename(gen, "saved.sig", NULL);
    g_autofree char *archive = g_build_filename(gen,
#if defined(__aarch64__)
        "metiq-v1.2.3-linux-arm64.tar.gz",
#else
        "metiq-v1.2.3-linux-amd64.tar.gz",
#endif
        NULL);
    g_autoptr(MetiqServiceController) signed_service = metiq_service_controller_new(local, geteuid(), NULL, NULL, identity);
    g_autoptr(MetiqServiceController) unpinned = metiq_service_controller_new(local, geteuid(), NULL, NULL, "{\"rsa_public_keys\":[]}");
    g_assert_cmpint(run(signed_service, METIQ_SERVICE_STATUS).outcome, ==, METIQ_SERVICE_OBSERVED);
    g_assert_cmpint(run(signed_service, METIQ_SERVICE_INSTALL).outcome, ==, METIQ_SERVICE_OBSERVED);
    g_assert_cmpint(run(unpinned, METIQ_SERVICE_STATUS).outcome, ==, METIQ_SERVICE_UNTRUSTED);
    g_assert_cmpint(g_rename(signature, saved), ==, 0);
    g_assert_cmpint(run(signed_service, METIQ_SERVICE_STATUS).outcome, ==, METIQ_SERVICE_UNTRUSTED);
    write_file(signature, "not a signature");
    g_assert_cmpint(run(signed_service, METIQ_SERVICE_STATUS).outcome, ==, METIQ_SERVICE_UNTRUSTED);
    g_assert_cmpint(g_rename(saved, signature), ==, 0);
    g_assert_cmpint(g_chmod(cli, 0775), ==, 0);
    g_assert_cmpint(run(signed_service, METIQ_SERVICE_STATUS).outcome, ==, METIQ_SERVICE_UNTRUSTED);
    g_assert_cmpint(g_chmod(cli, 0700), ==, 0);
    write_file(metiqd, "#!/bin/sh\nexit 0\n");
    g_assert_cmpint(g_chmod(metiqd, 0700), ==, 0);
    g_assert_cmpint(run(signed_service, METIQ_SERVICE_INSTALL).outcome, ==, METIQ_SERVICE_UNTRUSTED);
    write_file(cli, "#!/bin/sh\nexit 0\n");
    g_assert_cmpint(g_chmod(cli, 0700), ==, 0);
    g_assert_cmpint(run(signed_service, METIQ_SERVICE_STATUS).outcome, ==, METIQ_SERVICE_UNTRUSTED);
    g_autofree char *got = NULL;
    g_assert_true(g_file_get_contents(calls, &got, NULL, NULL));
    g_assert_cmpstr(got, ==, "status\ninstall\n");
    const char *paths[] = {calls, local, stable_daemon, active, cli, metiqd, manifest, signature, archive};
    for (guint i = 0; i < G_N_ELEMENTS(paths); i++) g_assert_cmpint(g_unlink(paths[i]), ==, 0);
    g_assert_cmpint(g_rmdir(gen), ==, 0);
    g_assert_cmpint(g_rmdir(root), ==, 0);
    g_assert_cmpint(g_rmdir(bin), ==, 0);
}

static void serialized(void)
{
    g_assert_cmpint(mkfifo(entered, 0600), ==, 0);
    g_assert_cmpint(mkfifo(release, 0600), ==, 0);
    write_file(block, "");
    g_autoptr(GMainLoop) loop = g_main_loop_new(NULL, FALSE);
    Call first = {.loop = loop};
    metiq_service_call(service, METIQ_SERVICE_START, NULL, done, &first);
    /* The first process signals entry and waits for our explicit release. */
    FILE *file = g_fopen(entered, "r");
    g_assert_nonnull(file);
    g_assert_cmpint(fgetc(file), ==, 'x');
    fclose(file);
    g_assert_cmpint(run(service, METIQ_SERVICE_STOP).outcome, ==, METIQ_SERVICE_BUSY);
    file = g_fopen(release, "w");
    g_assert_nonnull(file);
    fputs("go\n", file);
    fclose(file);
    g_main_loop_run(loop);
    g_assert_cmpint(first.result.outcome, ==, METIQ_SERVICE_OBSERVED);
    expect_log("start\n");
    g_unlink(entered);
    g_unlink(release);
    g_unlink(block);
}

int main(int argc, char **argv)
{
    g_test_init(&argc, &argv, NULL);
    uid_t owner = geteuid();
    struct passwd *account = getpwuid(owner);
    g_assert_nonnull(account);
    /* The build tree may belong to a different UID (for example, in root-run
     * CI containers). The trust check also rejects /tmp and symlink parents. */
    g_autofree char *home = realpath(account->pw_dir, NULL);
    g_assert_nonnull(home);
    dir = g_build_filename(home, "metiq-service-fixture-XXXXXX", NULL);
    g_assert_nonnull(g_mkdtemp(dir));
    helper = g_build_filename(dir, "metiq", NULL);
    daemon = g_build_filename(dir, "metiqd", NULL);
    logfile = g_build_filename(dir, "calls", NULL);
    bad = g_build_filename(dir, "bad", NULL);
    block = g_build_filename(dir, "block", NULL);
    entered = g_build_filename(dir, "entered", NULL);
    release = g_build_filename(dir, "release", NULL);
    write_file(daemon, "#!/bin/sh\nexit 99\n");
    write_file(logfile, "");
    write_file(helper, "#!/bin/sh\n"
        "test \"$1 $2 $3\" = 'daemon --service --json' || exit 10\n"
        "if [ \"$4\" = install ]; then test \"$5\" = --bin && test \"$6\" = \"$PWD/metiqd\" || exit 11; fi\n"
        "echo \"$4\" >> calls\n"
        "if [ -f block ]; then printf x > entered; read -r gate < release; fi\n"
        "if [ -f bad ]; then\n"
        "  read -r kind < bad || :\n"
        "  if [ \"$kind\" = all ] || [ \"$4\" != status ]; then\n"
        "    if [ \"$kind\" = crash ]; then kill -KILL $$; fi\n"
        "    echo 'malformed'; exit 0\n"
        "  fi\n"
        "fi\n"
        "case $4 in start|restart) state=running;; uninstall) state=not-installed;; *) state=stopped;; esac\n"
        "printf '{\"schema_version\":1,\"mode\":\"service\",\"operation\":\"%s\",\"ok\":true,\"status\":{\"state\":\"%s\"}}\\n' \"$4\" \"$state\"\n");
    g_assert_cmpint(g_chmod(helper, 0700), ==, 0);
    g_assert_cmpint(g_chmod(daemon, 0700), ==, 0);
    cli_pin = file_digest(helper);
    daemon_pin = file_digest(daemon);
    service = metiq_service_controller_new(helper, owner, cli_pin, daemon_pin, NULL);
    g_test_add_func("/local-service/operations", operations);
    g_test_add_func("/local-service/unknown", unknown);
    g_test_add_func("/local-service/reject", reject);
    g_test_add_func("/local-service/serialized", serialized);
    g_test_add_func("/local-service/signed-generation", signed_generation);
    int result = g_test_run();
    g_free(cli_pin);
    g_free(daemon_pin);
    g_object_unref(service);
    char *paths[] = {helper, daemon, logfile, bad, block, entered, release};
    for (guint i = 0; i < G_N_ELEMENTS(paths); i++) { g_unlink(paths[i]); g_free(paths[i]); }
    g_rmdir(dir);
    g_free(dir);
    return result;
}
