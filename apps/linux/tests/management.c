#include "../src/app/surfaces/management.h"
#include "../src/app/surfaces/capabilities.h"
#include "../src/app/surfaces/settings.h"
#include "../src/app/surfaces/tasks.h"

typedef struct {
    guint sent, received;
    SurfaceStatus status;
} Fixture;

static void changed(AppController *app G_GNUC_UNUSED, AppChange change G_GNUC_UNUSED,
                    const char *notice G_GNUC_UNUSED, gpointer data G_GNUC_UNUSED) {}

static void deny(gpointer data, guint64 generation G_GNUC_UNUSED, const char *method G_GNUC_UNUSED,
                 json_t *params G_GNUC_UNUSED, GCancellable *cancel G_GNUC_UNUSED, AppReply reply, gpointer request)
{
    Fixture *fixture = data;
    fixture->sent++;
    g_autoptr(json_t) denied = json_pack("{s:b,s:{s:s,s:{s:s}}}", "ok", 0, "error", "code", "INVALID_REQUEST",
                                          "details", "code", "METHOD_ROLE_DENIED");
    reply(denied, NULL, request);
}

static void completed(SurfaceStatus status, const json_t *payload, gpointer data)
{
    Fixture *fixture = data;
    fixture->received++;
    fixture->status = status;
    g_assert_null(payload);
}

static json_t *hello(MetiqDesktopFeatureRule rule, const char *missing, gboolean scoped)
{
    g_autoptr(json_t) names = json_array(), descriptors = json_array(), events = json_array(), scopes = json_array();
    for (guint i = 0; rule.methods[i]; i++)
        if (g_strcmp0(missing, rule.methods[i])) {
            json_array_append_new(names, json_string(rule.methods[i]));
            for (guint j = 0; j < G_N_ELEMENTS(metiq_desktop_methods); j++)
                if (!strcmp(metiq_desktop_methods[j].name, rule.methods[i]))
                    json_array_append_new(descriptors, json_pack("{s:s,s:s}", "name", rule.methods[i],
                         "scope", metiq_desktop_methods[j].scope));
        }
    for (guint i = 0; rule.events[i]; i++) json_array_append_new(events, json_string(rule.events[i]));
    for (guint i = 0; scoped && rule.all_scopes[i]; i++) json_array_append_new(scopes, json_string(rule.all_scopes[i]));
    return json_pack("{s:{s:s},s:{s:s,s:O},s:{s:O,s:O,s:O}}",
                     "server", "version", METIQ_DESKTOP_PRIOR_BASELINE, "auth", "role", "operator", "scopes", scopes,
                     "features", "methods", names, "methodDescriptors", descriptors, "events", events);
}

static void matrix_run(MetiqDesktopFeatureRule rule, const char *method)
{
    rule.minimum_daemon_build = METIQ_DESKTOP_PRIOR_BASELINE;
    Fixture fixture = {0};
    AppController *app = app_controller_new_fake(deny, &fixture, changed, NULL);
    g_autoptr(json_t) missing = hello(rule, method, TRUE), unscoped = hello(rule, NULL, FALSE),
        scoped = hello(rule, NULL, TRUE), params = json_object();
    app_controller_fake_ready(app, 1, missing);
    guint before = fixture.sent;
    app_surface_call(app, &rule, method, params, completed, &fixture);
    g_assert_cmpint(fixture.status, ==, SURFACE_UNAVAILABLE);
    g_assert_cmpuint(fixture.sent, ==, before);
    app_controller_fake_ready(app, 2, unscoped);
    before = fixture.sent;
    app_surface_call(app, &rule, method, params, completed, &fixture);
    g_assert_cmpint(fixture.status, ==, SURFACE_DENIED);
    g_assert_cmpuint(fixture.sent, ==, before);
    app_controller_fake_ready(app, 3, scoped);
    /* Baseline reads may bootstrap a projection on ready before our call. */
    before = fixture.sent;
    app_surface_call(app, &rule, method, params, completed, &fixture);
    g_assert_cmpint(fixture.status, ==, SURFACE_DENIED);
    g_assert_cmpuint(fixture.sent, ==, before + 1);
    g_assert_cmpuint(fixture.received, ==, 3);
    app_controller_quit(app);
    app_controller_free(app);
}

static void matrix(gconstpointer data)
{
    ManagementOperation op = GPOINTER_TO_UINT(data);
    matrix_run(*management_feature(op), management_method(op));
}

/* Keep the phase-7 feature selection in sync with the Swift and C# matrices.
 * Enumerate each rule's methods from the generated contract. */
static void g7_feature_matrix(void)
{
    const char *ids[] = {
        "typed-settings-read", "typed-settings-edit", "credentials", "deferred-restart",
        "channels-read", "channels-live-status", "device-management", "node-management",
        "plugins-read", "plugins-edit", "skills-read", "skills-edit", "skills-upload", "mcp-read", "mcp-edit", "mcp-oauth",
        "agents-read", "user-badge", "user-roles", "agent-session-picker",
        "task-read", "task-actions", "task-edit", "plan-read", "board-read", "task-suggestions", "subagent-read", "subagent-controls",
        "routine-read", "routine-run", "artifact-library", "daemon-health", "usage", "doctor",
        "approvals-read", "approvals-decide",
    };
    for (guint i = 0; i < G_N_ELEMENTS(ids); i++) {
        const MetiqDesktopFeatureRule *rule = app_surface_feature(ids[i]);
        g_test_message("G7 feature %s", ids[i]);
        g_assert_nonnull(rule);
        g_assert_nonnull(rule->minimum_daemon_build);
        g_assert_nonnull(rule->methods[0]);
        for (guint j = 0; rule->methods[j]; j++) matrix_run(*rule, rule->methods[j]);
    }
}

static void notification_route_matrix(void)
{
    matrix_run(*app_surface_feature(METIQ_DESKTOP_FEATURE_approvals_read), METIQ_DESKTOP_METHOD_exec_approval_list);
    matrix_run(*app_surface_feature(METIQ_DESKTOP_FEATURE_sessions), METIQ_DESKTOP_METHOD_sessions_list);
    matrix_run(*app_surface_feature(METIQ_DESKTOP_FEATURE_history), METIQ_DESKTOP_METHOD_chat_history);
}

static void capabilities_matrix(void)
{
    matrix_run(*app_surface_feature("skills-upload"), "skills.upload.begin");
    matrix_run(*app_surface_feature("mcp-oauth"), "mcp.auth.start");
    matrix_run(*app_surface_feature(METIQ_DESKTOP_FEATURE_mcp_app_read), METIQ_DESKTOP_METHOD_mcp_app_view);
    matrix_run(*app_surface_feature(METIQ_DESKTOP_FEATURE_mcp_app_interactive), METIQ_DESKTOP_METHOD_mcp_app_callTool);
}

static void tenancy_matrix(void)
{
    matrix_run(*app_surface_feature("user-badge"), "users.self");
    matrix_run(*app_surface_feature("user-roles"), "users.list");
    matrix_run(*app_surface_feature("user-roles"), "users.setRole");
    matrix_run(*app_surface_feature("agents-read"), "agents.list");
    matrix_run(*app_surface_feature("agent-session-picker"), "sessions.create");
}

static void workspace_matrix(void)
{
    matrix_run(*app_surface_feature(METIQ_DESKTOP_FEATURE_targeted_steering), METIQ_DESKTOP_METHOD_sessions_steerActive);
    matrix_run(*app_surface_feature(METIQ_DESKTOP_FEATURE_session_controls), METIQ_DESKTOP_METHOD_sessions_patch);
    matrix_run(*app_surface_feature(METIQ_DESKTOP_FEATURE_attachments), METIQ_DESKTOP_METHOD_agent);
    matrix_run(*app_surface_feature(METIQ_DESKTOP_FEATURE_plugin_approvals), METIQ_DESKTOP_METHOD_plugin_approval_resolve);
    matrix_run(*app_surface_feature(METIQ_DESKTOP_FEATURE_operator_input), METIQ_DESKTOP_METHOD_operator_input_resolve);
}

static void tasks_matrix(void)
{
    const char *features[] = {"task-read", "task-actions", "task-edit", "plan-read", "board-read", "task-suggestions", "subagent-read", "subagent-controls"};
    for (guint i = 0; i < G_N_ELEMENTS(features); i++) {
        const MetiqDesktopFeatureRule *rule = app_surface_feature(features[i]);
        g_assert_nonnull(rule->minimum_daemon_build);
        for (guint j = 0; rule->methods[j]; j++) matrix_run(*rule, rule->methods[j]);
    }
}

static void task_reorder_does_not_dispatch(void)
{
    g_autoptr(GPtrArray) order = g_ptr_array_new_with_free_func(g_free);
    g_autoptr(json_t) before = json_loads("[{\"task_id\":\"a\"},{\"task_id\":\"b\"},{\"task_id\":\"c\"}]", 0, NULL);
    g_autoptr(json_t) after = json_loads("[{\"task_id\":\"a\"},{\"task_id\":\"b\"},{\"task_id\":\"d\"}]", 0, NULL);
    task_visual_order_reconcile(order, before);
    task_visual_order_move(order, "b", -1);
    task_visual_order_reconcile(order, after);
    g_assert_cmpuint(order->len, ==, 3);
    g_assert_cmpstr(order->pdata[0], ==, "b");
    g_assert_cmpstr(order->pdata[1], ==, "a");
    g_assert_cmpstr(order->pdata[2], ==, "d");
    g_assert_cmpstr(app_string(json_array_get(before, 0), "task_id"), ==, "a");
}

static void oauth_origin(void)
{
    const char *expected = "https://provider.example/authorize";
    g_assert_true(capabilities_authorization_url("https://provider.example:443/authorize?a=b", expected));
    const char *rejected[] = {"http://provider.example/", "https://provider.example.evil.test/",
        "https://name:pass@provider.example/", "https://@provider.example/", "https://provider.example:444/",
        "javascript:alert(1)", "file:///a", "https://provider.example\\@evil.test/"};
    for (guint i = 0; i < G_N_ELEMENTS(rejected); ++i)
        g_assert_false(capabilities_authorization_url(rejected[i], expected));
}

static void settings_matrix(void)
{
    matrix_run(*app_surface_feature(METIQ_DESKTOP_FEATURE_typed_settings_read), METIQ_DESKTOP_METHOD_config_desktopSchema);
    matrix_run(*app_surface_feature(METIQ_DESKTOP_FEATURE_typed_settings_edit), METIQ_DESKTOP_METHOD_config_desktopPatch);
    matrix_run(*app_surface_feature(METIQ_DESKTOP_FEATURE_credentials), METIQ_DESKTOP_METHOD_secrets_store_set);
    matrix_run(*app_surface_feature(METIQ_DESKTOP_FEATURE_deferred_restart), METIQ_DESKTOP_METHOD_gateway_restart_request);
}

static void config_event_during_edit(void)
{
    SettingsDraft d = {.draft = json_pack("{s:s}", "dm.policy", "disabled")};
    d.base = json_loads("{\"baseHash\":\"a\",\"values\":{\"dm.policy\":\"pairing\"}}", 0, NULL);
    g_autoptr(json_t) snapshot = json_loads("{\"baseHash\":\"b\",\"values\":{\"dm.policy\":\"allowlist\"}}", 0, NULL);
    settings_draft_receive(&d, snapshot);
    g_assert_cmpstr(app_string(d.base, "baseHash"), ==, "a");
    g_assert_cmpstr(app_string(d.draft, "dm.policy"), ==, "disabled");
    g_assert_true(settings_draft_overlap(&d, "dm.policy"));
    g_autoptr(json_t) choices = json_object();
    settings_draft_review(&d, choices);
    g_assert_nonnull(d.fresh);
    json_object_set_new(choices, "dm.policy", json_true());
    settings_draft_review(&d, choices);
    g_assert_null(d.fresh);
    g_assert_cmpstr(app_string(d.base, "baseHash"), ==, "b");
    g_assert_cmpstr(app_string(d.draft, "dm.policy"), ==, "disabled");
    settings_draft_clear(&d);
}

static gboolean restart_ready(gpointer data)
{
    guint *calls = data;
    ++*calls;
    return G_SOURCE_REMOVE;
}
static void deferred_restart_pauses_outbox(void)
{
    AppRestartBarrier gate = {0};
    guint calls = 0;
    g_assert_true(app_restart_barrier_pause(&gate));
    g_assert_true(gate.paused); /* Preflight runs while paused, before confirmation. */
    app_restart_barrier_drained(&gate);
    g_assert_cmpuint(calls, ==, 0);
    g_assert_false(app_restart_barrier_pause(&gate));
    g_assert_true(app_restart_barrier_cancel(&gate));
    g_assert_false(gate.paused);
    g_assert_false(app_restart_barrier_confirm(&gate, FALSE, restart_ready, &calls));
    g_assert_true(app_restart_barrier_pause(&gate));
    g_assert_true(app_restart_barrier_confirm(&gate, TRUE, restart_ready, &calls));
    g_assert_cmpuint(calls, ==, 0);
    g_assert_false(app_restart_barrier_cancel(&gate));
    g_assert_false(app_restart_barrier_confirm(&gate, TRUE, restart_ready, &calls));
    app_restart_barrier_drained(&gate);
    g_assert_cmpuint(calls, ==, 1);
    app_restart_barrier_drained(&gate);
    g_assert_cmpuint(calls, ==, 1);
}

static json_t *trace(const char *file, const char *method, const char *marker)
{
    g_autofree char *path = g_build_filename(g_getenv("METIQ_W11_TRACES"), file, NULL);
    g_autofree char *script = NULL;
    g_assert_true(g_file_get_contents(path, &script, NULL, NULL));
    g_auto(GStrv) lines = g_strsplit(script, "\n", -1);
    for (guint i = 0; lines[i] && lines[i + 1]; i++) {
        g_autoptr(json_t) request = json_loads(lines[i], 0, NULL);
        if (g_strcmp0(app_string(request, "method"), method) || (marker && !strstr(lines[i + 1], marker))) continue;
        g_autoptr(json_t) reply = json_loads(lines[i + 1], 0, NULL);
        json_t *result = json_object_get(reply, "payload");
        if (result && !g_strcmp0(app_string(request, "id"), app_string(reply, "id"))) return json_incref(result);
    }
    g_error("Fixture missing: %s", method);
}

static void artifact_bytes(void)
{
    g_autoptr(json_t) reply = json_pack("{s:{s:s,s:i},s:s,s:s}", "artifact", "id", "selected", "sizeBytes", 1,
                                       "encoding", "base64", "data", "/w==");
    g_autoptr(GBytes) bytes = management_artifact_bytes(reply, "selected");
    g_assert_nonnull(bytes);
    g_assert_cmpuint(g_bytes_get_size(bytes), ==, 1);
    g_assert_cmpuint(*(const guint8 *)g_bytes_get_data(bytes, NULL), ==, 255);
    g_assert_null(management_artifact_bytes(reply, "other"));
    json_object_set_new(json_object_get(reply, "artifact"), "sizeBytes", json_integer(2));
    g_assert_null(management_artifact_bytes(reply, "selected"));
}

static void projections(void)
{
    const struct {
        ManagementOperation op;
        const char *file, *marker, *id, *expected;
    } cases[] = {
        {MANAGEMENT_JOBS, "wire.jsonl", NULL, NULL, "0 0 * * * (disabled)"},
        {MANAGEMENT_HISTORY, "management.jsonl", "fixture-manual", NULL, "ok"},
        {MANAGEMENT_ARTIFACTS, "handlers.jsonl", "fixture.txt", NULL, "fixture.txt"},
        {MANAGEMENT_ARTIFACT, "handlers.jsonl", "fixture.txt", "art_c51d9cab89aec430d3274a51bbb930e1", "fixture.txt"},
        {MANAGEMENT_HEALTH, "wire.jsonl", NULL, NULL, "Healthy"},
        {MANAGEMENT_STATUS, "wire.jsonl", NULL, NULL, "0 s"},
        {MANAGEMENT_USAGE, "wire.jsonl", NULL, NULL, "30"},
    };
    for (guint i = 0; i < G_N_ELEMENTS(cases); i++) {
        g_autoptr(json_t) reply = trace(cases[i].file, management_method(cases[i].op), cases[i].marker);
        g_autoptr(json_t) rows = management_project(cases[i].op, reply, cases[i].id);
        g_assert_cmpstr(app_string(json_array_get(rows, 0), "text"), ==, cases[i].expected);
    }
    g_autoptr(json_t) reply = json_loads("{\"checks\":[{\"id\":\"relays\",\"status\":\"warn\",\"message\":\"No relays configured.\"}]}", 0, NULL);
    g_autoptr(json_t) rows = management_project(MANAGEMENT_DOCTOR, reply, NULL);
    g_assert_nonnull(strstr(app_string(json_array_get(rows, 0), "text"), "Configure the daemon"));
}

static void installer_version_skew(void)
{
    MetiqDesktopFeatureRule rule = *management_feature(MANAGEMENT_HEALTH);
    rule.minimum_daemon_build = "v1.0.0";
    Fixture fixture = {0};
    AppController *app = app_controller_new_fake(deny, &fixture, changed, NULL);
    g_autoptr(json_t) grant = hello(rule, NULL, TRUE), params = json_object();
    json_t *server = json_object_get(grant, "server");
    json_object_set_new(server, "version", json_string("v0.9.0"));
    app_controller_fake_ready(app, 1, grant);
    guint before = fixture.sent;
    app_surface_call(app, &rule, management_method(MANAGEMENT_HEALTH), params, completed, &fixture);
    g_assert_cmpint(fixture.status, ==, SURFACE_UNAVAILABLE);
    g_assert_cmpuint(fixture.sent, ==, before);
    g_autoptr(json_t) newer = hello(rule, NULL, TRUE);
    json_object_set_new(json_object_get(newer, "server"), "version", json_string("v1.1.0"));
    app_controller_fake_ready(app, 2, newer);
    before = fixture.sent;
    app_surface_call(app, &rule, management_method(MANAGEMENT_HEALTH), params, completed, &fixture);
    g_assert_cmpint(fixture.status, ==, SURFACE_DENIED);
    g_assert_cmpuint(fixture.sent, ==, before + 1);
    app_controller_quit(app);
    app_controller_free(app);
}

int main(int argc, char **argv)
{
    g_test_init(&argc, &argv, NULL);
    g_test_add_func("/management/InstallerVersionSkew", installer_version_skew);
    g_test_add_func("/management/G7FeatureMatrix", g7_feature_matrix);
    g_test_add_func("/management/NotificationRouteReadGate", notification_route_matrix);
    g_test_add_data_func("/management/routines", GUINT_TO_POINTER(MANAGEMENT_JOBS), matrix);
    g_test_add_data_func("/management/routine-run", GUINT_TO_POINTER(MANAGEMENT_RUN), matrix);
    g_test_add_data_func("/management/library", GUINT_TO_POINTER(MANAGEMENT_ARTIFACTS), matrix);
    g_test_add_data_func("/management/overview-health", GUINT_TO_POINTER(MANAGEMENT_HEALTH), matrix);
    g_test_add_data_func("/management/overview-usage", GUINT_TO_POINTER(MANAGEMENT_USAGE), matrix);
    g_test_add_data_func("/management/diagnostics", GUINT_TO_POINTER(MANAGEMENT_DOCTOR), matrix);
    g_test_add_func("/management/projections", projections);
    g_test_add_func("/management/artifact-bytes", artifact_bytes);
    g_test_add_func("/capabilities/feature-matrix", capabilities_matrix);
    g_test_add_func("/capabilities/oauth-origin", oauth_origin);
    g_test_add_func("/settings/FeatureMatrix", settings_matrix);
    g_test_add_func("/workspace/FeatureMatrix", workspace_matrix);
    g_test_add_func("/settings/ConfigEventDuringEdit", config_event_during_edit);
    g_test_add_func("/settings/DeferredRestartPausesOutbox", deferred_restart_pauses_outbox);
    g_test_add_func("/tenancy/feature-matrix", tenancy_matrix);
    g_test_add_func("/tasks/feature-matrix", tasks_matrix);
    g_test_add_func("/tasks/TaskReorderDoesNotDispatch", task_reorder_does_not_dispatch);
    return g_test_run();
}
