#include "controller.h"
#include <glib/gstdio.h>
#include <unistd.h>

typedef struct {
    gchar *method;
    json_t *params;
    GCancellable *cancel;
    AppReply reply;
    gpointer data;
} Request;

typedef struct {
    GQueue requests;
    AppState state;
    guint notices;
    guint acl_notices;
} Fake;

static void enqueue(gpointer data, guint64 generation, const char *method, json_t *params,
                    GCancellable *cancel, AppReply reply, gpointer closure)
{
    Fake *f = data;
    g_assert_cmpuint(generation, >, 0);
    Request *r = g_new(Request, 1);
    *r = (Request){g_strdup(method), json_incref(params), g_object_ref(cancel), reply, closure};
    g_queue_push_tail(&f->requests, r);
}

static Request *take(Fake *f, const char *method)
{
    for (GList *i = f->requests.head; i; i = i->next) {
        Request *r = i->data;
        if (!strcmp(r->method, method)) {
            g_queue_delete_link(&f->requests, i);
            return r;
        }
    }
    g_error("Unobserved fake call: %s", method);
}

static void finish_reply(Request *r, json_t *envelope)
{
    r->reply(envelope, NULL, r->data);
    g_object_unref(r->cancel);
    json_decref(r->params);
    g_free(r->method);
    g_free(r);
}

static void reply(Request *r, json_t *payload)
{
    g_autoptr(json_t) envelope = json_pack("{s:b,s:o}", "ok", payload != NULL,
                                          "payload", payload ? payload : json_null());
    finish_reply(r, envelope);
}

static void observe(AppController *c, AppChange change, const char *notice, gpointer data)
{
    Fake *f = data;
    if (change == APP_STATE) f->state = app_controller_state(c);
    if (change == APP_NOTICE) {
        f->notices++;
        if (notice && strstr(notice, "Gateway Device Key")) f->acl_notices++;
    }
}

static void ready(AppController *c, guint64 gen)
{
    const char * const names[] = {"sessions.list", "chat.history", "agent", "chat.abort",
        "exec.approval.list", "exec.approval.resolve", "question.list", "question.resolve"};
    g_autoptr(json_t) methods = json_array();
    g_autoptr(json_t) descriptors = json_array();
    for (guint i = 0; i < G_N_ELEMENTS(names); i++) {
        json_array_append_new(methods, json_string(names[i]));
        json_array_append_new(descriptors, json_pack("{s:s,s:s}", "name", names[i], "scope", "operator.write"));
    }
    g_autoptr(json_t) hello = json_pack("{s:{s:s,s:[s]},s:{s:O,s:O}}",
        "auth", "role", "operator", "scopes", "operator.write", "features", "methods", methods,
        "methodDescriptors", descriptors);
    json_object_set_new(json_object_get(hello, "features"), "chatHistoryDelta", json_true());
    app_controller_fake_ready(c, gen, hello);
}

static void shutdown_and_free(AppController *c, Fake *f)
{
    app_controller_quit(c);
    Request *r;
    while ((r = g_queue_pop_head(&f->requests))) {
        g_assert_true(g_cancellable_is_cancelled(r->cancel));
        reply(r, NULL);
    }
    g_assert_cmpint(f->state, ==, APP_STOPPED);
    app_controller_free(c);
}

static void event(AppController *c, guint64 gen, const char *name, json_t *payload)
{
    g_autoptr(json_t) e = json_pack("{s:s,s:o}", "event", name, "payload", payload);
    app_controller_event(c, gen, e);
}

static json_t *history(const char *session, const char *text)
{
    return json_pack("{s:s,s:s,s:[{s:s,s:s}],s:s}", "sessionKey", session, "kind", "full",
                     "messages", "role", "assistant", "text", text, "deltaCursor", "cursor");
}

static void only_sensitive_acl_denial_suggests_authorization(void)
{
    Fake f = {0};
    AppController *c = app_controller_new_fake(enqueue, &f, observe, &f);
    ready(c, 1);
    app_controller_select(c, "fixture");
    const char *codes[] = {"METHOD_SCOPE_REQUIRED", "CONTROL_ADMIN_ACL_REQUIRED"};
    for (guint i = 0; i < G_N_ELEMENTS(codes); i++) {
        app_controller_send(c, "fixture", NULL);
        Request *r = take(&f, "agent");
        g_autoptr(json_t) envelope = json_pack("{s:b,s:{s:{s:s}}}", "ok", 0, "error", "details", "code", codes[i]);
        finish_reply(r, envelope);
        g_assert_cmpuint(f.acl_notices, ==, i);
    }
    shutdown_and_free(c, &f);
}

static void selection_fence(void)
{
    Fake f = {0};
    AppController *c = app_controller_new_fake(enqueue, &f, observe, &f);
    ready(c, 1);
    app_controller_select(c, "alpha");
    Request *old = take(&f, "chat.history");
    app_controller_select(c, "beta");
    app_controller_select(c, "alpha");
    Request *beta = take(&f, "chat.history");
    Request *alpha = take(&f, "chat.history");
    g_assert_true(g_cancellable_is_cancelled(old->cancel));
    g_assert_true(g_cancellable_is_cancelled(beta->cancel));
    reply(alpha, history("alpha", "current"));
    reply(old, history("alpha", "stale same session"));
    reply(beta, history("beta", "stale different session"));
    g_assert_cmpstr(app_string(json_array_get(app_controller_messages(c), 0), "text"), ==, "current");
    app_controller_send(c, "new turn", NULL);
    Request *send = take(&f, "agent");
    g_assert_cmpstr(app_string(send->params, "session_id"), ==, "alpha");
    app_controller_select(c, "beta");
    reply(send, NULL);
    g_assert_cmpuint(f.notices, ==, 0);
    shutdown_and_free(c, &f);
}

static json_t *approval(void)
{
    return json_pack("[{s:s,s:s,s:[s,s],s:I},{s:s,s:s,s:[s],s:I}]",
        "id", "a", "status", "pending", "allowedDecisions", "allow-once", "deny",
        "expiresAtMs", (json_int_t)(g_get_real_time()/1000 + 100000),
        "id", "a", "status", "pending", "allowedDecisions", "deny",
        "expiresAtMs", (json_int_t)(g_get_real_time()/1000 + 100000));
}

static void approval_restart(void)
{
    Fake f = {0};
    AppController *c = app_controller_new_fake(enqueue, &f, observe, &f);
    ready(c, 1);
    reply(take(&f, "exec.approval.list"), approval());
    g_assert_cmpuint(json_array_size(app_controller_approvals(c)), ==, 1);
    shutdown_and_free(c, &f);

    c = app_controller_new_fake(enqueue, &f, observe, &f);
    ready(c, 1);
    Request *before = take(&f, "exec.approval.list");
    event(c, 1, "exec.approval.resolved", json_object());
    reply(before, json_array()); /* overlap cannot certify empty */
    g_assert_null(app_controller_approvals(c));
    reply(take(&f, "exec.approval.list"), approval());
    g_assert_cmpuint(json_array_size(app_controller_approvals(c)), ==, 1);
    AppFence fence = app_controller_fence(c);
    app_controller_approve(c, fence, "a", "allow-always");
    reply(take(&f, "exec.approval.list"), approval());
    app_controller_approve(c, fence, "a", "allow-once");
    Request *decide = take(&f, "exec.approval.resolve");
    g_assert_null(app_controller_approvals(c));
    reply(decide, NULL);
    reply(take(&f, "exec.approval.list"), json_array());
    g_assert_cmpuint(f.notices, ==, 1);
    g_assert_cmpuint(json_array_size(app_controller_approvals(c)), ==, 0);
    shutdown_and_free(c, &f);
}

static void switch_during_decision(void)
{
    Fake f = {0};
    AppController *c = app_controller_new_fake(enqueue, &f, observe, &f);
    ready(c, 1);
    reply(take(&f, "exec.approval.list"), approval());
    AppFence previous = app_controller_fence(c);
    app_controller_approve(c, previous, "a", "deny");
    Request *mutation = take(&f, "exec.approval.resolve");
    app_controller_select(c, "other");
    g_assert_true(g_cancellable_is_cancelled(mutation->cancel));
    reply(mutation, NULL); /* No old-session notice or mutation replay. */
    g_assert_cmpuint(f.notices, ==, 0);
    g_autoptr(json_t) rows = approval();
    json_object_set_new(json_array_get(rows, 0), "expiresAtMs",
                        json_integer(g_get_real_time()/1000 - 1));
    json_array_remove(rows, 1);
    reply(take(&f, "exec.approval.list"), json_incref(rows));
    g_assert_cmpuint(json_array_size(app_controller_approvals(c)), ==, 0);
    app_controller_approve(c, previous, "a", "deny");
    for (GList *i = f.requests.head; i; i = i->next)
        g_assert_cmpstr(((Request *)i->data)->method, !=, "exec.approval.resolve");
    shutdown_and_free(c, &f);
}

static void questions_restart(void)
{
    Fake f = {0};
    AppController *c = app_controller_new_fake(enqueue, &f, observe, &f);
    ready(c, 1);
    g_autoptr(json_t) pending = json_pack("{s:[{s:s,s:s,s:I}]}", "questions", "id", "q",
        "status", "pending", "expiresAtMs", (json_int_t)(g_get_real_time()/1000 + 100000));
    reply(take(&f, "question.list"), json_incref(pending));
    AppFence old = app_controller_fence(c);
    ready(c, 1); /* a replacement client can reuse the same wire generation */
    reply(take(&f, "question.list"), json_incref(pending));
    g_autoptr(json_t) answers = json_pack("{s:[s]}", "choice", "yes");
    app_controller_answer(c, old, "q", answers);
    g_assert_cmpuint(json_array_size(app_controller_questions(c)), ==, 1);
    app_controller_answer(c, app_controller_fence(c), "q", answers);
    Request *r = take(&f, "question.resolve");
    g_assert_true(json_equal(json_object_get(json_object_get(r->params, "answers"), "answers"), answers));
    reply(r, json_pack("{s:s}", "status", "answered"));
    reply(take(&f, "question.list"), json_pack("{s:[]}", "questions"));
    g_assert_cmpuint(json_array_size(app_controller_questions(c)), ==, 0);
    shutdown_and_free(c, &f);
}

static void delta(AppController *c, guint64 g, int seq, const char *text, gboolean replace)
{
    event(c, g, "chat", json_pack("{s:s,s:s,s:s,s:i,s:s,s:b}", "sessionKey", "s", "runId", "r",
                                 "state", "delta", "seq", seq, "deltaText", text, "replace", replace));
}

static void streaming_and_quit(void)
{
    Fake f = {0};
    AppController *c = app_controller_new_fake(enqueue, &f, observe, &f);
    ready(c, 1);
    app_controller_select(c, "s");
    delta(c, 1, 1, "original", FALSE);
    delta(c, 1, 2, "", TRUE);
    delta(c, 1, 1, "duplicate", FALSE);
    g_assert_cmpstr(app_controller_preview(c)->text, ==, "");
    delta(c, 1, 3, "replacement", FALSE);
    g_assert_cmpstr(app_controller_preview(c)->text, ==, "replacement");
    ready(c, 2);
    g_assert_cmpstr(app_controller_run_status(c), ==, "Reply interrupted; checking history");
    delta(c, 1, 4, "old generation", FALSE);
    g_assert_null(app_controller_preview(c)->text);
    delta(c, 2, 1, "new generation", FALSE);
    g_assert_true(app_controller_busy(c));
    guint requests = f.requests.length;
    app_controller_quit(c);
    g_assert_cmpuint(f.requests.length, ==, requests); /* no implicit chat.abort or decision */
    delta(c, 2, 2, "late", FALSE);
    g_assert_null(app_controller_preview(c)->text);
    shutdown_and_free(c, &f);
}

static void private_bootstrap(void)
{
    g_autoptr(GError) error = NULL;
    g_autofree char *dir = g_dir_make_tmp("metiq-trust-XXXXXX", &error);
    g_assert_no_error(error);
    /* Darwin's TMPDIR and /var have aliases; use the physical path. */
    g_autoptr(GFile) file = g_file_new_for_path(dir);
    g_autofree char *path = g_build_filename(dir, "bootstrap.json", NULL);
    g_autofree char *link = g_build_filename(dir, "link.json", NULL);
    g_autofree char *uri = g_file_get_path(file);
#ifdef __APPLE__
    g_autofree char *physical = g_str_has_prefix(uri, "/var/") ? g_strconcat("/private", path, NULL) : g_strdup(path);
#else
    g_autofree char *physical = g_strdup(path);
#endif
    g_assert_true(g_file_set_contents_full(path, "{\"gateway_ws_token\":\"fixture\"}", -1, 0, 0600, &error));
    g_assert_no_error(error);
    g_autoptr(json_t) auth = app_local_bootstrap(physical, &error);
    g_assert_no_error(error);
    g_assert_cmpstr(app_string(auth, "token"), ==, "fixture");
    g_autoptr(GFile) symlink = g_file_new_for_path(link);
    g_assert_true(g_file_make_symbolic_link(symlink, path, NULL, &error));
    g_autoptr(json_t) rejected = app_local_bootstrap(link, &error);
    g_assert_null(rejected);
    g_assert_error(error, METIQ_ERROR, METIQ_ERROR_TRUST);
    g_clear_error(&error);
    g_assert_cmpint(g_chmod(path, 0644), ==, 0);
    rejected = app_local_bootstrap(physical, &error);
    g_assert_null(rejected);
    g_assert_error(error, METIQ_ERROR, METIQ_ERROR_TRUST);
    g_assert_cmpint(g_remove(link), ==, 0);
    g_assert_cmpint(g_remove(path), ==, 0);
    g_assert_cmpint(g_rmdir(dir), ==, 0);
}

static void connections_event_refresh(void)
{
    Fake f = {0};
    AppController *c = app_controller_new_fake(enqueue, &f, observe, &f);
    g_autoptr(json_t) hello = json_loads(
        "{\"auth\":{\"role\":\"operator\",\"scopes\":[\"operator.read\"]},"
        "\"features\":{\"methods\":[\"channels.status\",\"events.subscribe\"],"
        "\"events\":[\"channels.status.changed\"],\"methodDescriptors\":["
        "{\"name\":\"channels.status\",\"scope\":\"operator.read\"},"
        "{\"name\":\"events.subscribe\",\"scope\":\"operator.read\"}]}}", 0, NULL);
    g_assert_nonnull(hello);
    app_controller_fake_ready(c, 1, hello);
    g_assert_true(app_controller_connection_feature(c, "channels-live-status"));
    g_assert_false(app_controller_connection_feature(c, "channels-read")); /* no channels.list */
    Request *prior = take(&f, "channels.status");
    event(c, 1, "channels.status.changed", json_object());
    g_assert_true(g_queue_is_empty(&f.requests));
    reply(prior, json_pack("{s:i}", "revision", 1));
    g_assert_null(app_controller_connection_snapshot(c, "channels.status"));
    reply(take(&f, "channels.status"), json_pack("{s:i}", "revision", 2));
    g_assert_cmpint(json_integer_value(json_object_get(app_controller_connection_snapshot(c, "channels.status"), "revision")), ==, 2);
    event(c, 9, "channels.status.changed", json_object());
    g_assert_true(g_queue_is_empty(&f.requests));
    json_object_set_new(json_object_get(hello, "auth"), "scopes", json_pack("[s]", "operator.pairing"));
    app_controller_fake_ready(c, 2, hello);
    g_assert_false(app_controller_connection_feature(c, "channels-live-status"));
    g_assert_true(g_queue_is_empty(&f.requests));
    shutdown_and_free(c, &f);
}

static void OutboxWaitsForInitialSessions(void)
{
    Fake f = {0};
    AppController *c = app_controller_new_fake(enqueue, &f, observe, &f);
    ready(c, 1);
    Request *old = take(&f, "sessions.list");
    app_controller_refresh_outbox(c);
    g_assert_false(app_controller_sessions_current(c));
    ready(c, 2);
    reply(old, json_pack("{s:[]}", "sessions"));
    g_assert_false(app_controller_sessions_current(c));
    reply(take(&f, "sessions.list"), json_pack("{s:[]}", "sessions"));
    g_assert_true(app_controller_sessions_current(c));
    shutdown_and_free(c, &f);
}

static void OutboxOlderDaemonUsesLegacyComposer(void)
{
    g_assert_false(app_outbox_supported(TRUE, FALSE, TRUE));
    g_assert_false(app_outbox_supported(FALSE, TRUE, TRUE));
    g_assert_true(app_outbox_supported(TRUE, TRUE, TRUE));
    Fake f = {0};
    AppController *c = app_controller_new_fake(enqueue, &f, observe, &f);
    ready(c, 1);
    app_controller_select(c, "s");
    reply(take(&f, "chat.history"), history("s", "earlier"));
    app_controller_send(c, "online only", NULL);
    Request *send = take(&f, "agent");
    g_assert_cmpstr(app_string(send->params, "message"), ==, "online only");
    reply(send, json_pack("{s:s}", "run_id", "legacy-run"));
    shutdown_and_free(c, &f);
}

static void HistoryOlderPagePreservesCheckpoint(void)
{
    Fake f = {0};
    AppController *c = app_controller_new_fake(enqueue, &f, observe, &f);
    ready(c, 1);
    app_controller_select(c, "s");
    json_t *latest = history("s", "latest");
    json_object_set_new(latest, "olderCursor", json_string("older"));
    json_object_set_new(latest, "stateRevision", json_pack("{s:s}", "inFlightRun", "newest"));
    reply(take(&f, "chat.history"), latest);
    app_controller_load_older(c);
    Request *page = take(&f, "chat.history");
    g_assert_cmpstr(app_string(page->params, "beforeCursor"), ==, "older");
    g_assert_null(json_object_get(page->params, "cursor"));
    guint other_requests = g_queue_get_length(&f.requests);
    event(c, 1, "sessions.changed", json_object());
    event(c, 1, "sessions.changed", json_object());
    g_assert_cmpuint(g_queue_get_length(&f.requests), ==, other_requests);
    json_t *older = history("s", "older message");
    json_object_set_new(older, "deltaCursor", json_string("not-the-latest-cursor"));
    reply(page, older);
    Request *delta = take(&f, "chat.history");
    g_assert_cmpstr(app_string(delta->params, "cursor"), ==, "cursor");
    g_assert_cmpstr(app_string(json_object_get(delta->params, "knownState"), "inFlightRun"), ==, "newest");
    json_t *update = history("s", "new message");
    json_object_set_new(update, "kind", json_string("delta"));
    reply(delta, update);
    g_assert_cmpuint(json_array_size(app_controller_messages(c)), ==, 3);
    g_assert_cmpstr(app_string(json_array_get(app_controller_messages(c), 0), "text"), ==, "older message");
    g_assert_cmpuint(g_queue_get_length(&f.requests), ==, other_requests);
    shutdown_and_free(c, &f);
}

static void tool_cards(void)
{
    Fake f = {0};
    AppController *c = app_controller_new_fake(enqueue, &f, observe, &f);
    g_autoptr(json_t) hello = json_loads("{\"server\":{\"version\":\"v0.1.0-alpha.11\"},"
        "\"auth\":{\"role\":\"operator\",\"scopes\":[\"operator.read\"]},"
        "\"features\":{\"methods\":[\"events.subscribe\"],\"events\":[\"tool.start\",\"tool.progress\",\"tool.result\",\"tool.error\"],"
        "\"methodDescriptors\":[{\"name\":\"events.subscribe\",\"scope\":\"operator.read\"}]}}", 0, NULL);
    g_assert_nonnull(hello);
    app_controller_fake_ready(c, 1, hello);
    app_controller_select(c, "selected");
    g_autoptr(json_t) payload = json_pack("{s:s,s:s,s:s,s:s,s:s}", "session_id", "selected", "turn_id", "one",
        "tool_call_id", "call", "tool_name", "Example", "result", "done");
    event(c, 2, "tool.start", json_incref(payload));
    g_assert_null(app_controller_tools(c));
    event(c, 1, "tool.start", json_incref(payload));
    event(c, 1, "tool.result", json_incref(payload));
    event(c, 1, "tool.error", json_incref(payload));
    g_assert_cmpstr(app_string(json_array_get(app_controller_tools(c), 0), "state"), ==, "Finished");
    json_object_set_new(payload, "turn_id", json_string("two"));
    event(c, 1, "tool.error", json_incref(payload));
    g_assert_cmpuint(json_array_size(app_controller_tools(c)), ==, 2);
    app_controller_select(c, "other");
    g_assert_null(app_controller_tools(c));
    shutdown_and_free(c, &f);
}

int main(int argc, char **argv)
{
    g_test_init(&argc, &argv, NULL);
    g_test_add_func("/controller/HistoryOlderPagePreservesCheckpoint", HistoryOlderPagePreservesCheckpoint);
    g_test_add_func("/controller/OutboxWaitsForInitialSessions", OutboxWaitsForInitialSessions);
    g_test_add_func("/controller/OutboxOlderDaemonUsesLegacyComposer", OutboxOlderDaemonUsesLegacyComposer);
    g_test_add_func("/app/only-sensitive-acl-denial-suggests-authorization", only_sensitive_acl_denial_suggests_authorization);
    g_test_add_func("/app/selection-fence", selection_fence);
    g_test_add_func("/app/approval-restart", approval_restart);
    g_test_add_func("/app/questions-restart", questions_restart);
    g_test_add_func("/app/decision-selection-fence", switch_during_decision);
    g_test_add_func("/app/streaming-and-quit", streaming_and_quit);
    g_test_add_func("/app/tool-cards", tool_cards);
    g_test_add_func("/app/private-bootstrap", private_bootstrap);
    g_test_add_func("/app/ConnectionsEventRefresh", connections_event_refresh);
    return g_test_run();
}
