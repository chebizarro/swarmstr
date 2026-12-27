#include "webview-host.h"

#ifdef METIQ_HAVE_WEBKIT
#include <webkit/webkit.h>
#include <libsoup/soup.h>
#include "surfaces/capabilities.h"

static void static_title(WebKitWebView *view, GParamSpec *property, gpointer data)
{
    (void) property;
    if (webkit_web_view_get_title(view)) g_main_loop_quit(data);
}

static gboolean count_request(GSocketService *service, GSocketConnection *connection,
                              GObject *source, gpointer data)
{
    (void) service;
    (void) source;
    (*(unsigned *)data)++;
    g_io_stream_close(G_IO_STREAM(connection), NULL, NULL);
    return TRUE;
}
#endif

static void static_component(void)
{
#ifdef METIQ_HAVE_WEBKIT
    unsigned requests = 0;
    g_autoptr(GSocketService) server = g_socket_service_new();
    g_autoptr(GInetAddress) loopback = g_inet_address_new_loopback(G_SOCKET_FAMILY_IPV4);
    g_autoptr(GSocketAddress) address = g_inet_socket_address_new(loopback, 0);
    g_autoptr(GSocketAddress) bound = NULL;
    g_assert_true(g_socket_listener_add_address(G_SOCKET_LISTENER(server), address,
        G_SOCKET_TYPE_STREAM, G_SOCKET_PROTOCOL_TCP, NULL, &bound, NULL));
    g_signal_connect(server, "incoming", G_CALLBACK(count_request), &requests);
    g_autofree char *html = g_strdup_printf("<title>Static preview</title>"
        "<script>document.title = 'script ran'</script>"
        "<img src='http://127.0.0.1:%u/image' alt='Fixture'>",
        g_inet_socket_address_get_port(G_INET_SOCKET_ADDRESS(bound)));
    g_autoptr(GtkWidget) widget = g_object_ref_sink(metiq_web_component_new_static(html));
    WebKitWebView *view = WEBKIT_WEB_VIEW(gtk_widget_get_first_child(widget));
    g_autoptr(GtkWidget) separate = g_object_ref_sink(metiq_web_component_new_static("<p>Other preview</p>"));
    WebKitNetworkSession *session = webkit_web_view_get_network_session(view);
    g_assert_true(metiq_web_component_engine_available());
    g_assert_true(webkit_network_session_is_ephemeral(session));
    g_assert_true(session != webkit_web_view_get_network_session(WEBKIT_WEB_VIEW(gtk_widget_get_first_child(separate))));
    g_assert_false(webkit_settings_get_enable_javascript(webkit_web_view_get_settings(view)));
    g_autoptr(GMainLoop) loop = g_main_loop_new(NULL, FALSE);
    g_signal_connect(view, "notify::title", G_CALLBACK(static_title), loop);
    if (!webkit_web_view_get_title(view)) g_main_loop_run(loop);
    g_assert_cmpstr(webkit_web_view_get_uri(view), ==, "about:blank");
    g_assert_cmpstr(webkit_web_view_get_title(view), ==, "Static preview");
    g_assert_cmpuint(requests, ==, 0);
    g_signal_handlers_disconnect_by_data(view, loop);
#else
    g_assert_false(metiq_web_component_engine_available());
    g_assert_null(metiq_web_component_new_static("<p>Unavailable</p>"));
#endif
}

#ifdef METIQ_HAVE_WEBKIT
typedef struct {
    GMainLoop *loop;
    GtkWidget *widget;
    unsigned dispatches;
} ScriptFixture;

static void title_changed(WebKitWebView *view, GParamSpec *property, gpointer data)
{
    (void) property;
    const char *title = webkit_web_view_get_title(view);
    if (title && g_str_has_prefix(title, "WebComponent:")) g_main_loop_quit(data);
}

static gboolean fixture_failed(WebKitWebView *view, WebKitLoadEvent event, const char *uri, GError *error, gpointer data)
{
    (void) view; (void) event; (void) uri;
    g_test_message("Web component fixture failed: %s", error->message);
    g_main_loop_quit(data);
    return FALSE;
}

static void scripted_ready(GtkWidget *widget, void *data)
{
    ScriptFixture *fixture = data;
    if (!widget) { g_main_loop_quit(fixture->loop); return; }
    fixture->widget = g_object_ref_sink(widget);
    GtkWidget *view = gtk_widget_get_first_child(widget);
    g_signal_connect(view, "notify::title", G_CALLBACK(title_changed), fixture->loop);
    g_signal_connect(view, "load-failed", G_CALLBACK(fixture_failed), fixture->loop);
}

static int authorize_mcp(const char *feature, void *data)
{
    (void) data;
    return !g_strcmp0(feature, "mcp-app-read");
}

static json_t *scripted_dispatch(MetiqWebVerb verb, const json_t *id, const json_t *params, void *data)
{
    (void) params;
    ScriptFixture *fixture = data;
    fixture->dispatches++;
    g_assert_cmpint(verb, ==, METIQ_WEB_MCP_INITIALIZE);
    return json_pack("{s:s,s:O,s:{s:s}}", "jsonrpc", "2.0", "id", id, "result", "protocolVersion", "2026-01-26");
}

typedef struct { MetiqWebFinish finish; void *data; json_t *response; } AsyncReply;
static gboolean async_finish(void *data)
{
    AsyncReply *r = data;
    r->finish(r->response, r->data);
    g_free(r);
    return G_SOURCE_REMOVE;
}
static void async_dispatch(MetiqWebVerb verb, const json_t *id, const json_t *params, void *data,
    MetiqWebFinish finish, void *reply)
{
    AsyncReply *r = g_new(AsyncReply, 1);
    *r = (AsyncReply){finish, reply, scripted_dispatch(verb, id, params, data)};
    g_idle_add(async_finish, r);
}
static void async_component(void)
{
    g_autoptr(GMainLoop) loop = g_main_loop_new(NULL, FALSE);
    ScriptFixture fixture = { .loop = loop };
    metiq_web_component_new_mcp("<script>addEventListener('message',e=>{"
        "if(e.data.id===1&&e.data.result?.protocolVersion==='2026-01-26')document.title='WebComponent:async';});"
        "postMessage({jsonrpc:'2.0',id:1,method:'ui/initialize',params:{appInfo:{name:'fixture',version:'1'},"
        "appCapabilities:{},protocolVersion:'2026-01-26'}},'*');</script>",
        authorize_mcp, async_dispatch, &fixture, NULL, scripted_ready, &fixture);
    g_main_loop_run(loop);
    g_assert_nonnull(fixture.widget);
    WebKitWebView *view = WEBKIT_WEB_VIEW(gtk_widget_get_first_child(fixture.widget));
    g_assert_cmpstr(webkit_web_view_get_title(view), ==, "WebComponent:async");
    g_assert_cmpuint(fixture.dispatches, ==, 1);
    g_signal_handlers_disconnect_by_data(view, loop);
    g_object_unref(fixture.widget);
}

typedef struct {
    const char *html;
    json_int_t expires;
    unsigned opens, reads;
} ReadOnlyPeer;

static void read_only_changed(AppController *controller, AppChange change, const char *detail, gpointer data)
{
    (void) detail;
    if (change == APP_MCP_APPS) mcp_apps_bind(data, controller);
}

static void read_only_peer(gpointer data, guint64 generation, const char *method,
    json_t *args, GCancellable *cancel, AppReply reply, gpointer ticket)
{
    (void) generation; (void) cancel;
    ReadOnlyPeer *peer = data;
    json_t *payload;
    if (!strcmp(method, "mcp.app.view")) {
        peer->opens++;
        payload = json_pack("{s:s,s:I,s:b,s:b,s:{s:{s:s}}}", "html", peer->html, "expiresAtMs", peer->expires,
            "messageSupported", 0, "updateModelContextSupported", 0,
            "toolResultPayload", "structuredContent", "result", "clock");
    } else {
        g_assert_cmpstr(method, ==, "mcp.app.readResource");
        g_assert_cmpstr(app_string(args, "uri"), ==, "ui://clock/view");
        peer->reads++;
        payload = json_pack("{s:[]}", "contents");
    }
    g_assert_cmpstr(app_string(args, "sessionKey"), ==, "session");
    g_assert_cmpstr(app_string(args, "viewId"), ==, "view");
    json_auto_t *envelope = json_pack("{s:b,s:o}", "ok", 1, "payload", payload);
    reply(envelope, NULL, ticket);
}

static void read_only_component_added(GListModel *children, guint position, guint removed,
    guint added, gpointer data)
{
    (void) removed;
    ScriptFixture *fixture = data;
    for (guint i = position; i < position + added; ++i) {
        g_autoptr(GtkWidget) child = g_list_model_get_item(children, i);
        GtkWidget *view = gtk_widget_get_first_child(child);
        if (WEBKIT_IS_WEB_VIEW(view)) scripted_ready(child, fixture);
    }
}

static void McpAppReadOnlyViewCannotCallTool(void)
{
    g_autofree char *path = g_build_filename(g_getenv("METIQ_WEB_BRIDGE_TRACES"), "mcp-read-only.html", NULL);
    g_autofree char *html = NULL;
    g_assert_true(g_file_get_contents(path, &html, NULL, NULL));
    ReadOnlyPeer peer = {.html = html, .expires = g_get_real_time() / 1000 + 60000};
    g_autoptr(GtkWidget) page = g_object_ref_sink(mcp_apps_new());
    AppController *controller = app_controller_new_fake(read_only_peer, &peer, read_only_changed, page);
    json_auto_t *hello = json_loads("{\"server\":{\"version\":\"v0.1.0-alpha.11.w98\"},"
        "\"auth\":{\"role\":\"operator\",\"scopes\":[\"operator.read\",\"operator.write\"]},\"features\":{"
        "\"methods\":[\"mcp.app.view\",\"mcp.app.listTools\",\"mcp.app.listResources\",\"mcp.app.listResourceTemplates\","
        "\"mcp.app.readResource\",\"mcp.app.callTool\",\"mcp.app.updateModelContext\"],\"events\":[\"mcp.app.viewCreated\"],"
        "\"methodDescriptors\":[{\"name\":\"mcp.app.view\",\"scope\":\"operator.read\"},"
        "{\"name\":\"mcp.app.listTools\",\"scope\":\"operator.read\"},{\"name\":\"mcp.app.listResources\",\"scope\":\"operator.read\"},"
        "{\"name\":\"mcp.app.listResourceTemplates\",\"scope\":\"operator.read\"},{\"name\":\"mcp.app.readResource\",\"scope\":\"operator.read\"},"
        "{\"name\":\"mcp.app.callTool\",\"scope\":\"operator.write\"},{\"name\":\"mcp.app.updateModelContext\",\"scope\":\"operator.write\"}]}}", 0, NULL);
    g_assert_nonnull(hello);
    app_controller_fake_ready(controller, 1, hello);
    g_assert_cmpint(app_surface_gate(controller, app_surface_feature("mcp-app-interactive")), ==, SURFACE_OK);
    json_auto_t *event = json_pack("{s:s,s:{s:s,s:s,s:I}}", "event", "mcp.app.viewCreated", "payload",
        "sessionKey", "session", "viewId", "view", "expiresAtMs", peer.expires);
    app_controller_event(controller, 1, event);
    GtkWidget *rows = gtk_widget_get_next_sibling(gtk_widget_get_first_child(page));
    GtkWidget *button = gtk_widget_get_first_child(rows);
    g_assert_true(GTK_IS_BUTTON(button));
    g_autoptr(GMainLoop) loop = g_main_loop_new(NULL, FALSE);
    ScriptFixture fixture = {.loop = loop};
    g_autoptr(GListModel) children = gtk_widget_observe_children(gtk_widget_get_last_child(page));
    g_signal_connect(children, "items-changed", G_CALLBACK(read_only_component_added), &fixture);
    g_signal_emit_by_name(button, "clicked");
    g_main_loop_run(loop);
    g_assert_nonnull(fixture.widget);
    WebKitWebView *view = WEBKIT_WEB_VIEW(gtk_widget_get_first_child(fixture.widget));
    g_assert_cmpstr(webkit_web_view_get_title(view), ==, "WebComponent:read-only verified");
    g_assert_cmpuint(peer.opens, ==, 1);
    g_assert_cmpuint(peer.reads, ==, 1);
    g_signal_handlers_disconnect_by_data(view, loop);
    g_signal_handlers_disconnect_by_data(children, &fixture);
    mcp_apps_bind(page, NULL);
    g_object_unref(fixture.widget);
    app_controller_quit(controller);
    app_controller_free(controller);
}

static void http_fixture(SoupServer *server, SoupServerMessage *message, const char *path, GHashTable *query, gpointer data)
{
    (void) server; (void) path; (void) query;
    (*(unsigned *)data)++;
    soup_message_headers_append(soup_server_message_get_response_headers(message), "Access-Control-Allow-Origin", "*");
    soup_server_message_set_status(message, 200, NULL);
    soup_server_message_set_response(message, "text/plain", SOUP_MEMORY_STATIC, "ok", 2);
}

static char *fixture_origin(SoupServer *server)
{
    g_assert_true(soup_server_listen_local(server, 0, SOUP_SERVER_LISTEN_IPV4_ONLY, NULL));
    GSList *uris = soup_server_get_uris(server);
    char *origin = g_uri_to_string(uris->data);
    g_slist_free_full(uris, (GDestroyNotify) g_uri_unref);
    return origin;
}

static void board_fixture(SoupServer *server G_GNUC_UNUSED, SoupServerMessage *message,
    const char *path G_GNUC_UNUSED, GHashTable *query G_GNUC_UNUSED, gpointer data)
{
    (*(unsigned *)data)++;
    const char *html = "<iframe id='other' title='Foreign sender fixture'></iframe><script>"
        "const r={source:'metiq-board-widget',type:'request',method:'prompt.authorize',params:{}};"
        "const other=document.getElementById('other').contentWindow;if(!other||other===window)throw Error('Missing separate frame');"
        "dispatchEvent(new MessageEvent('message',{source:other,data:{...r,id:'foreign'}}));"
        "addEventListener('message',e=>{if(e.data.id==='own'&&e.data.source==='metiq-board-host')"
        "document.title='WebComponent:sender verified';});postMessage({...r,id:'own'},'*');</script>";
    soup_message_headers_append(soup_server_message_get_response_headers(message), "Content-Security-Policy",
        "default-src 'none'; script-src 'unsafe-inline'; sandbox allow-scripts");
    soup_server_message_set_status(message, SOUP_STATUS_OK, NULL);
    soup_server_message_set_response(message, "text/html; charset=utf-8", SOUP_MEMORY_STATIC, html, strlen(html));
}

static int authorize_board(const char *feature, void *data G_GNUC_UNUSED)
{
    return !g_strcmp0(feature, "board-frame");
}

static json_t *board_dispatch(MetiqWebVerb verb, const json_t *id, const json_t *params G_GNUC_UNUSED, void *data)
{
    ScriptFixture *fixture = data;
    fixture->dispatches++;
    g_assert_cmpint(verb, ==, METIQ_WEB_BOARD_AUTHORIZE);
    g_assert_cmpstr(json_string_value(id), ==, "own");
    return json_pack("{s:s,s:s,s:O,s:b}", "source", "metiq-board-host", "type", "response", "id", id, "ok", 1);
}

static void BoardFrameBridgeRejectsForeignFrame(void)
{
    unsigned requests = 0;
    g_autoptr(SoupServer) server = soup_server_new(NULL, NULL);
    soup_server_add_handler(server, NULL, board_fixture, &requests, NULL);
    g_autofree char *origin = fixture_origin(server);
    g_autofree char *frame = g_strconcat(origin, "__metiq__/board/session/widget/index.html?bt=fixture-ticket", NULL);
    g_autoptr(GMainLoop) loop = g_main_loop_new(NULL, FALSE);
    ScriptFixture fixture = { .loop = loop };
    metiq_web_component_new_scripted(NULL, frame, NULL, authorize_board, board_dispatch,
        &fixture, NULL, scripted_ready, &fixture);
    g_main_loop_run(loop);
    g_assert_nonnull(fixture.widget);
    WebKitWebView *view = WEBKIT_WEB_VIEW(gtk_widget_get_first_child(fixture.widget));
    g_assert_cmpstr(webkit_web_view_get_title(view), ==, "WebComponent:sender verified");
    g_assert_cmpuint(fixture.dispatches, ==, 1);
    g_assert_cmpuint(requests, ==, 1);
    g_signal_handlers_disconnect_by_data(view, loop);
    g_object_unref(fixture.widget);
}

static void scripted_component(void)
{
    unsigned allowed_requests = 0, blocked_requests = 0;
    g_autoptr(SoupServer) allowed = soup_server_new(NULL, NULL);
    g_autoptr(SoupServer) blocked = soup_server_new(NULL, NULL);
    soup_server_add_handler(allowed, NULL, http_fixture, &allowed_requests, NULL);
    soup_server_add_handler(blocked, NULL, http_fixture, &blocked_requests, NULL);
    g_autofree char *allowed_origin = fixture_origin(allowed);
    g_autofree char *blocked_origin = fixture_origin(blocked);
    g_autofree char *path = g_build_filename(g_getenv("METIQ_WEB_BRIDGE_TRACES"), "mcp-bridge.jsonl", NULL);
    g_autofree char *contents = NULL;
    g_assert_true(g_file_get_contents(path, &contents, NULL, NULL));
    g_auto(GStrv) rows = g_strsplit(contents, "\n", 2);
    json_auto_t *initial = json_loads(rows[0], JSON_REJECT_DUPLICATES, NULL);
    g_autofree char *trace = json_dumps(json_object_get(initial, "message"), JSON_COMPACT);
    g_assert_nonnull(trace);
    g_autofree char *html = g_strdup_printf("<script>"
        "const allowed='%sfixture', blocked='%sfixture';"
        "const xhr=url=>new Promise(done=>{const x=new XMLHttpRequest();x.open('GET',url);x.onload=()=>done(x.status===200);x.onerror=()=>done(false);x.send()});"
        "const fetchOK=url=>fetch(url).then(r=>r.ok,()=>false);"
        "const socket=url=>new Promise(done=>{try{const w=new WebSocket(url.replace('http:', 'ws:'));w.onerror=()=>done(false);w.onopen=()=>{w.close();done(true)}}catch{done(false)}});"
        "const image=url=>new Promise(done=>{const i=new Image();i.onerror=()=>done(false);i.onload=()=>done(true);i.src=url});"
        "const reply=new Promise(done=>addEventListener('message',e=>{if(e.data.result?.protocolVersion==='2026-01-26')done(true)}));"
        "const frame=document.createElement('iframe');frame.src=blocked;document.documentElement.append(frame);"
        "postMessage({jsonrpc:'2.0',id:99,method:'gateway/call'},'*');postMessage(%s,'*');"
        "let cookies;try{cookies=document.cookie}catch{cookies=''}"
        "Promise.all([reply,fetchOK(blocked),xhr(blocked),socket(blocked),image(blocked),fetchOK(allowed),xhr(allowed)])"
        ".then(values=>{location.assign('https://off-origin.invalid/');document.title='WebComponent:'+"
        "[...values,!cookies,typeof RTCPeerConnection==='undefined'].join(',')});</script>", allowed_origin, blocked_origin, trace);
    const char *origins[] = { allowed_origin, NULL };
    g_autoptr(GMainLoop) loop = g_main_loop_new(NULL, FALSE);
    ScriptFixture fixture = { .loop = loop };
    metiq_web_component_new_scripted(html, NULL, origins, authorize_mcp, scripted_dispatch, &fixture, NULL, scripted_ready, &fixture);
    g_main_loop_run(loop);
    g_assert_nonnull(fixture.widget);
    WebKitWebView *view = WEBKIT_WEB_VIEW(gtk_widget_get_first_child(fixture.widget));
    g_assert_true(webkit_network_session_is_ephemeral(webkit_web_view_get_network_session(view)));
    g_assert_true(g_str_has_prefix(webkit_web_view_get_uri(view), "metiq-component://"));
    g_assert_cmpstr(webkit_web_view_get_title(view), ==, "WebComponent:true,false,false,false,false,true,true,true,true");
    g_assert_cmpuint(allowed_requests, ==, 2);
    g_assert_cmpuint(blocked_requests, ==, 0);
    g_assert_cmpuint(fixture.dispatches, ==, 1);
    g_signal_handlers_disconnect_by_data(view, loop);
    g_object_unref(fixture.widget);
}
#endif

static void verify_trace(const char *name, int board, const MetiqWebVerb *verbs, size_t total)
{
    g_autofree char *path = g_build_filename(g_getenv("METIQ_WEB_BRIDGE_TRACES"), name, NULL);
    g_autofree char *contents = NULL;
    g_assert_true(g_file_get_contents(path, &contents, NULL, NULL));
    g_auto(GStrv) rows = g_strsplit(contents, "\n", -1);
    size_t seen = 0;
    for (char **row = rows; *row && **row; row++) {
        json_auto_t *entry = json_loads(*row, JSON_REJECT_DUPLICATES, NULL);
        g_assert_nonnull(entry);
        if (g_strcmp0(json_string_value(json_object_get(entry, "direction")), "view-to-host")) continue;
        json_t *message = json_object_get(entry, "message");
        MetiqWebVerb verb;
        g_assert_cmpstr(metiq_web_bridge_decode(message, board, &verb), ==, board ? "board-frame" : "mcp-app-read");
        g_assert_cmpuint(seen, <, total);
        g_assert_cmpint(verb, ==, verbs[seen++]);
        json_object_set_new(message, "method", json_string("gateway/call"));
        g_assert_null(metiq_web_bridge_decode(message, board, &verb));
    }
    g_assert_cmpuint(seen, ==, total);
}

static void bridge_trace_policy(void)
{
    const MetiqWebVerb board[] = { METIQ_WEB_BOARD_AUTHORIZE, METIQ_WEB_BOARD_READ, METIQ_WEB_BOARD_ACTION, METIQ_WEB_BOARD_EVENT };
    const MetiqWebVerb mcp[] = { METIQ_WEB_MCP_INITIALIZE, METIQ_WEB_MCP_INITIALIZED };
    verify_trace("board-bridge.jsonl", 1, board, G_N_ELEMENTS(board));
    verify_trace("mcp-bridge.jsonl", 0, mcp, G_N_ELEMENTS(mcp));
}

int main(int argc, char **argv)
{
    g_test_init(&argc, &argv, NULL);
#ifdef METIQ_HAVE_WEBKIT
    /* WebKit aborts if its sandbox launcher cannot create the user namespace.
     * Exercise the UID map and proc mount up front; plain unshare is not enough. */
    char *probe[] = { "bwrap", "--unshare-user", "--unshare-pid", "--unshare-net",
                      "--ro-bind", "/", "/", "--proc", "/proc", "--", "/usr/bin/true", NULL };
    g_autoptr(GError) error = NULL;
    g_autofree char *diagnostic = NULL;
    int status;
    if (!g_spawn_sync(NULL, probe, NULL, G_SPAWN_SEARCH_PATH, NULL, NULL,
                      NULL, &diagnostic, &status, &error) ||
        !g_spawn_check_wait_status(status, &error)) {
        g_printerr("Web component host requires a working WebKit bubblewrap sandbox. "
                   "Check the test runner's user namespace, AppArmor and seccomp settings: %s%s%s\n",
                   error->message, diagnostic && *diagnostic ? ": " : "", diagnostic ? diagnostic : "");
        return 1;
    }
    gtk_init();
    g_test_add_func("/web-component/scripted-engine", scripted_component);
    g_test_add_func("/web-component/BoardFrameBridgeRejectsForeignFrame", BoardFrameBridgeRejectsForeignFrame);
    g_test_add_func("/web-component/mcp-async-dispatch", async_component);
    g_test_add_func("/web-component/McpAppReadOnlyViewCannotCallTool", McpAppReadOnlyViewCannotCallTool);
#endif
    g_test_add_func("/web-component/static-or-unavailable", static_component);
    g_test_add_func("/web-component/BridgeRejectsUnknownVerbTracePolicy", bridge_trace_policy);
    return g_test_run();
}
