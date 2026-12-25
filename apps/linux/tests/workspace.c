/* Exercise the workspace callbacks and actual loopback clients. The fixture
 * withholds replies at deliberate wire barriers; no Secret Service or daemon
 * profile directory is used. */
#include <libsoup/soup.h>
#include "../src/app/workspace.c"

typedef struct {
    SoupServer *server;
    SoupWebsocketConnection *socket;
    json_t *profile;
    char *history_id;
    guint subscriptions, session_reads, closes;
    const char *key;
} Peer;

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
        const char *methods[] = {"events.subscribe", "sessions.list", "chat.history", "tasks.get", "tasks.update"};
        g_autoptr(json_t) names = json_array(), descriptors = json_array();
        for (guint i = 0; i < G_N_ELEMENTS(methods); i++) {
            json_array_append_new(names, json_string(methods[i]));
            json_array_append_new(descriptors, json_pack("{s:s,s:s}", "name", methods[i], "scope", "operator.read"));
        }
        respond(p, id, json_pack("{s:s,s:i,s:{s:s,s:s},s:{s:[s,s,s],s:O,s:O},s:{s:s,s:[s,s]},"
            "s:{s:n,s:n,s:{s:i,s:i},s:i},s:{s:i,s:i,s:i}}",
            "type", "hello-ok", "protocol", 4, "server", "connId", "fixture", "version", "fixture",
            "features", "events", "chat", "sessions.changed", "task", "methods", names, "methodDescriptors", descriptors,
            "auth", "role", "operator", "scopes", "operator.read", "operator.admin",
            "snapshot", "presence", "health", "stateVersion", "presence", 0, "health", 0, "uptimeMs", 0,
            "policy", "maxPayload", 1 << 20, "maxBufferedBytes", 1 << 20, "tickIntervalMs", 30000));
    } else if (!strcmp(method, "events.subscribe")) {
        p->subscriptions++;
        respond(p, id, json_incref(json_object_get(req, "params")));
    } else if (!strcmp(method, "sessions.list")) {
        g_assert_cmpuint(p->subscriptions, >, 0);
        p->session_reads++;
        respond(p, id, json_pack("{s:[{s:s}]}", "sessions", "key", p->key));
    } else if (!strcmp(method, "chat.history")) {
        g_assert_null(p->history_id);
        g_assert_cmpstr(app_string(json_object_get(req, "params"), "sessionKey"), ==, "shared");
        p->history_id = g_strdup(id);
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
    select_session(w, "shared");
    AWAIT(a.history_id);
    AppController *bc = activate_peer(w, &b);
    g_assert_true(ac != bc);
    select_session(w, "shared");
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

static void window_close_keeps_subscriptions(void)
{
    Desktop d = {0};
    WorkspaceWindow *w = open_fixture(&d);
    Peer p = {0};
    peer_init(&p, "initial");
    AppController *c = activate_peer(w, &p);
    gtk_window_close(w->window);
    g_assert_false(gtk_widget_get_visible(GTK_WIDGET(w->window)));
    p.key = "received-while-hidden";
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
    select_session(w, "shared");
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
    GtkLabel *summary = g_object_get_data(G_OBJECT(page), "summary");
    g_assert_nonnull(strstr(gtk_label_get_text(summary), "Task edit: Not yet available"));
    clear_fixture(&d);
    AWAIT(p.closes == 1);
    peer_clear(&p);
}

int main(int argc, char **argv)
{
    g_test_init(&argc, &argv, NULL);
    if (!gtk_init_check()) return 77;
    adw_init();
    g_test_add_func("/workspace/MultiDaemonLateReplyFence", multi_daemon_late_reply_fence);
    g_test_add_func("/workspace/WindowCloseKeepsSubscriptions", window_close_keeps_subscriptions);
    g_test_add_func("/workspace/QuitDrainsContexts", quit_drains_contexts);
    g_test_add_func("/workspace/ReconnectResumesAfterNetworkEvent", reconnect_resumes_after_network_event);
    g_test_add_func("/workspace/RoutesAndFocus", workspace_routes_and_focus);
    return g_test_run();
}
