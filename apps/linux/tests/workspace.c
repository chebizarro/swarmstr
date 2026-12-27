/* Exercise the workspace callbacks and actual loopback clients. The fixture
 * withholds replies at deliberate wire barriers. The storage scenario runs
 * separately against a private Secret Service and XDG profile. */
#define _XOPEN_SOURCE 700
#include <libsoup/soup.h>
#include <unistd.h>
#include <glib/gstdio.h>
#include <libsecret/secret.h>
#include <sqlite3.h>
#include "desktop-storage-lifecycle.h"
#include "../src/app/workspace.c"
#include "surfaces/tasks.h"
#include "surfaces/memory.h"

typedef struct Peer {
    SoupServer *server;
    SoupWebsocketConnection *socket;
    struct Peer *terminal;
    gboolean terminal_only, terminal_open;
    json_t *profile;
    char *history_id, *subscribe_id;
    gboolean hold_subscription, pending_edit_fixture;
    json_t *subscribe_params;
    guint subscriptions, session_reads, closes, connects, redemptions, task_reads;
    guint memory_mode, memory_requests;
    const char *key;
    gboolean tenancy;
    guint submissions;
} Peer;

static void finished_steering_keeps_draft(void)
{
    DraftRequest request = { .run = "run-1", .key = "input-1" };
    g_autoptr(json_t) rejection = json_loads("{\"status\":\"rejected\",\"reason\":\"stale_run\","
        "\"runId\":\"run-1\",\"inputId\":\"input-1\",\"receiptPersisted\":false}", 0, NULL);
    gboolean accept = TRUE;
    g_assert_cmpstr(steering_disposition(SURFACE_OK, rejection, &request, &accept), ==, "Run already finished");
    g_assert_false(accept);
    json_object_set_new(rejection, "reason", json_string("target_ended"));
    g_assert_cmpstr(steering_disposition(SURFACE_OK, rejection, &request, &accept), ==, "Run already finished");
    g_assert_false(accept);
    json_object_set_new(rejection, "runId", json_string("different-run"));
    g_assert_cmpstr(steering_disposition(SURFACE_OK, rejection, &request, &accept), ==,
                    "Steering was not confirmed. The draft was kept.");
    g_assert_false(accept);
}

static void send_json(Peer *p, json_t *value)
{
    g_autofree char *wire = json_dumps(value, JSON_COMPACT);
    json_decref(value);
    soup_websocket_connection_send_text(p->socket, wire);
}

static void respond(Peer *p, const char *id, json_t *payload)
{
    send_json(p, json_pack("{s:s,s:s,s:b,s:o}", "type", "res", "id", id, "ok", 1, "payload", payload));
}

static void history_reply(Peer *p, const char *text)
{
    respond(p, p->history_id, json_pack("{s:s,s:s,s:s,s:[{s:s,s:s}]}",
        "kind", "full", "sessionKey", "shared", "deltaCursor", "fixture", "messages",
        "role", "assistant", "text", text));
    g_clear_pointer(&p->history_id, g_free);
}

static void push_sessions(Peer *p)
{
    send_json(p, json_pack("{s:s,s:s,s:{}}", "type", "event", "event", "sessions.changed", "payload"));
}

static void request(SoupWebsocketConnection *socket G_GNUC_UNUSED, gint type, GBytes *bytes, gpointer data)
{
    Peer *p = data;
    g_assert_cmpint(type, ==, SOUP_WEBSOCKET_DATA_TEXT);
    gsize size;
    const char *raw = g_bytes_get_data(bytes, &size);
    g_autoptr(json_t) req = json_loadb(raw, size, 0, NULL);
    const char *id = app_string(req, "id");
    const char *method = app_string(req, "method");
    g_assert_nonnull(method);
    g_assert_nonnull(id);
    if (!strcmp(method, "connect")) {
        p->connects++;
        const json_t *auth = json_object_get(json_object_get(req, "params"), "auth");
        gboolean redeeming = app_string(auth, "bootstrapToken") != NULL;
        if (redeeming) {
            p->redemptions++;
            g_assert_cmpstr(app_string(auth, "bootstrapToken"), ==, "fixture-code");
            g_assert_null(app_string(auth, "token"));
        }
        const char *methods[] = {"events.subscribe", "sessions.list", "chat.history", "tasks.get", "tasks.update"};
        g_autoptr(json_t) names = json_array(), descriptors = json_array();
        for (guint i = 0; i < G_N_ELEMENTS(methods); i++) {
            json_array_append_new(names, json_string(methods[i]));
            json_array_append_new(descriptors, json_pack("{s:s,s:s}", "name", methods[i], "scope", "operator.read"));
        }
        if (p->pending_edit_fixture) {
            json_array_append_new(names, json_string("tasks.list"));
            json_array_append_new(descriptors, json_pack("{s:s,s:s}", "name", "tasks.list", "scope", "operator.read"));
        }
        if (p->memory_mode) {
            json_array_append_new(names, json_string("memory.list"));
            json_array_append_new(descriptors, json_pack("{s:s,s:s}", "name", "memory.list", "scope", "operator.read"));
        }
        if (p->tenancy) {
            json_array_append_new(names, json_string("agents.list"));
            json_array_append_new(names, json_string("agent"));
            json_array_append_new(names, json_string("sessions.create"));
            json_array_append_new(descriptors, json_pack("{s:s,s:s}", "name", "agents.list", "scope", "operator.read"));
            json_array_append_new(descriptors, json_pack("{s:s,s:s}", "name", "agent", "scope", "operator.write"));
            json_array_append_new(descriptors, json_pack("{s:s,s:s}", "name", "sessions.create", "scope", "operator.admin"));
        }
        if (p->terminal_only) {
            const MetiqDesktopFeatureRule *feature = app_surface_feature(METIQ_DESKTOP_FEATURE_terminal_native);
            for (const char *const *name = feature->methods; *name; name++) {
                json_array_append_new(names, json_string(*name));
                json_array_append_new(descriptors, json_pack("{s:s,s:s}", "name", *name, "scope", "operator.admin"));
            }
        }
        json_t *hello = json_pack("{s:s,s:i,s:{s:s,s:s},s:{s:[s,s,s],s:O,s:O},s:{s:s,s:[s,s]},"
            "s:{s:n,s:n,s:{s:i,s:i},s:i},s:{s:i,s:i,s:i}}",
            "type", "hello-ok", "protocol", 4, "server", "connId", "fixture", "version", p->terminal_only ? "v0.1.0-alpha.11.w99" : p->pending_edit_fixture ? "v0.1.0-alpha.11.w76" : p->tenancy ? "v0.1.0-alpha.11.w74" : "fixture",
            "features", "events", "chat", "sessions.changed", "task", "methods", names, "methodDescriptors", descriptors,
            "auth", "role", "operator", "scopes", "operator.write", "operator.admin",
            "snapshot", "presence", "health", "stateVersion", "presence", 0, "health", 0, "uptimeMs", 0,
            "policy", "maxPayload", 1 << 20, "maxBufferedBytes", 1 << 20, "tickIntervalMs", 30000);
        if (p->terminal_only) {
            json_t *events = json_object_get(json_object_get(hello, "features"), "events");
            json_array_append_new(events, json_string("terminal.data"));
            json_array_append_new(events, json_string("terminal.exit"));
        }
        if (p->memory_mode)
            json_array_append_new(json_object_get(json_object_get(hello, "features"), "events"), json_string("memory.changed"));
        if (redeeming) json_object_set_new(json_object_get(hello, "auth"), "deviceToken", json_string("fixture-device-token"));
        respond(p, id, hello);
    } else if (!strcmp(method, "events.subscribe")) {
        json_t *params = json_object_get(req, "params");
        if (p->terminal_only || p->terminal)
            g_assert_cmpint(app_contains(json_object_get(params, "events"), "terminal.data"), ==, p->terminal_only);
        p->subscriptions++;
        if (app_contains(json_object_get(params, "events"), "memory.changed")) {
            p->memory_requests++;
            if (p->memory_mode == 2) {
                send_json(p, json_pack("{s:s,s:s,s:b,s:{s:s,s:s}}", "type", "res", "id", id, "ok", FALSE, "error",
                    "code", "INVALID_REQUEST", "message", "memory subscription not allowed"));
                return;
            }
        }
        if (p->hold_subscription) {
            p->subscribe_id = g_strdup(id);
            p->subscribe_params = json_incref(params);
        } else respond(p, id, json_incref(params));
    } else if (!strcmp(method, "tasks.get") && p->pending_edit_fixture) {
        g_assert_cmpstr(app_string(json_object_get(req, "params"), "task_id"), ==, "fixture-task");
        p->task_reads++;
        respond(p, id, json_pack("{s:{s:s,s:i,s:s}}", "task", "task_id", "fixture-task", "revision", 1, "title", "Before"));
    } else if (p->terminal_only) {
        if (!strcmp(method, "agents.list")) {
            respond(p, id, json_pack("{s:[]}", "agents"));
        } else if (!strcmp(method, "terminal.list")) {
            respond(p, id, json_pack("{s:[s],s:[],s:s}", "encodings", "base64", "sessions", "user", "fixture"));
        } else if (!strcmp(method, "terminal.open")) {
            g_assert_cmpuint(p->subscriptions, ==, 1);
            g_assert_cmpstr(app_string(json_object_get(req, "params"), "encoding"), ==, "base64");
            p->terminal_open = TRUE; /* Deliberately withhold the reply. */
        } else g_error("Unexpected terminal request: %s", method);
    } else if (!strcmp(method, "sessions.list")) {
        g_assert_cmpuint(p->subscriptions, >, 0);
        p->session_reads++;
        respond(p, id, json_pack("{s:[{s:s,s:s}]}", "sessions", "key", p->key, "agentId", "alpha"));
    } else if (!strcmp(method, "chat.history")) {
        g_assert_cmpuint(p->subscriptions, >, 0);
        g_assert_null(p->history_id);
        g_assert_cmpstr(app_string(json_object_get(req, "params"), "sessionKey"), ==, "shared");
        p->history_id = g_strdup(id);
    } else if (!strcmp(method, "agents.list") && p->tenancy) {
        respond(p, id, json_pack("{s:[{s:s,s:s}]}", "agents", "agent_id", "beta", "name", "Beta"));
    } else if (!strcmp(method, "agent") && p->tenancy) {
        const json_t *params = json_object_get(req, "params");
        g_assert_cmpstr(app_string(params, "agent_id"), ==, "alpha");
        g_assert_cmpstr(app_string(params, "session_id"), ==, "shared");
        g_assert_cmpstr(app_string(params, "message"), ==, "bound draft");
        p->submissions++;
        respond(p, id, json_pack("{s:s}", "run_id", "fixture-run"));
    } else g_error("Unexpected request: %s", method);
}

static void peer_closed(SoupWebsocketConnection *socket G_GNUC_UNUSED, gpointer data)
{
    ((Peer *)data)->closes++;
}

static void accept_peer(SoupServer *server G_GNUC_UNUSED, SoupServerMessage *msg G_GNUC_UNUSED,
                        const char *path G_GNUC_UNUSED, SoupWebsocketConnection *socket, gpointer data)
{
    Peer *p = data;
    if (p->terminal && p->socket) {
        p = p->terminal;
        g_assert_null(p->socket);
    }
    g_set_object(&p->socket, socket);
    g_signal_connect(socket, "message", G_CALLBACK(request), p);
    g_signal_connect(socket, "closed", G_CALLBACK(peer_closed), p);
    send_json(p, json_pack("{s:s,s:s,s:{s:s,s:i}}", "type", "event", "event", "connect.challenge",
                           "payload", "nonce", "fixture-nonce", "ts", 1));
}

static void peer_init(Peer *p, const char *key)
{
    p->key = key;
    p->server = soup_server_new(NULL, NULL);
    soup_server_add_websocket_handler(p->server, "/ws", NULL, NULL, accept_peer, p, NULL);
    g_autoptr(GError) err = NULL;
    g_assert_true(soup_server_listen_local(p->server, 0, SOUP_SERVER_LISTEN_IPV4_ONLY, &err));
    GSList *uris = soup_server_get_uris(p->server);
    g_autofree char *endpoint = g_strdup_printf("ws://127.0.0.1:%d/ws", g_uri_get_port(uris->data));
    g_slist_free_full(uris, (GDestroyNotify)g_uri_unref);
    p->profile = app_local_profile(endpoint);
    g_assert_nonnull(p->profile);
}

static void peer_clear(Peer *p)
{
    g_clear_object(&p->socket);
    g_clear_object(&p->server);
    json_decref(p->profile);
    g_free(p->history_id);
    g_free(p->subscribe_id);
    json_decref(p->subscribe_params);
}

static gchar *fixture_load(gpointer data G_GNUC_UNUSED, const gchar *profile G_GNUC_UNUSED,
                          const gchar *slot, GCancellable *cancel, GError **error)
{
    if (g_cancellable_set_error_if_cancelled(cancel, error)) return NULL;
    return g_strdup(!strcmp(slot, "seed") ?
        "2a00000000000000000000000000000000000000000000000000000000000000" : "fixture-device-token");
}

static gboolean deadline(gpointer what)
{
    g_error("No event for %s", (const char *)what);
    return G_SOURCE_REMOVE;
}

#define AWAIT(condition) do { \
    guint timer = g_timeout_add_seconds(5, deadline, #condition); \
    while (!(condition)) g_main_context_iteration(NULL, TRUE); \
    g_source_remove(timer); \
} while (0)

static gboolean fixture_store(gpointer data G_GNUC_UNUSED, const gchar *profile G_GNUC_UNUSED,
                              const gchar *slot G_GNUC_UNUSED, const gchar *value G_GNUC_UNUSED,
                              GCancellable *cancel G_GNUC_UNUSED, GError **error G_GNUC_UNUSED)
{
    g_error("The workspace fixture must not write credentials");
    return FALSE;
}

static WorkspaceWindow *open_fixture(Desktop *d)
{
    d->vault = metiq_vault_new(fixture_load, fixture_store, NULL, NULL);
    static guint instance;
    g_autofree char *id = g_strdup_printf("org.metiq.WorkspaceTest.Instance%u", ++instance);
    d->app = adw_application_new(id, G_APPLICATION_NON_UNIQUE);
    g_autoptr(GError) error = NULL;
    g_application_register(G_APPLICATION(d->app), NULL, &error);
    g_assert_no_error(error);
    workspace_install_actions(d);
    workspace_open(d);
    return d->workspace;
}

static void clear_fixture(Desktop *d)
{
    quit(d->workspace);
    AWAIT(daemon_contexts_stopped(d->contexts));
    workspace_free(d->workspace);
    daemon_contexts_free(d->contexts);
    metiq_vault_unref(d->vault);
    metiq_profile_store_free(d->store);
    g_ptr_array_unref(d->rows);
    g_object_unref(d->app);
}

static AppController *activate_peer(WorkspaceWindow *w, Peer *p)
{
    connect_profile(w, p->profile, NULL, FALSE);
    AppController *c = controller(w);
    AWAIT(app_controller_state(c) == APP_READY && app_controller_sessions(c));
    return c;
}

static void optional_memory_subscription(gconstpointer mode)
{
    Desktop d = {0};
    WorkspaceWindow *w = open_fixture(&d);
    Peer p = {.memory_mode = GPOINTER_TO_UINT(mode)};
    peer_init(&p, "memory-events");
    activate_peer(w, &p);
    g_assert_cmpuint(p.memory_requests, ==, 1);
    g_assert_cmpuint(p.subscriptions, ==, p.memory_mode == 2 ? 2 : 1);
    g_assert_cmpuint(p.connects, ==, 1);
    clear_fixture(&d);
    peer_clear(&p);
}

static const char *first_session(AppController *c)
{
    return app_string(json_array_get(json_object_get(app_controller_sessions(c), "sessions"), 0), "key");
}

static void multi_daemon_late_reply_fence(void)
{
    Desktop d = {0};
    WorkspaceWindow *w = open_fixture(&d);
    Peer a = {0}, b = {0};
    peer_init(&a, "alpha");
    peer_init(&b, "beta");
    AppController *ac = activate_peer(w, &a);
    select_session(w, "shared", NULL);
    AWAIT(a.history_id);
    gtk_editable_set_text(GTK_EDITABLE(UI(w, "message")), "alpha draft");
    AppController *bc = activate_peer(w, &b);
    g_assert_cmpstr(gtk_editable_get_text(GTK_EDITABLE(UI(w, "message"))), ==, "");
    g_assert_true(ac != bc);
    select_session(w, "shared", NULL);
    AWAIT(b.history_id);
    history_reply(&b, "Only beta");
    AWAIT(app_controller_messages(bc));
    history_reply(&a, "Late alpha");
    a.key = "alpha-after-switch";
    push_sessions(&a); /* Later same-socket event is the receipt barrier. */
    AWAIT(!g_strcmp0(first_session(ac), a.key));
    g_assert_null(app_controller_messages(ac));
    g_assert_cmpstr(app_string(json_array_get(app_controller_messages(bc), 0), "text"), ==, "Only beta");
    g_assert_true(controller(w) == bc);
    g_assert_cmpstr(w->session, ==, "shared");
    g_assert_cmpint(app_controller_state(ac), ==, APP_READY);
    g_assert_cmpuint(a.subscriptions, ==, 1);
    g_assert_cmpuint(b.subscriptions, ==, 1);
    g_assert_true(activate_peer(w, &a) == ac);
    g_assert_cmpuint(a.subscriptions, ==, 1);
    g_assert_cmpuint(a.closes + b.closes, ==, 0);
    clear_fixture(&d);
    AWAIT(a.closes == 1 && b.closes == 1);
    peer_clear(&a);
    peer_clear(&b);
}

static GtkWidget *find_button(GtkWidget *tree, const char *label)
{
    if (GTK_IS_BUTTON(tree) && !g_strcmp0(gtk_button_get_label(GTK_BUTTON(tree)), label)) return tree;
    for (GtkWidget *child = gtk_widget_get_first_child(tree); child; child = gtk_widget_get_next_sibling(child)) {
        GtkWidget *match = find_button(child, label);
        if (match) return match;
    }
    return NULL;
}

static void terminal_chunks(Peer *p, int first, int last)
{
    for (int offset = first; offset <= last; offset++)
        send_json(p, json_pack("{s:s,s:s,s:{s:s,s:s,s:i}}", "type", "event", "event", "terminal.data",
            "payload", "sessionId", "fixture-terminal", "dataBase64", "eA==", "offset", offset));
}

static void TerminalFloodDoesNotDropChat(void)
{
    Desktop d = {0};
    WorkspaceWindow *w = open_fixture(&d);
    Peer term = {.terminal_only = TRUE}, chat = {.terminal = &term};
    peer_init(&chat, "shared");
    AppController *c = activate_peer(w, &chat);
    navigate(w, METIQ_DESKTOP_ROUTE_workspace, TRUE);
    gtk_notebook_set_current_page(GTK_NOTEBOOK(w->workspace_tabs), 1);
    GtkWidget *open = find_button(w->terminal, "_Open Terminal");
    g_assert_nonnull(open);
    AWAIT(gtk_widget_get_sensitive(open));
    g_assert_true(chat.socket != term.socket);
    g_signal_emit_by_name(open, "clicked");
    AWAIT(term.terminal_open);

    terminal_chunks(&term, 1, 16);
    app_controller_select(c, "shared");
    AWAIT(chat.history_id);
    history_reply(&chat, "Chat during terminal stream");
    AWAIT(app_controller_messages(c));
    g_assert_cmpstr(app_string(json_array_get(app_controller_messages(c), 0), "text"), ==, "Chat during terminal stream");
    g_assert_cmpuint(term.closes, ==, 0);

    // The open reply is still pending: exceed the native early-output limit.
    // The peer never closes the socket itself.
    terminal_chunks(&term, 17, 33);
    AWAIT(term.closes == 1);
    chat.key = "after-terminal-overflow";
    push_sessions(&chat);
    AWAIT(!g_strcmp0(first_session(c), chat.key));
    g_assert_cmpint(app_controller_state(c), ==, APP_READY);
    g_assert_cmpuint(chat.closes, ==, 0);
    g_assert_cmpuint(chat.connects, ==, 1);
    g_assert_cmpuint(chat.subscriptions, ==, 1);

    clear_fixture(&d);
    g_clear_object(&term.socket);
    peer_clear(&chat);
}

static void AgentSwitchDoesNotRetargetDraft(void)
{
    Desktop d = {0};
    WorkspaceWindow *w = open_fixture(&d);
    Peer p = {.tenancy = TRUE};
    peer_init(&p, "shared");
    AppController *c = activate_peer(w, &p);
    select_session(w, "shared", NULL);
    AWAIT(p.history_id);
    history_reply(&p, "Fixture history");
    AWAIT(app_controller_messages(c));
    gtk_editable_set_text(GTK_EDITABLE(UI(w, "message")), "bound draft");
    AWAIT(find_button(w->agent_picker, "Beta (beta)"));
    g_signal_emit_by_name(find_button(w->agent_picker, "Beta (beta)"), "clicked");
    g_assert_cmpstr(gtk_editable_get_text(GTK_EDITABLE(UI(w, "message"))), ==, "bound draft");
    g_assert_cmpstr(w->session_agent, ==, "alpha");
    g_assert_true(allows(w, METIQ_DESKTOP_FEATURE_legacy_composer));
    g_assert_false(app_controller_busy(c));
    g_assert_true(g_action_group_get_action_enabled(G_ACTION_GROUP(d.app), "send"));
    g_action_group_activate_action(G_ACTION_GROUP(d.app), "send", NULL);
    AWAIT(p.submissions == 1);
    g_assert_null(find_button(w->tenancy, "Switch User"));
    g_assert_false(g_action_group_has_action(G_ACTION_GROUP(d.app), "switch-user"));
    clear_fixture(&d);
    peer_clear(&p);
}

static void window_close_keeps_subscriptions(void)
{
    Desktop d = {0};
    WorkspaceWindow *w = open_fixture(&d);
    Peer p = {0};
    peer_init(&p, "initial");
    AppController *c = activate_peer(w, &p);
    gtk_window_close(w->window);
    g_assert_true(gtk_widget_get_visible(GTK_WIDGET(w->window))); // no tray: stays on the taskbar
    p.key = "received-without-active-window";
    push_sessions(&p);
    AWAIT(!g_strcmp0(first_session(c), p.key));
    workspace_open(&d);
    g_assert_true(gtk_widget_get_visible(GTK_WIDGET(w->window)));
    g_assert_cmpuint(p.subscriptions, ==, 1);
    clear_fixture(&d);
    AWAIT(p.closes == 1);
    peer_clear(&p);
}

static void quit_drains_contexts(void)
{
    Desktop d = {0};
    WorkspaceWindow *w = open_fixture(&d);
    Peer a = {0}, b = {0};
    peer_init(&a, "alpha");
    peer_init(&b, "beta");
    activate_peer(w, &a);
    activate_peer(w, &b);
    select_session(w, "shared", NULL);
    AWAIT(b.history_id);
    quit(w);
    g_assert_false(daemon_contexts_stopped(d.contexts));
    g_assert_true(d.held);
    AWAIT(daemon_contexts_stopped(d.contexts));
    g_assert_false(d.held);
    AWAIT(a.closes == 1 && b.closes == 1);
    clear_fixture(&d);
    peer_clear(&a);
    peer_clear(&b);
}

static void reconnect_resumes_after_network_event(void)
{
    Desktop d = {0};
    WorkspaceWindow *w = open_fixture(&d);
    Peer p = {0};
    peer_init(&p, "before");
    AppController *c = activate_peer(w, &p);
    guint64 generation = app_controller_fence(c).generation;
    soup_websocket_connection_close(p.socket, SOUP_WEBSOCKET_CLOSE_GOING_AWAY, "fixture link lost");
    AWAIT(app_controller_state(c) == APP_RECONNECTING);
    p.key = "after";
    g_signal_emit_by_name(g_network_monitor_get_default(), "network-changed", TRUE);
    AWAIT(!g_strcmp0(first_session(c), p.key));
    g_assert_cmpuint(p.subscriptions, ==, 2);
    g_assert_cmpuint(app_controller_fence(c).generation, >, generation);
    app_controller_disconnect(c);
    AWAIT(p.closes == 2);
    g_signal_emit_by_name(g_network_monitor_get_default(), "network-changed", TRUE);
    g_assert_cmpint(app_controller_state(c), ==, APP_DISCONNECTED);
    clear_fixture(&d);
    peer_clear(&p);
}

static void staged(SurfaceStatus status, const json_t *result, gpointer data)
{
    g_assert_cmpint(status, ==, SURFACE_OK);
    g_assert_true(json_is_true(json_object_get(result, "pending")));
    *(gboolean *)data = TRUE;
}

static void pending_review_after_automatic_reconnect(void)
{
    g_assert_cmpstr(g_getenv("METIQ_PRIVATE_SIGNER_TEST"), ==, "1");
    g_autoptr(GError) error = NULL;
    g_autoptr(SecretService) service = secret_service_get_sync(SECRET_SERVICE_OPEN_SESSION, NULL, &error);
    g_assert_no_error(error);
    g_autoptr(SecretCollection) collection = secret_collection_for_alias_sync(service,
        SECRET_COLLECTION_SESSION, 0, NULL, &error);
    g_assert_no_error(error);
    g_assert_nonnull(collection);
    g_assert_true(secret_service_set_alias_sync(service, SECRET_COLLECTION_DEFAULT, collection, NULL, &error));
    g_assert_no_error(error);

    Desktop d = {0};
    WorkspaceWindow *w = open_fixture(&d);
    GtkWidget *window = GTK_WIDGET(w->window);
    Peer p = {.pending_edit_fixture = TRUE};
    peer_init(&p, "pending-edit-fixture");
    g_assert_true(metiq_storage_set_choice(p.profile, TRUE));
    AppController *c = activate_peer(w, &p);
    AWAIT(app_controller_pending_rows(c));
    g_assert_null(g_object_get_data(G_OBJECT(window), "pending-review-dialog"));

    p.hold_subscription = TRUE;
    soup_websocket_connection_close(p.socket, SOUP_WEBSOCKET_CLOSE_GOING_AWAY, "fixture link lost");
    AWAIT(app_controller_state(c) == APP_RECONNECTING);
    g_signal_emit_by_name(g_network_monitor_get_default(), "network-changed", TRUE);
    AWAIT(p.subscribe_id);
    g_assert_true(app_controller_offline_editor(c));
    g_autoptr(json_t) args = json_pack("{s:s,s:i,s:{s:s},s:{s:s}}", "task_id", "fixture-task", "base", 1,
        "originals", "title", "Before", "changes", "title", "Draft");
    gboolean saved = FALSE;
    app_controller_edit(c, EDIT_STAGE, args, staged, &saved);
    AWAIT(saved);
    g_assert_null(g_object_get_data(G_OBJECT(window), "pending-review-dialog"));

    p.hold_subscription = FALSE;
    respond(&p, p.subscribe_id, g_steal_pointer(&p.subscribe_params));
    AdwAlertDialog *dialog = NULL;
    AWAIT((dialog = g_object_get_data(G_OBJECT(window), "pending-review-dialog")));
    g_assert_cmpuint(p.subscriptions, ==, 2);
    g_assert_cmpuint(p.task_reads, ==, 1);
    g_assert_cmpstr(adw_alert_dialog_get_heading(dialog), ==, "Review Pending Edits");
    g_assert_cmpstr(app_string(json_array_get(app_controller_pending_rows(c), 0), "state"), ==, "draft");
    pending_edit_close(window);
    // A duplicate rows notification from this connection must not reopen the dialog.
    change(c, APP_PENDING_EDITS, NULL, w);
    g_assert_null(g_object_get_data(G_OBJECT(window), "pending-review-dialog"));

    soup_websocket_connection_close(p.socket, SOUP_WEBSOCKET_CLOSE_GOING_AWAY, "fixture link lost again");
    AWAIT(app_controller_state(c) == APP_RECONNECTING);
    g_signal_emit_by_name(g_network_monitor_get_default(), "network-changed", TRUE);
    AWAIT(g_object_get_data(G_OBJECT(window), "pending-review-dialog"));
    g_assert_cmpuint(p.subscriptions, ==, 3);
    g_assert_cmpuint(p.task_reads, ==, 2);
    g_assert_cmpstr(app_string(json_array_get(app_controller_pending_rows(c), 0), "state"), ==, "draft");
    clear_fixture(&d);
    g_assert_cmpint(metiq_storage_purge(p.profile, NULL), ==, SQLITE_OK);
    peer_clear(&p);
}

static gboolean has_visible_label(GtkWidget *tree, const char *text)
{
    if (!gtk_widget_get_visible(tree)) return FALSE;
    if (GTK_IS_LABEL(tree) && !g_strcmp0(gtk_label_get_text(GTK_LABEL(tree)), text)) return TRUE;
    for (GtkWidget *child = gtk_widget_get_first_child(tree); child; child = gtk_widget_get_next_sibling(child))
        if (has_visible_label(child, text)) return TRUE;
    return FALSE;
}

static void profile_commands_are_named(void)
{
    Desktop d = {0};
    WorkspaceWindow *w = open_fixture(&d);
    GtkPopover *popover = gtk_menu_button_get_popover(GTK_MENU_BUTTON(UI(w, "profiles")));
    const char *labels[] = {"Add Daemon…", "Pair Selected Daemon…", "Reconnect", "Refresh Outbox", "Disconnect"};
    GtkWidget *row = gtk_widget_get_first_child(gtk_popover_get_child(popover));
    for (guint i = 0; i < G_N_ELEMENTS(labels); i++, row = gtk_widget_get_next_sibling(row)) {
        g_assert_true(GTK_IS_BUTTON(row));
        gtk_test_accessible_assert_property(row, GTK_ACCESSIBLE_PROPERTY_LABEL, labels[i]);
    }
    g_assert_null(row);
    clear_fixture(&d);
}

static void policy_close_does_not_suggest_acl_changes(void)
{
    Desktop d = {0};
    Peer p = {0};
    peer_init(&p, "initial");
    WorkspaceWindow *w = open_fixture(&d);
    g_ptr_array_add(d.rows, json_incref(p.profile));
    AppController *c = activate_peer(w, &p);
    soup_websocket_connection_close(p.socket, SOUP_WEBSOCKET_CLOSE_POLICY_VIOLATION, "repeated unauthorized requests");
    AWAIT(app_controller_state(c) == APP_DENIED);
    const char *title = adw_banner_get_title(ADW_BANNER(UI(w, "banner")));
    g_assert_cmpstr(title, ==, "The daemon closed the connection after repeated denied requests.");
    g_assert_null(strstr(title, "Gateway Device Key"));
    g_assert_cmpstr(adw_banner_get_button_label(ADW_BANNER(UI(w, "banner"))), ==, "Reconnect");
    clear_fixture(&d);
    peer_clear(&p);
}

static void workspace_routes_and_focus(void)
{
    Desktop d = {0};
    WorkspaceWindow *w = open_fixture(&d);
    GtkWidget *window = GTK_WIDGET(w->window);
    GtkListBox *list = GTK_LIST_BOX(UI(w, "sections"));
    AdwNavigationSplitView *split = ADW_NAVIGATION_SPLIT_VIEW(UI(w, "split"));
    gtk_window_set_default_size(w->window, 420, 560);
    AWAIT(adw_navigation_split_view_get_collapsed(split));
    g_assert_cmpint(gtk_widget_get_width(window), <=, 600);
    for (guint i = 0; metiq_desktop_routes[i]; i++) {
        GtkListBoxRow *row = gtk_list_box_get_row_at_index(list, i);
        adw_navigation_split_view_set_show_content(split, FALSE);
        AWAIT(gtk_widget_get_mapped(GTK_WIDGET(row)));
        g_assert_true(gtk_widget_grab_focus(GTK_WIDGET(row)));
        gtk_test_accessible_assert_property(row, GTK_ACCESSIBLE_PROPERTY_LABEL, section_title(metiq_desktop_routes[i]));
        g_assert_true(gtk_widget_activate(GTK_WIDGET(row)));
        g_assert_cmpstr(gtk_stack_get_visible_child_name(GTK_STACK(UI(w, "workspace_pages"))), ==, metiq_desktop_routes[i]);
        g_assert_true(adw_navigation_split_view_get_show_content(split));
    }
    Peer p = {0};
    peer_init(&p, "initial");
    AppController *c = activate_peer(w, &p);
    g_assert_true(app_controller_allows(c, METIQ_DESKTOP_METHOD_tasks_update));
    g_assert_false(allows(w, METIQ_DESKTOP_FEATURE_task_edit));
    navigate(w, METIQ_DESKTOP_ROUTE_tasks, TRUE);
    GtkWidget *page = gtk_stack_get_visible_child(GTK_STACK(UI(w, "workspace_pages")));
    GtkWidget *tasks = g_object_get_data(G_OBJECT(page), "tasks-page");
    g_assert_nonnull(tasks);
    g_assert_true(has_visible_label(tasks, "Unavailable on this connection"));
    GtkWidget *create = find_button(tasks, "New Task…");
    g_assert_nonnull(create);
    g_assert_false(gtk_widget_get_visible(create));
    clear_fixture(&d);
    AWAIT(p.closes == 1);
    peer_clear(&p);
}

static void remote_never_reads_local_bootstrap(void)
{
    g_autofree char *file = NULL;
    int fd = g_file_open_tmp("metiq-bootstrap-XXXXXX", &file, NULL);
    const char fixture[] = "{\"gateway_ws_token\":\"local-only\"}";
    g_assert_cmpint(fd, >=, 0);
    g_assert_cmpint(write(fd, fixture, sizeof fixture - 1), ==, sizeof fixture - 1);
    g_assert_cmpint(close(fd), ==, 0);
    g_autofree char *path = realpath(file, NULL);
    g_assert_nonnull(path);
    g_autoptr(json_t) local = app_local_profile("ws://127.0.0.1:1/");
    g_autoptr(json_t) remote = app_gateway_profile(APP_TRANSPORT_WSS, "wss://127.0.0.1:1/");
    g_autoptr(json_t) local_auth = app_pairing_auth(local, path, "", NULL);
    g_assert_cmpstr(app_string(local_auth, "token"), ==, "local-only");
    g_autoptr(GError) error = NULL;
    g_assert_null(app_pairing_auth(remote, path, "", &error));
    g_assert_error(error, METIQ_ERROR, METIQ_ERROR_UNPAIRED);
    g_autoptr(json_t) code = app_pairing_auth(remote, path, "fixture-code", NULL);
    g_assert_cmpstr(app_string(code, "bootstrapToken"), ==, "fixture-code");
    g_assert_null(app_string(code, "token"));
    g_assert_cmpint(unlink(path), ==, 0);
}

static void ignore_change(AppController *c, AppChange which, const gchar *detail, gpointer data);

static gchar *unexpected_fips_vault_read(gpointer data G_GNUC_UNUSED, const gchar *slot G_GNUC_UNUSED,
                                        const gchar *key G_GNUC_UNUSED, GCancellable *cancel G_GNUC_UNUSED,
                                        GError **error G_GNUC_UNUSED)
{
    g_assert_not_reached();
}

static gboolean unexpected_fips_vault_write(gpointer data G_GNUC_UNUSED, const gchar *slot G_GNUC_UNUSED,
                                            const gchar *key G_GNUC_UNUSED, const gchar *value G_GNUC_UNUSED,
                                            GCancellable *cancel G_GNUC_UNUSED, GError **error G_GNUC_UNUSED)
{
    g_assert_not_reached();
}

static void fips_stops_before_transport(void)
{
    const char *peer = "npub10xlxvlhemja6c4dqv22uapctqupfhlxm9h8z3k2e72q4k9hcz7vqpkge6d";
    g_autoptr(json_t) row = app_local_profile("ws://127.0.0.1:1/ws");
    json_object_set_new(row, "transport", json_string("fips"));
    json_object_set_new(row, "peer_pubkey", json_string(peer));
    MetiqVault *vault = metiq_vault_new(unexpected_fips_vault_read, unexpected_fips_vault_write, NULL, NULL);
    AppController *c = app_controller_new(vault, ignore_change, NULL);
    const char *endpoints[] = {"ws://[fd13:2f39:a98c:31ba:addb:a652:5f5d:43f2]:1339/ws",
        "ws://[fd01:35da:2f8a:cf7b:9e30:9093:9432:e476]:1339/ws", "ws://[::1]:1339/ws"};
    for (guint i = 0; i < G_N_ELEMENTS(endpoints); i++) {
        json_object_set_new(row, "endpoint", json_string(endpoints[i]));
        g_autoptr(GError) error = NULL;
        g_assert_null(app_pairing_auth(row, "/unused/bootstrap.json", "fixture-code", &error));
        g_assert_error(error, METIQ_ERROR, (i == 0 ? METIQ_ERROR_UNSUPPORTED : METIQ_ERROR_TRUST));
        app_controller_connect(c, row, NULL, FALSE);
        g_assert_cmpint(app_controller_state(c), ==, i == 0 ? APP_UNSUPPORTED : APP_FAILED);
        g_assert_cmpstr(app_controller_state_detail(c), ==, error->message);
    }
    json_object_set_new(row, "endpoint", json_string(endpoints[0]));
    g_autofree char *bad_pin = g_strdup(peer);
    bad_pin[strlen(bad_pin) - 1] = 'q';
    json_object_set_new(row, "peer_pubkey", json_string(bad_pin));
    app_controller_connect(c, row, NULL, FALSE);
    g_assert_cmpint(app_controller_state(c), ==, APP_FAILED);
    app_controller_quit(c);
    AWAIT(app_controller_state(c) == APP_STOPPED);
    app_controller_free(c);
    metiq_vault_unref(vault);
}

static void redirect_fixture(SoupServer *server G_GNUC_UNUSED, SoupServerMessage *message,
                             const char *path G_GNUC_UNUSED, GHashTable *query G_GNUC_UNUSED,
                             gpointer data)
{
    soup_server_message_set_redirect(message, SOUP_STATUS_FOUND, data);
}

static void sink_fixture(SoupServer *server G_GNUC_UNUSED, SoupServerMessage *message,
                         const char *path G_GNUC_UNUSED, GHashTable *query G_GNUC_UNUSED,
                         gpointer data)
{
    (*(guint *)data)++;
    soup_server_message_set_status(message, SOUP_STATUS_BAD_REQUEST, NULL);
}

static gboolean pair_vault_store(gpointer data, const gchar *slot G_GNUC_UNUSED,
                                 const gchar *key, const gchar *value, GCancellable *cancel G_GNUC_UNUSED,
                                 GError **error)
{
    g_assert_cmpstr(key, ==, "device-token");
    g_assert_cmpstr(value, ==, "fixture-device-token");
    if (*(gboolean *)data) return TRUE;
    g_set_error_literal(error, METIQ_ERROR, METIQ_ERROR_VAULT, "fixture vault write failed");
    return FALSE;
}

static void ignore_change(AppController *c G_GNUC_UNUSED, AppChange which G_GNUC_UNUSED,
                          const char *detail G_GNUC_UNUSED, gpointer data G_GNUC_UNUSED)
{
}

static void profile_wss_requires_valid_tls(void)
{
    if (!metiq_client_wss_supported()) {
        g_test_skip("libsoup has no aggregate WebSocket message limit");
        return;
    }
    const char *fixtures = g_getenv("METIQ_WSS_FIXTURES");
    g_assert_nonnull(fixtures);
    g_autoptr(GError) error = NULL;
    g_autofree char *directory = g_dir_make_tmp("metiq-wss-XXXXXX", &error);
    g_assert_no_error(error);
    g_autofree char *script = g_build_filename(fixtures, "certificates.sh", NULL);
    char *argv[] = {"/bin/sh", script, directory, NULL};
    int status;
    g_autofree char *diagnostics = NULL;
    g_assert_true(g_spawn_sync(NULL, argv, NULL, G_SPAWN_STDOUT_TO_DEV_NULL,
        NULL, NULL, NULL, &diagnostics, &status, &error));
    if (!g_spawn_check_wait_status(status, &error)) g_error("Cannot create fixtures: %s", diagnostics);
    g_autofree char *cert_path = g_build_filename(directory, "server.pem", NULL);
    g_autofree char *key_path = g_build_filename(directory, "server-key.pem", NULL);
    g_autofree char *ca_path = g_build_filename(directory, "ca.pem", NULL);
    g_autoptr(GTlsCertificate) cert = g_tls_certificate_new_from_files(cert_path, key_path, &error);
    g_assert_no_error(error);
    Peer p = {.server = soup_server_new("tls-certificate", cert, NULL), .key = "tls"};
    soup_server_add_websocket_handler(p.server, "/ws", NULL, NULL, accept_peer, &p, NULL);
    g_assert_true(soup_server_listen_local(p.server, 0, SOUP_SERVER_LISTEN_HTTPS | SOUP_SERVER_LISTEN_IPV4_ONLY, &error));
    GSList *uris = soup_server_get_uris(p.server);
    gint port = g_uri_get_port(uris->data);
    g_slist_free_full(uris, (GDestroyNotify)g_uri_unref);
    g_autofree char *endpoint = g_strdup_printf("wss://127.0.0.1:%d/ws", port);
    p.profile = app_gateway_profile(APP_TRANSPORT_WSS, endpoint);
    g_assert_nonnull(p.profile);
    g_autoptr(SoupServer) plain = soup_server_new(NULL, NULL);
    guint plaintext_requests = 0, redirected_requests = 0;
    soup_server_add_handler(plain, NULL, sink_fixture, &plaintext_requests, NULL);
    g_assert_true(soup_server_listen_local(plain, 0, SOUP_SERVER_LISTEN_IPV4_ONLY, &error));
    uris = soup_server_get_uris(plain);
    g_autofree char *downgrade = g_uri_to_string(uris->data);
    g_slist_free_full(uris, (GDestroyNotify)g_uri_unref);
    g_autofree char *redirect = g_strdup_printf("https://127.0.0.1:%d/redirected", port);
    soup_server_add_handler(p.server, "/redirected", sink_fixture, &redirected_requests, NULL);
    soup_server_add_handler(p.server, "/redirect", redirect_fixture, redirect, NULL);
    soup_server_add_handler(p.server, "/downgrade", redirect_fixture, downgrade, NULL);

    g_autoptr(MetiqProfileStore) store = metiq_profile_store_new_memory();
    gboolean write_ok = FALSE;
    MetiqVault *vault = metiq_vault_new(fixture_load, pair_vault_store, &write_ok, NULL);
    AppController *c = app_controller_new(vault, ignore_change, NULL);
    app_controller_connect(c, p.profile, NULL, FALSE);
    AWAIT(app_controller_state(c) == APP_FAILED);
    g_assert_nonnull(strstr(app_controller_state_detail(c), "trusted"));
    g_assert_cmpuint(p.connects, ==, 0);

    // Substitute only the CA database in this test process, not the socket's
    // certificate verification or the host's trust settings.
    GTlsBackend *backend = g_tls_backend_get_default();
    g_autoptr(GTlsDatabase) original = g_object_ref(g_tls_backend_get_default_database(backend));
    g_autoptr(GTlsDatabase) fixture_ca = g_tls_file_database_new(ca_path, &error);
    g_assert_no_error(error);
    g_tls_backend_set_default_database(backend, fixture_ca);
    const char *reject[] = {"localhost:%d/ws", "127.0.0.1:%d/redirect", "127.0.0.1:%d/downgrade"};
    for (guint i = 0; i < G_N_ELEMENTS(reject); i++) {
        g_autofree char *authority = g_strdup_printf(reject[i], port);
        g_autofree char *url = g_strconcat("wss://", authority, NULL);
        g_autoptr(json_t) row = app_gateway_profile(APP_TRANSPORT_WSS, url);
        app_controller_connect(c, row, NULL, FALSE);
        AWAIT(app_controller_state(c) != APP_LOADING);
        g_assert_cmpint(app_controller_state(c), ==, i == 0 ? APP_FAILED : APP_UNSUPPORTED);
        g_assert_cmpuint(p.connects, ==, 0);
        g_assert_cmpuint(plaintext_requests, ==, 0);
        g_assert_cmpuint(redirected_requests, ==, 0);
    }
    g_assert_null(app_gateway_profile(APP_TRANSPORT_WSS, "ws://127.0.0.1:1/ws"));
    g_autofree char *normalized = g_strdup_printf("wss://127.0.0.1:%d/a/../ws", port);
    g_autoptr(json_t) normalized_row = app_gateway_profile(APP_TRANSPORT_WSS, normalized);
    g_assert_nonnull(normalized_row);
    app_controller_connect(c, normalized_row, NULL, FALSE);
    g_assert_cmpint(app_controller_state(c), ==, APP_FAILED);

    g_autoptr(json_t) auth = app_pairing_auth(p.profile, NULL, "fixture-code", NULL);
    const char *id = app_string(p.profile, "id");
    app_controller_pair(c, p.profile, auth, store);
    g_assert_null(metiq_profile_store_load(store, id, NULL));
    AWAIT(app_controller_state(c) == APP_LOCKED);
    g_assert_null(metiq_profile_store_load(store, id, NULL));
    g_assert_cmpuint(p.redemptions, ==, 1);

    write_ok = TRUE;
    app_controller_pair(c, p.profile, auth, store); // Explicit new pairing action.
    g_assert_null(metiq_profile_store_load(store, id, NULL));
    AWAIT(app_controller_state(c) == APP_READY);
    g_autoptr(json_t) saved = metiq_profile_store_load(store, id, &error);
    g_assert_no_error(error);
    g_assert_true(json_equal(saved, p.profile));
    g_assert_cmpuint(p.redemptions, ==, 2);
    g_assert_cmpuint(p.connects, ==, 3);
    app_controller_quit(c);
    AWAIT(app_controller_state(c) == APP_STOPPED);
    app_controller_free(c);
    metiq_vault_unref(vault);
    g_tls_backend_set_default_database(backend, original);
    peer_clear(&p);
    g_assert_cmpint(unlink(cert_path), ==, 0);
    g_assert_cmpint(unlink(key_path), ==, 0);
    g_assert_cmpint(unlink(ca_path), ==, 0);
    g_assert_cmpint(rmdir(directory), ==, 0);
}

static void profile_wss_unavailable_without_aggregate_limit(void)
{
    if (metiq_client_wss_supported()) {
        g_test_skip("libsoup provides the aggregate limit");
        return;
    }
    g_autoptr(json_t) row = app_gateway_profile(APP_TRANSPORT_WSS, "wss://127.0.0.1:1/");
    MetiqVault *vault = metiq_vault_new(fixture_load, fixture_store, NULL, NULL);
    AppController *c = app_controller_new(vault, ignore_change, NULL);
    app_controller_connect(c, row, NULL, FALSE);
    g_assert_cmpint(app_controller_state(c), ==, APP_UNSUPPORTED);
    g_assert_nonnull(strstr(app_controller_state_detail(c), "aggregate"));
    app_controller_quit(c);
    AWAIT(app_controller_state(c) == APP_STOPPED);
    app_controller_free(c);
    metiq_vault_unref(vault);
}

static void connection_qr_and_confirmation(void)
{
    g_autoptr(json_t) reply = json_pack("{s:{s:s,s:s}}", "result", "qr", "fixture-qr", "pairing_code", "FIXTURE1");
    g_assert_cmpstr(connections_link_value(reply, "pairing_code"), ==, "FIXTURE1");
    g_assert_null(connections_link_value(json_object_get(reply, "result"), "qr"));
    g_autoptr(GdkTexture) qr = connections_qr(connections_link_value(reply, "qr"));
    g_assert_nonnull(qr);
    g_assert_cmpint(gdk_texture_get_width(qr), ==, gdk_texture_get_height(qr));
    g_assert_null(connections_qr(""));
    g_assert_true(app_connection_destructive("device.pair.remove"));
    g_assert_true(app_connection_destructive("device.token.rotate"));
    g_assert_true(app_connection_destructive("device.token.revoke"));
    g_assert_true(app_connection_destructive("node.pair.remove"));
    g_assert_false(app_connection_destructive("device.pair.rename"));
    GtkWidget *page = g_object_ref_sink(connections_page_new());
    g_assert_true(ADW_IS_PREFERENCES_PAGE(page));
    g_object_unref(page);
}

static void record_terminal_bytes(const guint8 *data, gsize size, gpointer sink)
{
    g_byte_array_append(sink, data, size);
}

static void terminal_replay_gap_is_marked(void)
{
    g_autoptr(GByteArray) sink = g_byte_array_new();
    guint64 offset = 0;
    gboolean gap = FALSE;
    const guint8 first[] = {0xf0, 0x9f}, second[] = {0x92, 0xbb};
    g_assert_true(terminal_replay_feed(&offset, 2, first, 2, record_terminal_bytes, sink, &gap));
    g_assert_true(terminal_replay_feed(&offset, 4, second, 2, record_terminal_bytes, sink, &gap));
    g_assert_false(gap);
    g_assert_true(terminal_replay_feed(&offset, 12, (const guint8 *)"tail", 4, record_terminal_bytes, sink, &gap));
    g_assert_true(gap);
    g_assert_true(terminal_replay_feed(&offset, 13, (const guint8 *)"il+", 3, record_terminal_bytes, sink, &gap));
    g_assert_true(terminal_replay_feed(&offset, 12, (const guint8 *)"tail", 4, record_terminal_bytes, sink, &gap));
    const char expected[] = "💻\030\033[0m\r\n[Terminal output skipped]\r\ntail+";
    g_assert_cmpmem(sink->data, sink->len, expected, sizeof(expected) - 1);
    g_assert_cmpuint(offset, ==, 13);
}

typedef struct { GtkWidget *page; unsigned revision, writes; } SettingsPeer;

static void settings_call(gpointer data, guint64 generation G_GNUC_UNUSED, const char *method,
    json_t *params, GCancellable *cancel G_GNUC_UNUSED, AppReply reply, gpointer request_data)
{
    SettingsPeer *p = data;
    json_t *payload = NULL;
    if (g_str_equal(method, METIQ_DESKTOP_METHOD_config_desktopSchema))
        payload = json_loads("{\"schemaVersion\":1,\"fields\":[{\"path\":\"agent.default_model\",\"label\":\"Default model\","
            "\"group\":\"Models\",\"type\":\"string\",\"editable\":true,\"sensitive\":false,\"nullable\":false}]}", 0, NULL);
    else if (g_str_equal(method, METIQ_DESKTOP_METHOD_config_desktopGet)) {
        g_autofree char *hash = g_strnfill(64, 'a' + p->revision);
        payload = json_pack("{s:s,s:{s:s}}", "baseHash", hash, "values", "agent.default_model",
            p->revision == 0 ? "original" : p->revision == 1 ? "theirs" : "mine");
    } else if (g_str_equal(method, METIQ_DESKTOP_METHOD_config_desktopPatch)) {
        p->writes++;
        g_autofree char *reviewed = g_strnfill(64, 'b');
        g_assert_cmpstr(app_string(params, "baseHash"), ==, reviewed);
        g_assert_cmpstr(app_string(params, "restart"), ==, "defer");
        const json_t *patch = json_array_get(json_object_get(params, "changes"), 0);
        g_assert_cmpstr(app_string(patch, "path"), ==, "agent.default_model");
        g_assert_cmpstr(app_string(patch, "value"), ==, "mine");
        p->revision++;
        payload = json_pack("{s:b,s:b}", "ok", TRUE, "restart_pending", TRUE);
    } else g_error("Unexpected settings call: %s", method);
    g_autoptr(json_t) envelope = json_pack("{s:b,s:o}", "ok", TRUE, "payload", payload);
    reply(envelope, NULL, request_data);
}

static void settings_changed(AppController *app, AppChange change, const char *notice G_GNUC_UNUSED, gpointer data)
{
    SettingsPeer *p = data;
    if (change == APP_CONFIG_CHANGED) settings_bind(p->page, app, TRUE);
}

static GtkWidget *settings_control(GtkWidget *root, GType type, const char *button_label)
{
    if (g_type_is_a(G_OBJECT_TYPE(root), type) &&
        (!button_label || g_strcmp0(button_label, gtk_button_get_label(GTK_BUTTON(root))) == 0)) return root;
    for (GtkWidget *child = gtk_widget_get_first_child(root); child; child = gtk_widget_get_next_sibling(child)) {
        GtkWidget *found = settings_control(child, type, button_label);
        if (found) return found;
    }
    return NULL;
}

static void oauth_peer(gpointer data, guint64 gen G_GNUC_UNUSED, const char *method,
                       json_t *params, GCancellable *cancel G_GNUC_UNUSED, AppReply reply, gpointer ticket)
{
    guint *writes = data;
    json_t *out;
    if (!strcmp(method, "mcp.authStatus"))
        out = json_pack("{s:[{s:s,s:s,s:s}]}", "servers", "serverName", "fixture", "flowId", "flow",
                        "flowState", *writes ? "cancelled" : "pending");
    else {
        g_assert_cmpstr(method, ==, "mcp.auth.cancel");
        g_assert_cmpstr(app_string(params, "server"), ==, "fixture");
        g_assert_cmpstr(app_string(params, "flowId"), ==, "flow");
        (*writes)++;
        out = json_pack("{s:b,s:s}", "ok", TRUE, "flowState", "cancelled");
    }
    g_autoptr(json_t) envelope = json_pack("{s:b,s:o}", "ok", TRUE, "payload", out);
    reply(envelope, NULL, ticket);
}

typedef struct { GtkWidget *page; guint gets, reads, actions; gboolean granted; } NativeBoardPeer;

static void board_peer_changed(AppController *c, AppChange change, const char *detail G_GNUC_UNUSED, gpointer data)
{
    NativeBoardPeer *peer = data;
    if (change == APP_TASKS_CHANGED) tasks_page_bind(peer->page, c, change);
}

static void native_board_peer(gpointer data, guint64 generation G_GNUC_UNUSED, const char *method, json_t *args,
    GCancellable *cancel G_GNUC_UNUSED, AppReply reply, gpointer ticket)
{
    NativeBoardPeer *peer = data;
    json_t *payload = NULL;
    if (!strcmp(method, "board.get")) {
        peer->gets++;
        g_assert_cmpstr(app_string(args, "sessionKey"), ==, "session");
        json_t *widget = json_pack("{s:s,s:s,s:s,s:{s:[s],s:[s]}}",
            "name", "stats", "contentKind", "native-descriptor", "grantState", peer->granted ? "granted" : "pending",
            "nativeDescriptor", "dataBindings", "dash.stats", "actionVerbs", "dash.advance");
        if (peer->granted) json_object_set_new(widget, "viewTicket", json_string("board-ticket"));
        payload = json_pack("{s:s,s:[o]}", "sessionKey", "session", "widgets", widget);
    } else if (!strcmp(method, "board.data.read")) {
        g_assert_true(peer->granted);
        g_assert_cmpstr(app_string(args, "ticket"), ==, "board-ticket");
        g_assert_cmpstr(app_string(args, "bindingId"), ==, "dash.stats");
        peer->reads++;
        payload = json_pack("{s:s}", "result", peer->actions ? "changed binding" : "initial binding");
    } else if (!strcmp(method, "board.action")) {
        g_assert_true(peer->granted);
        g_assert_cmpstr(app_string(args, "ticket"), ==, "board-ticket");
        g_assert_cmpstr(app_string(args, "action"), ==, "dash.advance");
        peer->actions++;
        payload = json_object();
    } else g_error("Unexpected native board fixture method: %s", method);
    json_auto_t *response = json_pack("{s:b,s:o}", "ok", TRUE, "payload", payload);
    reply(response, NULL, ticket);
}

static gboolean has_label(GtkWidget *root, const char *label)
{
    if (GTK_IS_LABEL(root) && !g_strcmp0(gtk_label_get_text(GTK_LABEL(root)), label)) return TRUE;
    for (GtkWidget *child = gtk_widget_get_first_child(root); child; child = gtk_widget_get_next_sibling(child))
        if (has_label(child, label)) return TRUE;
    return FALSE;
}

static void native_board_reads_and_dispatches_on_grant(void)
{
    g_autoptr(GtkWidget) page = g_object_ref_sink(tasks_page_new());
    NativeBoardPeer peer = {.page = page};
    AppController *controller = app_controller_new_fake(native_board_peer, &peer, board_peer_changed, &peer);
    json_auto_t *hello = json_pack("{s:{s:s},s:{s:s,s:[s]},s:{s:[s,s,s],s:[s],s:[]}}",
        "server", "version", "v0.1.0-alpha.11.w75n1", "auth", "role", "operator", "scopes", "operator.write",
        "features", "methods", "board.get", "board.data.read", "board.action", "events", "board.changed", "methodDescriptors");
    json_t *descriptors = json_object_get(json_object_get(hello, "features"), "methodDescriptors");
    json_array_append_new(descriptors, json_pack("{s:s,s:s}", "name", "board.get", "scope", "operator.read"));
    json_array_append_new(descriptors, json_pack("{s:s,s:s}", "name", "board.data.read", "scope", "operator.read"));
    json_array_append_new(descriptors, json_pack("{s:s,s:s}", "name", "board.action", "scope", "operator.write"));
    gtk_drop_down_set_selected(GTK_DROP_DOWN(settings_control(page, GTK_TYPE_DROP_DOWN, NULL)), 3);
    app_controller_fake_ready(controller, 1, hello);
    tasks_page_bind(page, controller, APP_STATE);
    gtk_editable_set_text(GTK_EDITABLE(settings_control(page, GTK_TYPE_ENTRY, NULL)), "session");
    g_signal_emit_by_name(settings_control(page, GTK_TYPE_BUTTON, "Open"), "clicked");
    GtkWidget *button = settings_control(page, GTK_TYPE_BUTTON, "dash.advance");
    g_assert_nonnull(button);
    g_assert_false(gtk_widget_is_sensitive(button));
    g_signal_emit_by_name(button, "clicked");
    g_assert_cmpuint(peer.actions, ==, 0);
    g_assert_cmpuint(peer.reads, ==, 0);

    peer.granted = TRUE;
    json_auto_t *event = json_pack("{s:s,s:{s:s,s:i}}", "event", "board.changed", "payload", "sessionKey", "session", "revision", 2);
    app_controller_event(controller, 1, event);
    g_assert_cmpuint(peer.gets, ==, 2);
    g_assert_true(has_label(page, "initial binding"));
    button = settings_control(page, GTK_TYPE_BUTTON, "dash.advance");
    g_assert_nonnull(button);
    g_assert_true(gtk_widget_is_sensitive(button));
    g_signal_emit_by_name(button, "clicked");
    g_assert_cmpuint(peer.actions, ==, 1);
    g_assert_true(has_label(page, "changed binding"));
    tasks_page_bind(page, NULL, APP_STATE);
    app_controller_quit(controller);
    app_controller_free(controller);
}

static void catalog_peer(gpointer data, guint64 generation G_GNUC_UNUSED, const char *method, json_t *args,
    GCancellable *cancel G_GNUC_UNUSED, AppReply reply, gpointer ticket)
{
    guint *searches = data;
    json_t *result;
    if (!strcmp(method, "plugins.search") || !strcmp(method, "skills.search")) {
        g_assert_cmpstr(app_string(args, "query"), ==, "");
        g_assert_cmpint(json_integer_value(json_object_get(args, "limit")), ==, 20);
        if (!strcmp(method, "plugins.search")) {
            searches[0]++;
            result = json_pack("{s:[{s:s,s:s,s:s}]}", "results", "id", "catalog-plugin", "catalogId", "catalog-plugin", "catalogRevision", "fixture-revision");
        } else {
            searches[1]++;
            result = json_pack("{s:[{s:s,s:[{s:s,s:s}]}]}", "results", "skillKey", "catalog-skill", "install", "id", "fixture-dependency", "catalogRevision", "fixture-revision");
        }
    } else if (!strcmp(method, "plugins.list")) result = json_pack("{s:[]}", "plugins");
    else if (!strcmp(method, "plugins.uiDescriptors")) result = json_pack("{s:[]}", "descriptors");
    else if (!strcmp(method, "skills.status")) result = json_pack("{s:[]}", "skills");
    else g_error("Unexpected catalog fixture method: %s", method);
    json_auto_t *response = json_pack("{s:b,s:o}", "ok", TRUE, "payload", result);
    reply(response, NULL, ticket);
}

static void catalog_search_respects_install_scope(void)
{
    guint searches[2] = {0};
    SettingsPeer state = {0};
    AppController *c = app_controller_new_fake(catalog_peer, searches, settings_changed, &state);
    const char *methods[] = {"plugins.list", "plugins.inspect", "plugins.uiDescriptors", "plugins.search", "plugins.install",
        "skills.status", "skills.search", "skills.detail", "skills.securityVerdicts", "skills.skillCard", "skills.install"};
    json_auto_t *hello = json_pack("{s:{s:s},s:{s:s,s:[s]},s:{s:[],s:[]}}", "server", "version", "v0.1.0-alpha.11.w73c1",
        "auth", "role", "operator", "scopes", "operator.read", "features", "methods", "methodDescriptors");
    json_t *features = json_object_get(hello, "features");
    for (guint i = 0; i < G_N_ELEMENTS(methods); i++) {
        json_array_append_new(json_object_get(features, "methods"), json_string(methods[i]));
        json_array_append_new(json_object_get(features, "methodDescriptors"), json_pack("{s:s,s:s}", "name", methods[i],
            "scope", g_str_has_suffix(methods[i], ".install") ? "operator.admin" : "operator.read"));
    }
    app_controller_fake_ready(c, 1, hello);
    g_autoptr(GtkWidget) page = g_object_ref_sink(capabilities_page_new());
    capabilities_bind(page, c);
    const char *labels[] = {"Search Plugins", "Search Skills"};
    for (guint i = 0; i < G_N_ELEMENTS(labels); i++) {
        GtkWidget *button = settings_control(page, GTK_TYPE_BUTTON, labels[i]);
        g_assert_nonnull(button);
        g_assert_true(gtk_widget_is_sensitive(button));
        g_signal_emit_by_name(button, "clicked");
        g_assert_cmpuint(searches[i], ==, 1);
    }
    GtkWidget *plugin = settings_control(page, GTK_TYPE_BUTTON, "Install Plugin…");
    g_assert_nonnull(plugin);
    g_assert_false(gtk_widget_is_sensitive(plugin));
    GtkWidget *dependency = settings_control(page, GTK_TYPE_BUTTON, "Install Dependency…");
    g_assert_nonnull(dependency);
    g_assert_false(gtk_widget_is_sensitive(dependency));
    capabilities_bind(page, NULL);
    app_controller_quit(c);
    app_controller_free(c);
}

static void oauth_cancel_authorization(void)
{
    guint writes = 0;
    g_autoptr(GtkWidget) page = g_object_ref_sink(capabilities_page_new());
    SettingsPeer p = {0};
    AppController *c = app_controller_new_fake(oauth_peer, &writes, settings_changed, &p);
    g_autoptr(json_t) hello = json_loads("{\"server\":{\"version\":\"v0.1.0-alpha.11.w73\"},"
        "\"auth\":{\"role\":\"operator\",\"scopes\":[\"operator.admin\",\"operator.read\"]},\"features\":{"
        "\"methods\":[\"mcp.auth.start\",\"mcp.auth.cancel\",\"mcp.auth.refresh\",\"mcp.auth.clear\",\"mcp.authStatus\"],"
        "\"methodDescriptors\":[{\"name\":\"mcp.auth.start\",\"scope\":\"operator.admin\"},"
        "{\"name\":\"mcp.auth.cancel\",\"scope\":\"operator.admin\"},{\"name\":\"mcp.auth.refresh\",\"scope\":\"operator.admin\"},"
        "{\"name\":\"mcp.auth.clear\",\"scope\":\"operator.admin\"},{\"name\":\"mcp.authStatus\",\"scope\":\"operator.admin\"}]}}", 0, NULL);
    app_controller_fake_ready(c, 1, hello);
    GtkWindow *window = GTK_WINDOW(gtk_window_new());
    gtk_window_set_child(window, page);
    gtk_window_present(window);
    g_assert_true(gtk_widget_get_mapped(page));
    capabilities_bind(page, c);
    GtkWidget *button = settings_control(page, GTK_TYPE_BUTTON, "Cancel Authorization");
    g_assert_nonnull(button);
    g_assert_true(gtk_widget_is_sensitive(button));
    g_signal_emit_by_name(button, "clicked");
    g_assert_cmpuint(writes, ==, 1);
    g_assert_null(settings_control(page, GTK_TYPE_BUTTON, "Cancel Authorization"));
    capabilities_bind(page, NULL);
    gtk_window_destroy(window);
    app_controller_quit(c);
    app_controller_free(c);
}

static void settings_event_during_edit(void)
{
    g_autoptr(GtkWidget) page = g_object_ref_sink(settings_page_new());
    SettingsPeer p = {.page = page};
    AppController *c = app_controller_new_fake(settings_call, &p, settings_changed, &p);
    g_autoptr(json_t) hello = json_loads("{\"server\":{\"version\":\"v0.1.0-alpha.11.w71\"},"
        "\"auth\":{\"role\":\"operator\",\"scopes\":[\"operator.read\",\"operator.admin\"]},"
        "\"features\":{\"methods\":[\"config.desktopSchema\",\"config.desktopGet\",\"config.desktopPatch\"],\"events\":[\"config.updated\"],"
        "\"methodDescriptors\":[{\"name\":\"config.desktopSchema\",\"scope\":\"operator.read\"},"
        "{\"name\":\"config.desktopGet\",\"scope\":\"operator.read\"},{\"name\":\"config.desktopPatch\",\"scope\":\"operator.admin\"}]}}", 0, NULL);
    app_controller_fake_ready(c, 1, hello);
    settings_bind(page, c, FALSE);
    GtkWidget *model = settings_control(page, GTK_TYPE_ENTRY, NULL);
    g_assert_nonnull(model);
    g_assert_cmpstr(gtk_editable_get_text(GTK_EDITABLE(model)), ==, "original");
    gtk_editable_set_text(GTK_EDITABLE(model), "mine");
    p.revision++;
    g_autoptr(json_t) event = json_pack("{s:s,s:{}}", "event", "config.updated", "payload");
    app_controller_event(c, 1, event);
    model = settings_control(page, GTK_TYPE_ENTRY, NULL);
    g_assert_cmpstr(gtk_editable_get_text(GTK_EDITABLE(model)), ==, "mine");
    GtkWidget *save = settings_control(page, GTK_TYPE_BUTTON, "Save Settings");
    g_assert_false(gtk_widget_is_sensitive(save));
    GtkWidget *choices = settings_control(page, GTK_TYPE_DROP_DOWN, NULL);
    gtk_drop_down_set_selected(GTK_DROP_DOWN(choices), 1);
    g_signal_emit_by_name(settings_control(page, GTK_TYPE_BUTTON, "Review and Rebase Draft"), "clicked");
    g_assert_cmpuint(p.writes, ==, 0);
    g_assert_true(gtk_widget_is_sensitive(save));
    g_signal_emit_by_name(save, "clicked");
    g_assert_cmpuint(p.writes, ==, 1);
    g_assert_true(app_controller_restart_pending(c));
    settings_bind(page, NULL, FALSE);
    app_controller_quit(c);
    app_controller_free(c);
}

typedef struct { guint calls, status_pages; gboolean deny; } ReviewPeer;

static void review_changed(AppController *c G_GNUC_UNUSED, AppChange change G_GNUC_UNUSED,
                           const char *notice G_GNUC_UNUSED, gpointer data G_GNUC_UNUSED) {}

static void review_call(gpointer data, guint64 generation G_GNUC_UNUSED, const char *method,
                        json_t *params G_GNUC_UNUSED, GCancellable *cancel G_GNUC_UNUSED, AppReply reply, gpointer request_data)
{
    ReviewPeer *peer = data;
    peer->calls++;
    const char *wire = NULL;
    if (peer->deny) wire = "{\"ok\":false,\"error\":{\"code\":\"INVALID_REQUEST\",\"details\":{\"code\":\"METHOD_SCOPE_REQUIRED\"}}}";
    else if (!strcmp(method, "worktrees.list")) wire = "{\"ok\":true,\"payload\":{\"worktrees\":[{\"id\":\"sample\",\"branch\":\"topic\",\"baseRef\":\"main\"}]}}";
    else if (!strcmp(method, "worktrees.status")) {
        const char *cursor = json_string_value(json_object_get(params, "cursor"));
        g_assert_cmpstr(cursor, ==, peer->status_pages++ ? "status-more" : NULL);
        wire = cursor ? "{\"ok\":true,\"payload\":{\"branch\":\"topic\",\"files\":[{\"path\":\"second.txt\"}],\"truncated\":false}}" :
            "{\"ok\":true,\"payload\":{\"branch\":\"topic\",\"files\":[{\"path\":\"first.txt\"}],\"cursor\":\"status-more\",\"truncated\":true}}";
    }
    else if (!strcmp(method, "worktrees.diff")) wire = "{\"ok\":true,\"payload\":{\"files\":[{\"path\":\"demo.txt\",\"patch\":\"-old\\n+new\\n\"}],\"cursor\":\"more\"}}";
    else g_error("Unexpected method from review pane: %s", method);
    g_autoptr(json_t) envelope = json_loads(wire, 0, NULL);
    g_assert_nonnull(envelope);
    reply(envelope, NULL, request_data);
}

static GtkWidget *review_widget(GtkWidget *root, const char *name)
{
    if (!strcmp(gtk_widget_get_name(root), name)) return root;
    for (GtkWidget *child = gtk_widget_get_first_child(root); child; child = gtk_widget_get_next_sibling(child)) {
        GtkWidget *found = review_widget(child, name);
        if (found) return found;
    }
    return NULL;
}

static void surface_status(SurfaceStatus status, const json_t *out G_GNUC_UNUSED, gpointer data)
{
    *(SurfaceStatus *)data = status;
}

static json_t *review_hello(const MetiqDesktopFeatureRule *rule, gboolean advertise, gboolean grant)
{
    json_t *hello = json_loads("{\"server\":{\"version\":\"v0.1.0-alpha.11.w99.10\"},\"auth\":{\"role\":\"operator\",\"scopes\":[]},"
        "\"features\":{\"methods\":[],\"methodDescriptors\":[]}}", 0, NULL);
    json_t *features = json_object_get(hello, "features");
    for (guint i = advertise ? 0 : 1; rule->methods[i]; i++) {
        const char *scope = NULL;
        for (guint j = 0; j < G_N_ELEMENTS(metiq_desktop_methods); j++)
            if (!strcmp(metiq_desktop_methods[j].name, rule->methods[i])) { scope = metiq_desktop_methods[j].scope; break; }
        g_assert_nonnull(scope);
        json_array_append_new(json_object_get(features, "methods"), json_string(rule->methods[i]));
        json_array_append_new(json_object_get(features, "methodDescriptors"), json_pack("{s:s,s:s}", "name", rule->methods[i], "scope", scope));
    }
    if (grant) for (guint i = 0; rule->all_scopes[i]; i++)
        json_array_append_new(json_object_get(json_object_get(hello, "auth"), "scopes"), json_string(rule->all_scopes[i]));
    return hello;
}

typedef struct { gboolean clear; guint writes; } RoleEditPeer;

static void role_edit_peer(gpointer data, guint64 generation G_GNUC_UNUSED, const char *method,
    json_t *args, GCancellable *cancel G_GNUC_UNUSED, AppReply reply, gpointer ticket)
{
    RoleEditPeer *peer = data;
    g_autoptr(json_t) profile = json_pack("{s:s}", "id", "fixture-user");
    json_t *payload;
    if (!strcmp(method, "users.list")) {
        payload = json_pack("{s:[O]}", "profiles", profile);
    } else {
        if (!strcmp(method, "users.setRole")) {
            g_assert_cmpuint(json_object_size(args), ==, 2);
            g_assert_cmpstr(app_string(args, "profileId"), ==, "fixture-user");
            if (peer->clear) g_assert_true(json_is_null(json_object_get(args, "role")));
            else g_assert_cmpstr(app_string(args, "role"), ==, "fixture-reader");
            peer->writes++;
        } else g_assert_cmpstr(method, ==, "users.self");
        payload = json_pack("{s:O}", "profile", profile);
    }
    g_autoptr(json_t) response = json_pack("{s:b,s:o}", "ok", TRUE, "payload", payload);
    reply(response, NULL, ticket);
}

static void role_editor_save_and_clear(void)
{
    for (guint clear = 0; clear < 2; clear++) {
        RoleEditPeer peer = {.clear = clear};
        AppController *c = app_controller_new_fake(role_edit_peer, &peer, review_changed, NULL);
        g_autoptr(json_t) hello = review_hello(app_surface_feature(METIQ_DESKTOP_FEATURE_user_roles), TRUE, TRUE);
        json_t *features = json_object_get(hello, "features");
        json_array_append_new(json_object_get(features, "methods"), json_string("users.self"));
        json_array_append_new(json_object_get(features, "methodDescriptors"),
            json_pack("{s:s,s:s}", "name", "users.self", "scope", "operator.read"));
        app_controller_fake_ready(c, 1, hello);
        AdwWindow *window = ADW_WINDOW(adw_window_new());
        GtkWidget *page = tenancy_page_new(NULL, NULL);
        adw_window_set_content(window, page);
        gtk_window_present(GTK_WINDOW(window));
        tenancy_bind(page, c, 1);
        GtkWidget *edit = settings_control(page, GTK_TYPE_BUTTON, "_Edit Role…");
        g_assert_nonnull(edit);
        g_signal_emit_by_name(edit, "clicked");
        AdwDialog *dialog = adw_window_get_visible_dialog(window);
        g_assert_true(ADW_IS_ALERT_DIALOG(dialog));
        GtkWidget *entry = adw_alert_dialog_get_extra_child(ADW_ALERT_DIALOG(dialog));
        gtk_editable_set_text(GTK_EDITABLE(entry), "fixture-reader");
        g_signal_emit_by_name(dialog, "response", clear ? "clear" : "save");
        g_assert_cmpuint(peer.writes, ==, 1);
        gtk_window_destroy(GTK_WINDOW(window));
        app_controller_quit(c);
        app_controller_free(c);
    }
}

static void library_leaves_room_for_content(void)
{
    Desktop d = {0};
    WorkspaceWindow *w = open_fixture(&d);
    GtkStack *pages = GTK_STACK(UI(w, "workspace_pages"));
    navigate(w, METIQ_DESKTOP_ROUTE_library, TRUE);
    GtkWidget *page = gtk_stack_get_visible_child(pages);
    GtkLabel *summary = g_object_get_data(G_OBJECT(page), "summary");
    const char *expected = metiq_web_component_engine_available() ? "Select a daemon from Daemon Profiles to get started" :
        "Select a daemon from Daemon Profiles to get started\n\nHTML content is unavailable in this build";
    g_assert_cmpstr(gtk_label_get_text(summary), ==, expected);
    g_assert_nonnull(g_object_get_data(G_OBJECT(page), "management"));

    navigate(w, METIQ_DESKTOP_ROUTE_diagnostics, TRUE);
    page = gtk_stack_get_visible_child(pages);
    summary = g_object_get_data(G_OBJECT(page), "summary");
    g_assert_nonnull(strstr(gtk_label_get_text(summary), "Memory graph:"));
    clear_fixture(&d);
}

static void pairing_catalog_peer(gpointer data G_GNUC_UNUSED, guint64 gen G_GNUC_UNUSED, const char *method,
                                 json_t *params G_GNUC_UNUSED, GCancellable *cancel G_GNUC_UNUSED,
                                 AppReply reply, gpointer ticket)
{
    g_assert_cmpstr(method, ==, METIQ_DESKTOP_METHOD_memory_sync_devices_list);
    g_autoptr(json_t) result = json_pack("{s:b,s:{s:[]}}", "ok", TRUE, "payload", "devices");
    reply(result, NULL, ticket);
}

static void library_pairing_without_sync_status(void)
{
    SettingsPeer state = {0};
    AppController *c = app_controller_new_fake(pairing_catalog_peer, NULL, settings_changed, &state);
    g_autoptr(GtkWidget) root = g_object_ref_sink(management_page(METIQ_DESKTOP_ROUTE_library));
    g_autoptr(json_t) names = json_array(), descriptors = json_array();
    const MetiqDesktopFeatureRule *rule = app_surface_feature(METIQ_DESKTOP_FEATURE_memory_sync_pairing);
    for (guint i = 0; rule->methods[i]; i++) {
        json_array_append_new(names, json_string(rule->methods[i]));
        json_array_append_new(descriptors, json_pack("{s:s,s:s}", "name", rule->methods[i], "scope", "operator.admin"));
    }
    g_autoptr(json_t) hello = json_pack("{s:{s:s,s:[s]},s:{s:O,s:O,s:[s]}}", "auth", "role", "operator", "scopes", "operator.admin",
        "features", "methods", names, "methodDescriptors", descriptors, "events", METIQ_DESKTOP_EVENT_memory_sync_pairing);
    app_controller_fake_ready(c, 1, hello);
    management_bind(root, c, APP_STATE);
    GtkWidget *connect = settings_control(root, GTK_TYPE_BUTTON, "_Connect Signer");
    g_assert_nonnull(connect);
    GtkWidget *sync = connect;
    while (sync && !g_object_get_data(G_OBJECT(sync), "memory-sync")) sync = gtk_widget_get_parent(sync);
    g_assert_nonnull(sync);
    GtkStack *stack = GTK_STACK(gtk_widget_get_parent(sync));
    g_assert_true(gtk_widget_get_visible(sync));
    g_assert_true(gtk_stack_page_get_visible(gtk_stack_get_page(stack, sync)));
    gtk_stack_set_visible_child(stack, sync);
    g_assert_true(gtk_widget_get_visible(connect));
    management_bind(root, NULL, APP_STATE);
    g_assert_false(gtk_stack_page_get_visible(gtk_stack_get_page(stack, sync)));
    app_controller_quit(c);
    app_controller_free(c);
}

static void feature_summary_agrees_with_page_gate(void)
{
    const MetiqDesktopFeatureRule *rule = app_surface_feature(METIQ_DESKTOP_FEATURE_typed_settings_edit);
    const char *expected[] = {"Unavailable on this connection", "Not granted on this connection", "Supported by daemon"};
    g_assert_cmpstr(feature_summary_status(NULL, rule), ==, expected[0]);
    for (guint variant = 0; variant < G_N_ELEMENTS(expected); variant++) {
        ReviewPeer peer = {0};
        AppController *c = app_controller_new_fake(review_call, &peer, review_changed, NULL);
        g_autoptr(json_t) hello = review_hello(rule, variant != 0, variant == 2);
        json_t *events = json_array();
        for (guint i = 0; rule->events[i]; i++) json_array_append_new(events, json_string(rule->events[i]));
        json_object_set_new(json_object_get(hello, "features"), "events", events);
        app_controller_fake_ready(c, 1, hello);
        g_assert_cmpstr(feature_summary_status(c, rule), ==, expected[variant]);
        g_assert_cmpuint(peer.calls, ==, 0);
        app_controller_quit(c);
        app_controller_free(c);
    }
}

static void review_gates(void)
{
    const char *features[] = {METIQ_DESKTOP_FEATURE_worktree_list, METIQ_DESKTOP_FEATURE_worktree_review,
        METIQ_DESKTOP_FEATURE_worktree_manage, METIQ_DESKTOP_FEATURE_session_touched_files};
    for (guint i = 0; i < G_N_ELEMENTS(features); i++) {
        const MetiqDesktopFeatureRule *rule = app_surface_feature(features[i]);
        for (guint variant = 0; variant < 3; variant++) {
            ReviewPeer peer = {.deny = TRUE};
            AppController *c = app_controller_new_fake(review_call, &peer, review_changed, NULL);
            g_autoptr(json_t) hello = review_hello(rule, variant != 0, variant != 1);
            app_controller_fake_ready(c, 1, hello);
            g_autoptr(json_t) args = json_object();
            SurfaceStatus status = SURFACE_OK;
            app_surface_call(c, rule, rule->methods[0], args, surface_status, &status);
            g_assert_cmpint(status, ==, variant == 0 ? SURFACE_UNAVAILABLE : SURFACE_DENIED);
            g_assert_cmpuint(peer.calls, ==, variant == 2 ? 1 : 0);
            app_controller_quit(c);
            app_controller_free(c);
        }
    }
}

static void ReviewPaneHasNoWriteAction(void)
{
    g_autoptr(GtkWidget) page = g_object_ref_sink(review_page_new(FALSE));
    ReviewPeer peer = {0};
    AppController *c = app_controller_new_fake(review_call, &peer, review_changed, NULL);
    g_autoptr(json_t) hello = review_hello(app_surface_feature(METIQ_DESKTOP_FEATURE_worktree_review), TRUE, TRUE);
    json_t *features = json_object_get(hello, "features");
    json_array_append_new(json_object_get(features, "methods"), json_string("worktrees.list"));
    json_array_append_new(json_object_get(features, "methodDescriptors"), json_pack("{s:s,s:s}", "name", "worktrees.list", "scope", "operator.read"));
    g_assert_cmpint(app_surface_hello_gate(hello, app_surface_feature(METIQ_DESKTOP_FEATURE_worktree_review)), ==, SURFACE_OK);
    g_assert_cmpint(app_surface_hello_gate(hello, app_surface_feature(METIQ_DESKTOP_FEATURE_worktree_list)), ==, SURFACE_OK);
    app_controller_fake_ready(c, 1, hello);
    review_page_bind(page, c, 1, NULL, "localhost");
    g_signal_emit_by_name(settings_control(page, GTK_TYPE_BUTTON, "Refresh"), "clicked");
    GtkWidget *open = review_widget(page, "open-worktree-review");
    g_assert_nonnull(open);
    g_signal_emit_by_name(open, "clicked");
    GtkWidget *pane = review_widget(page, "worktree-review-read-only");
    g_assert_nonnull(pane);
    GtkWidget *file = settings_control(pane, GTK_TYPE_EXPANDER, NULL);
    g_assert_nonnull(file);
    gtk_expander_set_expanded(GTK_EXPANDER(file), TRUE);
    GtkWidget *view = gtk_expander_get_child(GTK_EXPANDER(file));
    g_assert_true(GTK_IS_TEXT_VIEW(view));
    g_assert_false(gtk_text_view_get_editable(GTK_TEXT_VIEW(view)));
    g_assert_null(settings_control(pane, GTK_TYPE_EDITABLE, NULL));
    GtkWidget *more = settings_control(pane, GTK_TYPE_BUTTON, "Load More Diff Files");
    g_assert_nonnull(more);
    GtkWidget *more_status = settings_control(pane, GTK_TYPE_BUTTON, "Load More Status Files");
    g_assert_nonnull(more_status);
    g_assert_cmpuint(peer.calls, ==, 3);
    g_signal_emit_by_name(more_status, "clicked");
    g_assert_cmpuint(peer.calls, ==, 4);
    g_assert_cmpuint(peer.status_pages, ==, 2);
    g_assert_null(settings_control(pane, GTK_TYPE_BUTTON, "Load More Status Files"));
    g_assert_true(settings_control(pane, GTK_TYPE_BUTTON, NULL) == more);
    review_page_bind(page, NULL, 2, NULL, NULL);
    app_controller_quit(c);
    app_controller_free(c);
}

typedef struct {
    guint forgets, reads, pins, graph_reads, link_writes, evidence_reads;
    gboolean pinned, continuation, graph, admin, stale;
} MemoryPeer;

static json_t *memory_test_node(const char *id, const char *subject)
{
    return json_pack("{s:s,s:s,s:{s:s,s:s,s:s,s:{s:s,s:s}}}", "kind", "lineage", "id", id,
        "record", "id", id, "lineageId", id, "subject", subject, "reference", "providerId", "metiq", "id", id);
}

static json_t *memory_test_graph(MemoryPeer *peer, const json_t *params)
{
    peer->graph_reads++;
    g_assert_cmpint(json_integer_value(json_object_get(params, "limit")), ==, 30);
    gboolean more = json_object_get(params, "cursor") != NULL;
    if (more) g_assert_cmpstr(app_string(params, "cursor"), ==, "graph-page-2");
    if (more && peer->stale) {
        peer->stale = FALSE;
        return json_pack("{s:b,s:{s:s,s:{s:s}}}", "ok", FALSE, "error", "code", "INVALID_REQUEST",
                         "details", "code", "MEMORY_CURSOR_STALE");
    }
    json_t *nodes = json_array(), *edges = json_array();
    if (!more) {
        json_array_append_new(nodes, memory_test_node("a", "Alpha"));
        for (guint i = 0; i < 29; i++) {
            g_autofree char *id = g_strdup_printf("filler-%u", i);
            json_array_append_new(nodes, memory_test_node(id, id));
        }
        json_array_append_new(nodes, json_pack("{s:s,s:s}", "kind", "lineage", "id", "hidden"));
        json_array_append_new(edges, json_pack("{s:s,s:s,s:s,s:{s:s,s:s},s:{s:s,s:s}}",
            "id", "hidden-link", "revision", "secret-rev", "type", "related_to",
            "source", "kind", "lineage", "id", "a", "target", "kind", "lineage", "id", "hidden"));
    } else {
        json_array_append_new(nodes, json_pack("{s:s,s:s}", "kind", "lineage", "id", "a"));
        json_array_append_new(nodes, memory_test_node("b", "Beta"));
        json_array_append_new(edges, json_pack("{s:s,s:s,s:s,s:f,s:{s:s,s:s},s:{s:s,s:s}}",
            "id", "link", "revision", peer->link_writes ? "r2" : "r1", "type", "related_to", "confidence", 0.5,
            "source", "kind", "lineage", "id", "a", "target", "kind", "lineage", "id", "b"));
    }
    json_t *payload = json_pack("{s:o,s:o,s:b}", "nodes", nodes, "edges", edges, "truncated", FALSE);
    if (!more) json_object_set_new(payload, "nextCursor", json_string("graph-page-2"));
    return json_pack("{s:b,s:o}", "ok", TRUE, "payload", payload);
}

static void memory_peer(gpointer data, guint64 generation G_GNUC_UNUSED, const char *method,
                        json_t *params, GCancellable *cancel G_GNUC_UNUSED, AppReply reply, gpointer request)
{
    MemoryPeer *peer = data;
    g_autoptr(json_t) response = NULL;
    if (!strcmp(method, "memory.list")) {
        peer->reads++;
        g_assert_cmpstr(app_string(params, "order"), ==, "recent");
        g_assert_cmpint(json_object_get(params, "cursor") != NULL, ==, peer->continuation);
        response = json_loads("{\"ok\":true,\"payload\":{\"records\":[{\"id\":\"version-1\",\"subject\":\"Project Notes\","
            "\"reference\":{\"providerId\":\"metiq\",\"id\":\"version-1\",\"revision\":\"rev\"}}],\"nextCursor\":\"snapshot\"}}", 0, NULL);
    } else if (!strcmp(method, "memory.graph.get") && peer->graph &&
               json_integer_value(json_object_get(params, "limit")) == 30 && !json_object_get(params, "history")) {
        response = memory_test_graph(peer, params);
    } else if (!strcmp(method, "memory.graph.link.evidence")) {
        peer->evidence_reads++;
        g_assert_cmpstr(app_string(params, "linkId"), ==, "link");
        const char *cursor = app_string(params, "cursor");
        g_assert_cmpstr(cursor, ==, peer->evidence_reads == 2 ? "evidence-2" : NULL);
        json_t *payload = json_pack("{s:[{s:s,s:s,s:s}]}", "items", "version_id",
                                     cursor ? "version-b" : "version-a", "record_id", cursor ? "b" : "a", "role", "source");
        if (!cursor) json_object_set_new(payload, "nextCursor", json_string("evidence-2"));
        response = json_pack("{s:b,s:o}", "ok", TRUE, "payload", payload);
    } else if (!strcmp(method, "memory.link.put")) {
        peer->link_writes++;
        g_assert_true(peer->admin);
        g_assert_cmpstr(app_string(params, "id"), ==, "link");
        g_assert_cmpstr(app_string(params, "expectedRevision"), ==, "r1");
        g_assert_cmpuint(json_object_size(params), ==, 3);
        response = json_pack("{s:b,s:{s:{s:s,s:s}}}", "ok", TRUE, "payload", "edge", "id", "link", "revision", "r2");
    } else if (!strcmp(method, "memory.graph.get")) {
        const json_t *root = json_object_get(params, "root");
        gboolean history = json_is_true(json_object_get(params, "history"));
        g_assert_cmpstr(app_string(root, "kind"), ==, history ? "record" : "lineage");
        g_assert_cmpstr(app_string(root, "id"), ==, history ? "version-1" : "lineage-1");
        response = json_pack("{s:b,s:{s:[{s:s,s:s,s:{s:s,s:s,s:s,s:b,s:{s:s,s:s,s:s}}}],s:[],s:b}}",
            "ok", TRUE, "payload", "nodes", "kind", history ? "record" : "lineage",
            "id", history ? "version-1" : "lineage-1", "record", "id", "version-1", "lineageId", "lineage-1",
            "subject", "Project Notes", "pinned", peer->pinned, "reference", "providerId", "metiq", "id", "version-1",
            "revision", "rev", "edges", "truncated", FALSE);
    } else if (!strcmp(method, "memory.put")) {
        peer->pins++;
        g_assert_cmpstr(app_string(params, "id"), ==, "version-1");
        g_assert_cmpstr(app_string(params, "text"), ==, "fixture");
        g_assert_cmpint(json_is_true(json_object_get(params, "pinned")), ==, !peer->pinned);
        peer->pinned = !peer->pinned;
        response = json_pack("{s:b,s:{s:{s:s,s:b}}}", "ok", TRUE, "payload", "record", "id", "version-1", "pinned", peer->pinned);
    } else if (!strcmp(method, "memory.get")) {
        g_assert_null(json_object_get(params, "history"));
        response = json_loads("{\"ok\":true,\"payload\":{\"status\":\"ok\",\"agentId\":\"main\",\"text\":\"fixture\","
            "\"reference\":{\"providerId\":\"metiq\",\"id\":\"version-1\",\"revision\":\"rev\"}}}", 0, NULL);
    } else if (!strcmp(method, "memory.record.forget")) {
        peer->forgets++;
        g_assert_cmpuint(json_object_size(params), ==, 3);
        g_assert_cmpstr(app_string(params, "id"), ==, "version-1");
        g_assert_cmpstr(app_string(params, "agentId"), ==, "main");
        g_assert_cmpstr(app_string(params, "expectedRevision"), ==, "rev");
        response = json_loads("{\"ok\":true,\"payload\":{\"id\":\"version-1\",\"lineageId\":\"lineage-1\",\"lineageForgotten\":true}}", 0, NULL);
    } else response = json_loads("{\"ok\":true,\"payload\":{}}", 0, NULL);
    reply(response, NULL, request);
}

static void memory_observer(AppController *controller G_GNUC_UNUSED, AppChange change,
                            const char *notice G_GNUC_UNUSED, gpointer data)
{
    GtkWidget **page = data;
    if (*page && change == APP_MEMORY_CHANGED) memory_page_invalidate(*page);
}

static AppController *memory_controller(MemoryPeer *peer, GtkWidget **page)
{
    AppController *controller = app_controller_new_fake(memory_peer, peer, memory_observer, page);
    g_autoptr(json_t) hello = json_loads("{\"auth\":{\"role\":\"operator\",\"scopes\":[\"operator.admin\"]},"
        "\"features\":{\"methods\":[\"memory.list\",\"memory.get\",\"memory.graph.get\",\"memory.put\",\"memory.record.forget\"],\"methodDescriptors\":["
        "{\"name\":\"memory.list\",\"scope\":\"operator.read\"},{\"name\":\"memory.get\",\"scope\":\"operator.read\"},"
        "{\"name\":\"memory.graph.get\",\"scope\":\"operator.read\"},"
        "{\"name\":\"memory.put\",\"scope\":\"operator.admin\"},"
        "{\"name\":\"memory.record.forget\",\"scope\":\"operator.admin\"}]}}", 0, NULL);
    json_t *features = json_object_get(hello, "features");
    const char *extras[] = {"memory.graph.link.evidence", "memory.link.put", "memory.link.remove"};
    for (guint i = 0; i < G_N_ELEMENTS(extras); i++) {
        json_array_append_new(json_object_get(features, "methods"), json_string(extras[i]));
        json_array_append_new(json_object_get(features, "methodDescriptors"),
            json_pack("{s:s,s:s}", "name", extras[i], "scope", i ? "operator.admin" : "operator.read"));
    }
    if (peer->graph && !peer->admin)
        json_object_set_new(json_object_get(hello, "auth"), "scopes", json_pack("[s]", "operator.read"));
    app_controller_fake_ready(controller, 1, hello);
    return controller;
}

static void MemoryRecentViewRefreshesOnChange(void)
{
    MemoryPeer peer = {0};
    g_autoptr(GtkWidget) page = g_object_ref_sink(memory_page());
    AppController *c = memory_controller(&peer, &page);
    memory_page_bind(page, c, TRUE);
    g_assert_cmpuint(peer.reads, ==, 1);
    peer.continuation = TRUE;
    g_signal_emit_by_name(find_button(page, "_Next Page"), "clicked");
    g_assert_cmpuint(peer.reads, ==, 2);
    peer.continuation = FALSE;
    g_autoptr(json_t) changed = json_pack("{s:s,s:{}}", "event", "memory.changed", "payload");
    app_controller_event(c, 1, changed);
    g_assert_cmpuint(peer.reads, ==, 3);
    memory_page_bind(page, NULL, FALSE);
    app_controller_quit(c);
    app_controller_free(c);
}

static GtkWidget *memory_row(GtkWidget *root, const char *title)
{
    if (ADW_IS_ACTION_ROW(root) && !g_strcmp0(adw_preferences_row_get_title(ADW_PREFERENCES_ROW(root)), title))
        return root;
    for (GtkWidget *child = gtk_widget_get_first_child(root); child; child = gtk_widget_get_next_sibling(child)) {
        GtkWidget *row = memory_row(child, title);
        if (row) return row;
    }
    return NULL;
}

static void open_fixture_memory(GtkWidget *page)
{
    GtkWidget *row = memory_row(page, "Project Notes");
    g_assert_nonnull(row);
    g_assert_true(gtk_list_box_row_get_activatable(GTK_LIST_BOX_ROW(row)));
    g_signal_emit_by_name(gtk_widget_get_parent(row), "row-activated", row);
}

static void MemoryPinTogglesInPlace(void)
{
    MemoryPeer peer = {0};
    g_autoptr(GtkWidget) page = g_object_ref_sink(memory_page());
    AppController *c = memory_controller(&peer, &page);
    memory_page_bind(page, c, TRUE);
    open_fixture_memory(page);
    g_signal_emit_by_name(find_button(page, "_Pin"), "clicked");
    g_assert_true(peer.pinned);
    g_signal_emit_by_name(find_button(page, "_Unpin"), "clicked");
    g_assert_false(peer.pinned);
    g_assert_cmpuint(peer.pins, ==, 2);
    memory_page_bind(page, NULL, FALSE);
    app_controller_quit(c);
    app_controller_free(c);
}

static void graph_click(GtkWidget *page, const char *label)
{
    GtkWidget *widget = find_button(page, label);
    g_assert_nonnull(widget);
    g_signal_emit_by_name(widget, "clicked");
}

static void graph_finish(AppController *c, GtkWidget *page)
{
    memory_page_bind(page, NULL, FALSE);
    app_controller_quit(c);
    app_controller_free(c);
}

static void MemoryGraphHidesEdgeToInvisibleRecord(void)
{
    MemoryPeer peer = {.graph = TRUE};
    g_autoptr(GtkWidget) page = g_object_ref_sink(memory_page());
    AppController *c = memory_controller(&peer, &page);
    memory_page_bind(page, c, TRUE);
    graph_click(page, "Show _Graph");
    g_assert_null(find_button(page, "Alpha → related_to → hidden"));
    graph_click(page, "More Graph _Results");
    g_assert_nonnull(find_button(page, "Alpha → related_to → Beta"));
    g_assert_null(find_button(page, "Alpha → related_to → hidden"));
    graph_finish(c, page);
}

static void MemoryGraphPagesLargeNeighbourhood(void)
{
    MemoryPeer peer = {.graph = TRUE, .stale = TRUE};
    g_autoptr(GtkWidget) page = g_object_ref_sink(memory_page());
    AppController *c = memory_controller(&peer, &page);
    memory_page_bind(page, c, TRUE);
    graph_click(page, "Show _Graph");
    graph_click(page, "More Graph _Results");
    g_assert_cmpuint(peer.graph_reads, ==, 3); /* stale continuation followed by fresh first page */
    graph_click(page, "More Graph _Results");
    g_assert_cmpuint(peer.graph_reads, ==, 4);
    g_assert_null(find_button(page, "More Graph _Results"));
    graph_click(page, "Alpha → related_to → Beta");
    graph_click(page, "More _Evidence");
    g_assert_cmpuint(peer.evidence_reads, ==, 2);
    graph_finish(c, page);
}

static void MemoryLinkRequiresAdmin(void)
{
    MemoryPeer peer = {.graph = TRUE};
    g_autoptr(GtkWidget) page = g_object_ref_sink(memory_page());
    AppController *c = memory_controller(&peer, &page);
    memory_page_bind(page, c, TRUE);
    graph_click(page, "Show _Graph");
    graph_click(page, "More Graph _Results");
    graph_click(page, "Alpha → related_to → Beta");
    g_assert_null(find_button(page, "Add _Link"));
    g_assert_null(find_button(page, "_Save Confidence"));
    g_assert_null(find_button(page, "_Remove Link…"));
    g_assert_cmpuint(peer.link_writes, ==, 0);
    graph_finish(c, page);
}

static void MemoryLinkEditSupersedesNotRewrites(void)
{
    MemoryPeer peer = {.graph = TRUE, .admin = TRUE};
    g_autoptr(GtkWidget) page = g_object_ref_sink(memory_page());
    AppController *c = memory_controller(&peer, &page);
    memory_page_bind(page, c, TRUE);
    graph_click(page, "Show _Graph");
    graph_click(page, "More Graph _Results");
    graph_click(page, "Alpha → related_to → Beta");
    graph_click(page, "_Save Confidence");
    g_assert_cmpuint(peer.link_writes, ==, 1);
    g_assert_cmpuint(peer.graph_reads, ==, 3);
    g_assert_null(find_button(page, "Alpha → related_to → Beta"));
    graph_click(page, "More Graph _Results");
    g_assert_nonnull(find_button(page, "Alpha → related_to → Beta"));
    graph_finish(c, page);
}

static GtkExpander *find_browse_filters(GtkWidget *root)
{
    if (GTK_IS_EXPANDER(root) && !g_strcmp0(gtk_expander_get_label(GTK_EXPANDER(root)), "Browse Filters"))
        return GTK_EXPANDER(root);
    for (GtkWidget *child = gtk_widget_get_first_child(root); child; child = gtk_widget_get_next_sibling(child)) {
        GtkExpander *result = find_browse_filters(child);
        if (result) return result;
    }
    return NULL;
}

static void MemoryForgetRequiresConfirmation(void)
{
    MemoryPeer peer = {0};
    GtkWidget *page = NULL;
    AppController *controller = memory_controller(&peer, &page);
    g_autoptr(AdwApplication) app = adw_application_new("org.metiq.MemoryFixture", G_APPLICATION_NON_UNIQUE);
    g_assert_true(g_application_register(G_APPLICATION(app), NULL, NULL));
    GtkWidget *window = adw_application_window_new(GTK_APPLICATION(app));
    page = memory_page();
    adw_application_window_set_content(ADW_APPLICATION_WINDOW(window), page);
    gtk_window_present(GTK_WINDOW(window));
    memory_page_bind(page, controller, TRUE);
    GtkExpander *filters = find_browse_filters(page);
    g_assert_nonnull(filters);
    gtk_expander_set_expanded(filters, TRUE);
    GtkWidget *browse = find_button(page, "_Browse");
    g_assert_nonnull(browse);
    g_signal_emit_by_name(browse, "clicked");
    open_fixture_memory(page);
    g_signal_emit_by_name(find_button(page, "_Forget Record…"), "clicked");
    AdwDialog *dialog = adw_application_window_get_visible_dialog(ADW_APPLICATION_WINDOW(window));
    g_assert_true(ADW_IS_ALERT_DIALOG(dialog));
    g_assert_nonnull(strstr(adw_alert_dialog_get_body(ADW_ALERT_DIALOG(dialog)), "Project Notes (version-1)"));
    g_assert_cmpstr(adw_alert_dialog_get_default_response(ADW_ALERT_DIALOG(dialog)), ==, "cancel");
    g_assert_cmpuint(peer.forgets, ==, 0);
    g_signal_emit_by_name(dialog, "response", "cancel");
    adw_dialog_force_close(dialog);
    g_assert_cmpuint(peer.forgets, ==, 0);

    g_signal_emit_by_name(find_button(page, "_Forget Record…"), "clicked");
    dialog = adw_application_window_get_visible_dialog(ADW_APPLICATION_WINDOW(window));
    g_assert_true(ADW_IS_ALERT_DIALOG(dialog));
    g_object_ref(dialog);
    memory_page_bind(page, NULL, FALSE);
    g_signal_emit_by_name(dialog, "response", "forget");
    g_object_unref(dialog);
    g_assert_cmpuint(peer.forgets, ==, 0);

    memory_page_bind(page, controller, TRUE);
    g_assert_null(find_button(page, "_Forget Record…"));
    g_signal_emit_by_name(browse, "clicked");
    open_fixture_memory(page);
    g_signal_emit_by_name(find_button(page, "_Forget Record…"), "clicked");
    dialog = adw_application_window_get_visible_dialog(ADW_APPLICATION_WINDOW(window));
    g_assert_true(ADW_IS_ALERT_DIALOG(dialog));
    g_signal_emit_by_name(dialog, "response", "forget");
    g_assert_cmpuint(peer.forgets, ==, 1);
    memory_page_bind(page, NULL, FALSE);
    gtk_window_destroy(GTK_WINDOW(window));
    app_controller_quit(controller);
    app_controller_free(controller);
}

static void wizard_manual(gpointer data, json_t *profile)
{
    g_assert_null(profile);
    *(gboolean *)data = TRUE;
}

static void onboarding_welcome(void)
{
    g_autoptr(AdwApplication) app = adw_application_new("org.metiq.OnboardingFixture", G_APPLICATION_NON_UNIQUE);
    g_assert_true(g_application_register(G_APPLICATION(app), NULL, NULL));
    GtkWidget *window = adw_application_window_new(GTK_APPLICATION(app));
    g_autoptr(MetiqVault) vault = metiq_vault_new_secret_service();
    Desktop desktop = {.app = app, .vault = vault};
    gboolean manual = FALSE;
    gtk_window_present(GTK_WINDOW(window));
    metiq_onboarding_present(window, &desktop, wizard_manual, &manual);
    AdwDialog *dialog = adw_application_window_get_visible_dialog(ADW_APPLICATION_WINDOW(window));
    g_assert_nonnull(dialog);
    g_assert_nonnull(settings_control(GTK_WIDGET(dialog), GTK_TYPE_BUTTON, "_Set Up This Computer"));
    g_assert_nonnull(settings_control(GTK_WIDGET(dialog), GTK_TYPE_BUTTON, "_Later"));
    GtkWidget *connect = settings_control(GTK_WIDGET(dialog), GTK_TYPE_BUTTON, "_Connect to a Daemon");
    g_assert_nonnull(connect);
    g_signal_emit_by_name(connect, "clicked");
    g_assert_true(manual);
    gtk_window_destroy(GTK_WINDOW(window));
}

static void window_restores_without_tray(void)
{
    Desktop d = {.launch_hidden = TRUE};
    WorkspaceWindow *w = open_fixture(&d);
    g_assert_false(app_os_has_tray(d.os));
    g_assert_true(gtk_widget_get_visible(GTK_WIDGET(w->window)));
    clear_fixture(&d);
}

static void approval_peer(gpointer data, guint64 gen G_GNUC_UNUSED, const char *method,
                          json_t *params G_GNUC_UNUSED, GCancellable *cancel G_GNUC_UNUSED, AppReply reply, gpointer ticket)
{
    g_assert_cmpstr(method, ==, "exec.approval.list");
    json_t *rows = *(gboolean *)data ? json_pack("[{s:s,s:s,s:I,s:s,s:[s]}]", "id", "fixture", "status", "pending",
        "expiresAtMs", (json_int_t)(g_get_real_time()/1000 + 60000), "commandText", "fixture command",
        "allowedDecisions", "deny") : json_array();
    g_autoptr(json_t) envelope = json_pack("{s:b,s:o}", "ok", TRUE, "payload", rows);
    reply(envelope, NULL, ticket);
}

static void stale_approval_cannot_decide(void)
{
    gboolean pending = TRUE;
    SettingsPeer p = {0};
    AppController *c = app_controller_new_fake(approval_peer, &pending, settings_changed, &p);
    g_autoptr(json_t) hello = json_loads("{\"server\":{\"version\":\"v0.1.0-alpha.11\"},"
        "\"auth\":{\"role\":\"operator\",\"scopes\":[\"operator.approvals\"]},\"features\":{"
        "\"methods\":[\"exec.approval.list\",\"exec.approval.resolve\"],\"methodDescriptors\":["
        "{\"name\":\"exec.approval.list\",\"scope\":\"operator.approvals\"},"
        "{\"name\":\"exec.approval.resolve\",\"scope\":\"operator.approvals\"}]}}", 0, NULL);
    app_controller_fake_ready(c, 1, hello);
    AppFence fence = app_controller_fence(c);
    g_assert_cmpuint(json_array_size(app_controller_approvals(c)), ==, 1);
    pending = FALSE;
    g_autoptr(json_t) event = json_pack("{s:s,s:{s:s}}", "event", "exec.approval.resolved", "payload", "id", "fixture");
    app_controller_event(c, 1, event);
    g_assert_true(json_is_array(app_controller_approvals(c)));
    g_assert_cmpuint(json_array_size(app_controller_approvals(c)), ==, 0);
    /* Any stale write would fail the call assertion in approval_peer. */
    app_controller_approve(c, fence, "fixture", "deny");
    app_controller_quit(c);
    app_controller_free(c);
}

static void ApprovalNotificationCannotDecide(void)
{
    const char *profile, *section, *session;
    g_autoptr(GVariant) valid = g_variant_ref_sink(g_variant_new("(sss)",
        "00000000-0000-4000-8000-000000000001", "inbox", ""));
    g_assert_true(app_os_route(valid, &profile, &section, &session));
    g_autoptr(GVariant) decision = g_variant_ref_sink(g_variant_new("(sss)", profile, section, "allow"));
    g_autoptr(GVariant) embedded = g_variant_ref_sink(g_variant_new("(ssss)", profile, section, session, "deny"));
    g_assert_false(app_os_route(decision, &profile, &section, &session));
    g_assert_false(app_os_route(embedded, &profile, &section, &session));
    g_assert_false(app_os_can_open(NULL, METIQ_DESKTOP_FEATURE_approvals_read));
}

static void shared_link_vectors(void)
{
    g_autofree char *content = NULL;
    g_assert_true(g_file_get_contents(g_getenv("METIQ_DESKTOP_LINK_VECTORS"), &content, NULL, NULL));
    g_auto(GStrv) lines = g_strsplit(content, "\n", -1);
    for (guint i = 0; lines[i]; i++) {
        if (!*lines[i] || *lines[i] == '#') continue;
        g_auto(GStrv) fields = g_strsplit(lines[i], "\t", 2);
        g_autoptr(DesktopLink) link = desktop_link_parse(fields[1]);
        g_autofree char *actual = link && link->session ? g_strdup_printf("%s:%s", link->section, link->session) : NULL;
        g_assert_cmpstr(link ? (actual ? actual : link->section) : "reject", ==, fields[0]);
    }
}

static void link_waits_and_fails_closed(void)
{
    g_autoptr(DesktopLink) link = desktop_link_parse(
        "metiq://open?profile=12345678-abcd-4111-8111-123456789abc&section=chat&session=one");
    g_assert_nonnull(link);
    g_assert_cmpint(desktop_link_resolve(link, FALSE, FALSE, FALSE, FALSE, FALSE, FALSE, FALSE), ==, LINK_WAIT);
    g_assert_cmpint(desktop_link_resolve(link, TRUE, FALSE, FALSE, FALSE, FALSE, FALSE, FALSE), ==, LINK_INERT);
    g_assert_cmpint(desktop_link_resolve(link, TRUE, TRUE, TRUE, FALSE, FALSE, FALSE, FALSE), ==, LINK_WAIT);
    g_assert_cmpint(desktop_link_resolve(link, TRUE, TRUE, FALSE, FALSE, TRUE, TRUE, TRUE), ==, LINK_INERT);
    g_assert_cmpint(desktop_link_resolve(link, TRUE, TRUE, FALSE, TRUE, FALSE, TRUE, FALSE), ==, LINK_WAIT);
    g_assert_cmpint(desktop_link_resolve(link, TRUE, TRUE, FALSE, TRUE, TRUE, TRUE, FALSE), ==, LINK_INERT);
    g_assert_cmpint(desktop_link_resolve(link, TRUE, TRUE, FALSE, TRUE, TRUE, TRUE, TRUE), ==, LINK_NAVIGATE);
}

static void palette_does_not_write(void)
{
    Desktop d = {0};
    WorkspaceWindow *w = open_fixture(&d);
    Peer p = {.tenancy = TRUE};
    peer_init(&p, "shared");
    g_ptr_array_add(d.rows, json_incref(p.profile));
    activate_peer(w, &p);
    for (guint i = 0; metiq_desktop_routes[i]; i++) {
        GtkWidget *box;
        GtkWindow *palette = entry_window(w, "Command Palette", &box);
        GtkListBox *rows = GTK_LIST_BOX(gtk_list_box_new());
        gtk_box_append(GTK_BOX(box), GTK_WIDGET(rows));
        palette_add(rows, w, "route", NULL, metiq_desktop_routes[i], NULL);
        palette_select(rows, gtk_list_box_get_row_at_index(rows, 0), palette);
        g_assert_cmpstr(w->route, ==, metiq_desktop_routes[i]);
    }
    const char *id = app_string(p.profile, "id");
    const char *sections[] = {METIQ_DESKTOP_ROUTE_overview, METIQ_DESKTOP_ROUTE_chat, METIQ_DESKTOP_ROUTE_chat};
    for (guint i = 0; i < G_N_ELEMENTS(sections); i++) {
        GtkWidget *box;
        GtkWindow *palette = entry_window(w, "Command Palette", &box);
        GtkListBox *rows = GTK_LIST_BOX(gtk_list_box_new());
        gtk_box_append(GTK_BOX(box), GTK_WIDGET(rows));
        palette_add(rows, w, "target", id, sections[i], i > 0 ? "shared" : NULL);
        palette_select(rows, gtk_list_box_get_row_at_index(rows, 0), palette);
        g_assert_cmpstr(w->route, ==, sections[i]);
    }
    AWAIT(p.history_id);
    history_reply(&p, "navigation-only");
    AWAIT(app_controller_messages(controller(w)));
    g_assert_cmpuint(p.submissions, ==, 0);
    clear_fixture(&d);
    peer_clear(&p);
}

typedef struct {
    gboolean acquired, talk, allow;
    guint created, bound;
    char *session;
} ShortcutPortal;

typedef struct { guint presses, releases; } TalkEdges;
static void talk_edge(gboolean pressed, gpointer data)
{
    TalkEdges *edges = data;
    if (pressed) edges->presses++;
    else edges->releases++;
}

static void portal_acquired(GDBusConnection *bus G_GNUC_UNUSED, const char *name G_GNUC_UNUSED, gpointer data)
{
    ((ShortcutPortal *)data)->acquired = TRUE;
}

static void portal_request(GDBusConnection *bus, const char *sender, const char *path,
                           const char *interface G_GNUC_UNUSED, const char *method,
                           GVariant *args, GDBusMethodInvocation *call, gpointer data)
{
    ShortcutPortal *portal = data;
    gboolean create = !strcmp(method, "CreateSession");
    g_autoptr(GVariant) opts = g_variant_get_child_value(args, create ? 0 : 3);
    const char *token = NULL;
    g_assert_true(g_variant_lookup(opts, "handle_token", "&s", &token));
    g_autofree char *unique = g_strdup(sender + 1);
    g_strdelimit(unique, ".", '_');
    g_autofree char *request_path = g_strdup_printf("%s/request/%s/%s", path, unique, token);
    GVariantBuilder results;
    g_variant_builder_init(&results, G_VARIANT_TYPE_VARDICT);
    if (create) {
        portal->created++;
        const char *session_token = NULL;
        g_assert_true(g_variant_lookup(opts, "session_handle_token", "&s", &session_token));
        g_autofree char *session = g_strdup_printf("%s/session/%s/%s", path, unique, session_token);
        g_free(portal->session);
        portal->session = g_strdup(session);
        g_variant_builder_add(&results, "{sv}", "session_handle", g_variant_new_string(session));
    } else {
        portal->bound++;
        g_autoptr(GVariant) shortcuts = g_variant_get_child_value(args, 1);
        g_autoptr(GVariant) props = NULL;
        const char *name, *trigger;
        g_variant_get_child(shortcuts, 0, "(&s@a{sv})", &name, &props);
        g_assert_cmpstr(name, ==, portal->talk ? "talk-ptt" : "quick-entry");
        g_assert_true(g_variant_lookup(props, "preferred_trigger", "&s", &trigger));
        g_assert_cmpstr(trigger, ==, portal->talk ? "CTRL+ALT+4" : "CTRL+ALT+SHIFT+4");
        if (portal->allow) {
            GVariantBuilder bindings, assigned;
            g_variant_builder_init(&bindings, G_VARIANT_TYPE("a(sa{sv})"));
            g_variant_builder_init(&assigned, G_VARIANT_TYPE_VARDICT);
            g_variant_builder_add(&assigned, "{sv}", "trigger_description", g_variant_new_string(trigger));
            g_variant_builder_add(&bindings, "(sa{sv})", name, &assigned);
            g_variant_builder_add(&results, "{sv}", "shortcuts", g_variant_builder_end(&bindings));
        }
    }
    g_dbus_method_invocation_return_value(call, g_variant_new("(o)", request_path));
    g_assert_true(g_dbus_connection_emit_signal(bus, sender, request_path, "org.freedesktop.portal.Request", "Response",
                  g_variant_new("(ua{sv})", create || portal->allow ? 0u : 1u, &results), NULL));
}

static void hotkey_fallback(void)
{
    g_autoptr(GError) error = NULL;
    g_autoptr(GDBusConnection) bus = g_bus_get_sync(G_BUS_TYPE_SESSION, NULL, &error);
    g_assert_no_error(error);
    const char *xml = "<node><interface name='org.freedesktop.portal.GlobalShortcuts'>"
        "<method name='CreateSession'><arg type='a{sv}' direction='in'/><arg type='o' direction='out'/></method>"
        "<method name='BindShortcuts'><arg type='o' direction='in'/><arg type='a(sa{sv})' direction='in'/>"
        "<arg type='s' direction='in'/><arg type='a{sv}' direction='in'/><arg type='o' direction='out'/></method>"
        "</interface></node>";
    g_autoptr(GDBusNodeInfo) node = g_dbus_node_info_new_for_xml(xml, &error);
    g_assert_no_error(error);
    ShortcutPortal portal = {0};
    const GDBusInterfaceVTable vtable = {.method_call = portal_request};
    guint obj = g_dbus_connection_register_object(bus, "/org/freedesktop/portal/desktop", node->interfaces[0],
                                                   &vtable, &portal, NULL, &error);
    g_assert_no_error(error);
    guint name = g_bus_own_name_on_connection(bus, "org.freedesktop.portal.Desktop", G_BUS_NAME_OWNER_FLAGS_NONE,
                                             portal_acquired, NULL, &portal, NULL);
    AWAIT(portal.acquired);
    Desktop desktop = {0};
    open_fixture(&desktop);
    g_autofree char *scratch = g_dir_make_tmp("metiq-hotkey-test-XXXXXX", &error);
    g_assert_no_error(error);
    g_autofree char *preference = g_build_filename(scratch, "quick-entry", NULL);
    GlobalShortcut *shortcut = global_shortcut_new(G_APPLICATION(desktop.app), preference);
    g_assert_cmpint(global_shortcut_digit(shortcut), ==, 0);
    g_assert_cmpuint(portal.created, ==, 0);
    global_shortcut_configure(shortcut, 4);
    AWAIT(strstr(global_shortcut_status(shortcut), "in use"));
    g_assert_cmpuint(portal.created, ==, 1);
    g_assert_cmpuint(portal.bound, ==, 1);
    g_assert_nonnull(strstr(global_shortcut_status(shortcut), "menu"));
    g_assert_nonnull(strstr(global_shortcut_status(shortcut), "Ctrl+Shift+J"));
    g_assert_true(g_action_group_has_action(G_ACTION_GROUP(desktop.app), "os-quick-entry"));
    global_shortcut_free(shortcut);

    portal.talk = portal.allow = TRUE;
    g_autofree char *talk_prefs = g_build_filename(scratch, "talk-ptt", NULL);
    TalkEdges edges = {0};
    g_assert_false(g_action_group_has_action(G_ACTION_GROUP(desktop.app), "os-talk-ptt"));
    shortcut = global_talk_shortcut_new(G_APPLICATION(desktop.app), talk_prefs, talk_edge, &edges);
    global_shortcut_configure(shortcut, 4);
    AWAIT(strstr(global_shortcut_status(shortcut), "Hold the assigned shortcut"));
    g_assert_cmpuint(portal.created, ==, 2);
    g_assert_cmpuint(portal.bound, ==, 2);
    const char *signals[] = {"Activated", "Activated", "Deactivated"};
    for (guint i = 0; i < G_N_ELEMENTS(signals); i++) {
        GVariantBuilder props;
        g_variant_builder_init(&props, G_VARIANT_TYPE_VARDICT);
        g_assert_true(g_dbus_connection_emit_signal(bus, NULL, "/org/freedesktop/portal/desktop",
            "org.freedesktop.portal.GlobalShortcuts", signals[i],
            g_variant_new("(osta{sv})", portal.session, "talk-ptt", (guint64)i, &props), NULL));
    }
    AWAIT(edges.releases == 1);
    g_assert_cmpuint(edges.presses, ==, 1);
    portal.allow = FALSE;
    global_shortcut_configure(shortcut, 4);
    AWAIT(strstr(global_shortcut_status(shortcut), "F8"));
    g_assert_cmpuint(portal.bound, ==, 3);
    global_shortcut_free(shortcut);
    g_free(portal.session);
    g_assert_cmpint(g_unlink(talk_prefs), ==, 0);
    clear_fixture(&desktop);
    g_bus_unown_name(name);
    g_dbus_connection_unregister_object(bus, obj);
    g_assert_cmpint(g_unlink(preference), ==, 0);
    g_assert_cmpint(g_rmdir(scratch), ==, 0);
}

int main(int argc, char **argv)
{
    g_test_init(&argc, &argv, NULL);
    g_test_add_func("/workspace/SharedDeepLinkVectors", shared_link_vectors);
    g_test_add_func("/workspace/CatalogSearchRespectsInstallScope", catalog_search_respects_install_scope);
    g_test_add_func("/workspace/LinkWaitsAndFailsClosed", link_waits_and_fails_closed);
    g_test_add_func("/workspace/PaletteDoesNotWrite", palette_does_not_write);
    g_test_add_func("/workspace/HotkeyFallback", hotkey_fallback);
    g_test_add_func("/workspace/ApprovalNotificationCannotDecide", ApprovalNotificationCannotDecide);
    g_test_add_func("/workspace/StaleApprovalCannotDecide", stale_approval_cannot_decide);
    g_test_add_func("/capabilities/OAuthCancelAuthorization", oauth_cancel_authorization);
    g_test_add_func("/workspace/WindowRestoresWithoutTray", window_restores_without_tray);
    g_test_add_func("/workspace/AgentSwitchDoesNotRetargetDraft", AgentSwitchDoesNotRetargetDraft);
    g_test_add_func("/workspace/FinishedSteeringKeepsDraft", finished_steering_keeps_draft);
    if (!gtk_init_check()) return 77;
    adw_init();
    if (g_strcmp0(g_getenv("METIQ_PRIVATE_SIGNER_TEST"), "1") == 0)
        g_test_add_func("/workspace/PendingReviewAfterAutomaticReconnect", pending_review_after_automatic_reconnect);
    g_test_add_func("/workspace/NativeBoardReadsAndDispatchesOnGrant", native_board_reads_and_dispatches_on_grant);
    g_test_add_func("/workspace/NativeOnboardingWelcome", onboarding_welcome);
    g_test_add_func("/workspace/MultiDaemonLateReplyFence", multi_daemon_late_reply_fence);
    g_test_add_func("/workspace/WindowCloseKeepsSubscriptions", window_close_keeps_subscriptions);
    g_test_add_func("/workspace/QuitDrainsContexts", quit_drains_contexts);
    g_test_add_func("/workspace/ReconnectResumesAfterNetworkEvent", reconnect_resumes_after_network_event);
    g_test_add_func("/workspace/RoutesAndFocus", workspace_routes_and_focus);
    g_test_add_func("/settings/ConfigEventDuringEditWidgets", settings_event_during_edit);
    g_test_add_func("/workspace/FeatureSummaryAgreesWithPageGate", feature_summary_agrees_with_page_gate);
    g_test_add_func("/workspace/LibraryLeavesRoomForContent", library_leaves_room_for_content);
    g_test_add_func("/workspace/MemorySyncPairingWithoutStatus", library_pairing_without_sync_status);
    g_test_add_data_func("/workspace/AdmittedMemoryRefreshSubscription", GUINT_TO_POINTER(1), optional_memory_subscription);
    g_test_add_data_func("/workspace/DeniedMemoryRefreshPreservesChat", GUINT_TO_POINTER(2), optional_memory_subscription);
    g_test_add_func("/workspace/RoleEditorSaveAndClear", role_editor_save_and_clear);
    g_test_add_func("/workspace/TerminalReplayGapIsMarked", terminal_replay_gap_is_marked);
    g_test_add_func("/workspace/TerminalFloodDoesNotDropChat", TerminalFloodDoesNotDropChat);
    g_test_add_func("/workspace/ReviewPaneHasNoWriteAction", ReviewPaneHasNoWriteAction);
    g_test_add_func("/workspace/ReviewGates", review_gates);
    g_test_add_func("/workspace/ProfileCommandsAreNamed", profile_commands_are_named);
    g_test_add_func("/workspace/PolicyCloseDoesNotSuggestACLChanges", policy_close_does_not_suggest_acl_changes);
    g_test_add_func("/workspace/MemoryRecentViewRefreshesOnChange", MemoryRecentViewRefreshesOnChange);
    g_test_add_func("/workspace/MemoryPinTogglesInPlace", MemoryPinTogglesInPlace);
    g_test_add_func("/workspace/MemoryGraphHidesEdgeToInvisibleRecord", MemoryGraphHidesEdgeToInvisibleRecord);
    g_test_add_func("/workspace/MemoryGraphPagesLargeNeighbourhood", MemoryGraphPagesLargeNeighbourhood);
    g_test_add_func("/workspace/MemoryLinkRequiresAdmin", MemoryLinkRequiresAdmin);
    g_test_add_func("/workspace/MemoryLinkEditSupersedesNotRewrites", MemoryLinkEditSupersedesNotRewrites);
    g_test_add_func("/workspace/MemoryForgetRequiresConfirmation", MemoryForgetRequiresConfirmation);
    g_test_add_func("/workspace/FIPSStopsBeforeTransport", fips_stops_before_transport);
    g_test_add_func("/workspace/RemoteNeverReadsLocalBootstrap", remote_never_reads_local_bootstrap);
    g_test_add_func("/workspace/ProfileWSSRequiresValidTLS", profile_wss_requires_valid_tls);
    g_test_add_func("/workspace/ProfileWSSUnavailableWithoutAggregateLimit", profile_wss_unavailable_without_aggregate_limit);
    g_test_add_func("/workspace/ConnectionsQrAndConfirmation", connection_qr_and_confirmation);
    return g_test_run();
}
