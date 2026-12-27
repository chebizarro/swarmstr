#include "webview-host.h"

struct _MetiqWebComponentHost { GtkBox parent_instance; };
G_DEFINE_FINAL_TYPE(MetiqWebComponentHost, metiq_web_component_host, GTK_TYPE_BOX)

static void metiq_web_component_host_class_init(MetiqWebComponentHostClass *klass) { (void) klass; }
static void metiq_web_component_host_init(MetiqWebComponentHost *host) { (void) host; }

#ifdef METIQ_HAVE_WEBKIT
#include <webkit/webkit.h>
#include <glib/gstdio.h>
#include <libsoup/soup.h>

static gboolean decide(WebKitWebView *view, WebKitPolicyDecision *decision,
                       WebKitPolicyDecisionType type, gpointer data)
{
    (void) data;
    if (type == WEBKIT_POLICY_DECISION_TYPE_NAVIGATION_ACTION) {
        WebKitNavigationAction *action = webkit_navigation_policy_decision_get_navigation_action(
            WEBKIT_NAVIGATION_POLICY_DECISION(decision));
        const char *uri = webkit_uri_request_get_uri(webkit_navigation_action_get_request(action));
        if (g_object_steal_data(G_OBJECT(view), "metiq-initial-document") &&
            !webkit_navigation_action_is_redirect(action) && !g_strcmp0(uri, g_object_get_data(G_OBJECT(view), "metiq-document-uri"))) {
            webkit_policy_decision_use(decision);
            return TRUE;
        }
        if (webkit_navigation_action_get_navigation_type(action) == WEBKIT_NAVIGATION_TYPE_LINK_CLICKED &&
            webkit_navigation_action_is_user_gesture(action) && !webkit_navigation_action_is_redirect(action)) {
            g_autoptr(GUri) url = uri ? g_uri_parse(uri, G_URI_FLAGS_NONE, NULL) : NULL;
            if (url && !g_strcmp0(g_uri_get_scheme(url), "https") &&
                g_uri_get_host(url) && *g_uri_get_host(url) && !g_uri_get_userinfo(url)) {
                GtkRoot *root = gtk_widget_get_root(GTK_WIDGET(view));
                if (GTK_IS_WINDOW(root)) {
                    g_autoptr(GtkUriLauncher) launcher = gtk_uri_launcher_new(uri);
                    gtk_uri_launcher_launch(launcher, GTK_WINDOW(root), NULL, NULL, NULL);
                }
            }
        }
    } else if (type == WEBKIT_POLICY_DECISION_TYPE_RESPONSE) {
        WebKitURIResponse *response = webkit_response_policy_decision_get_response(WEBKIT_RESPONSE_POLICY_DECISION(decision));
        if (!g_strcmp0(webkit_uri_response_get_uri(response), g_object_get_data(G_OBJECT(view), "metiq-document-uri")) &&
            !g_strcmp0(webkit_uri_response_get_mime_type(response), "text/html")) {
            webkit_policy_decision_use(decision);
            return TRUE;
        }
    }
    webkit_policy_decision_ignore(decision);
    return TRUE;
}

static gboolean deny_file_chooser(WebKitWebView *view, WebKitFileChooserRequest *request, gpointer data)
{
    (void) view; (void) data;
    webkit_file_chooser_request_cancel(request);
    return TRUE;
}

static gboolean deny_permission(WebKitWebView *view, WebKitPermissionRequest *request, gpointer data)
{
    (void) view;
    (void) data;
    webkit_permission_request_deny(request);
    return TRUE;
}
#endif

gboolean metiq_web_component_engine_available(void)
{
#ifdef METIQ_HAVE_WEBKIT
    return TRUE;
#else
    return FALSE;
#endif
}

GtkWidget *metiq_web_component_new_static(const char *html)
{
#ifdef METIQ_HAVE_WEBKIT
    if (!html || !g_utf8_validate(html, -1, NULL)) return NULL;
    g_autoptr(WebKitNetworkSession) session = webkit_network_session_new_ephemeral();
    g_autoptr(WebKitSettings) settings = webkit_settings_new_with_settings(
        "enable-javascript", FALSE, "enable-media-stream", FALSE, "enable-webrtc", FALSE,
        "enable-dns-prefetching", FALSE, "allow-file-access-from-file-urls", FALSE,
        "allow-universal-access-from-file-urls", FALSE, "enable-developer-extras", FALSE, NULL);
    WebKitWebView *view = g_object_new(WEBKIT_TYPE_WEB_VIEW, "network-session", session, "settings", settings, NULL);
    g_signal_connect(view, "decide-policy", G_CALLBACK(decide), NULL);
    g_signal_connect(view, "permission-request", G_CALLBACK(deny_permission), NULL);
    g_signal_connect(view, "run-file-chooser", G_CALLBACK(deny_file_chooser), NULL);
    g_object_set_data(G_OBJECT(view), "metiq-initial-document", GINT_TO_POINTER(1));
    g_object_set_data(G_OBJECT(view), "metiq-document-uri", "about:blank");
    g_autofree char *document = g_strconcat("<!doctype html><meta charset=utf-8>"
        "<meta http-equiv=Content-Security-Policy content=\"default-src 'none'; img-src data:; "
        "style-src 'unsafe-inline'; base-uri 'none'; form-action 'none'\">", html, NULL);
    GtkWidget *host = g_object_new(METIQ_TYPE_WEB_COMPONENT_HOST, NULL);
    gtk_widget_set_hexpand(GTK_WIDGET(view), TRUE);
    gtk_widget_set_vexpand(GTK_WIDGET(view), TRUE);
    gtk_box_append(GTK_BOX(host), GTK_WIDGET(view));
    webkit_web_view_load_html(view, document, NULL);
    return host;
#else
    (void) html;
    return NULL;
#endif
}

#ifdef METIQ_HAVE_WEBKIT
#define BRIDGE_WORLD "Metiq Web Component"
#define BRIDGE_CHANNEL "metiqComponent"
typedef struct {
    char *uri, *html, *csp, *directory;
    gboolean board;
    MetiqWebAuthorize authorize;
    MetiqWebDispatch dispatch;
    MetiqWebDispatchAsync dispatch_async;
    void *data;
    GDestroyNotify release;
    MetiqWebReady ready;
    void *ready_data;
    WebKitWebView *view;
} Scripted;

static void release_scripted(void *data)
{
    Scripted *state = data;
    if (state->release) state->release(state->data);
    if (state->directory) {
        g_autoptr(GDir) dir = g_dir_open(state->directory, 0, NULL);
        const char *name;
        while (dir && (name = g_dir_read_name(dir))) {
            g_autofree char *file = g_build_filename(state->directory, name, NULL);
            g_unlink(file);
        }
        g_rmdir(state->directory);
    }
    g_free(state->uri);
    g_free(state->html);
    g_free(state->csp);
    g_free(state->directory);
    g_free(state);
}

typedef struct {
    WebKitScriptMessageReply *reply;
    JSCContext *context;
} PendingReply;

static void finish_reply(json_t *response, void *data)
{
    PendingReply *pending = data;
    g_autofree char *encoded = response ? json_dumps(response, JSON_COMPACT) : NULL;
    json_decref(response);
    if (encoded) {
        g_autoptr(JSCValue) value = jsc_value_new_from_json(pending->context, encoded);
        if (value) webkit_script_message_reply_return_value(pending->reply, value);
    }
    webkit_script_message_reply_unref(pending->reply);
    g_object_unref(pending->context);
    g_free(pending);
}

static gboolean message_received(WebKitUserContentManager *manager, JSCValue *value,
                                 WebKitScriptMessageReply *reply, Scripted *state)
{
    (void) manager;
    // Only the top-level document gets the isolated-world forwarding script.
    // Main-document navigation is pinned to the one initial URI.
    g_autofree char *json = jsc_value_to_json(value, 0);
    json_auto_t *message = json && strlen(json) <= 65536 ? json_loads(json, JSON_REJECT_DUPLICATES, NULL) : NULL;
    MetiqWebVerb verb;
    const char *feature = metiq_web_bridge_decode(message, state->board, &verb);
    if (g_strcmp0(webkit_web_view_get_uri(state->view), state->uri) || !feature || !state->authorize(feature, state->data)) {
        webkit_script_message_reply_return_error_message(reply, "Message rejected");
        return TRUE;
    }
    PendingReply *pending = g_new(PendingReply, 1);
    pending->reply = webkit_script_message_reply_ref(reply);
    pending->context = g_object_ref(jsc_value_get_context(value));
    const json_t *id = json_object_get(message, "id"), *params = json_object_get(message, "params");
    if (state->dispatch_async) state->dispatch_async(verb, id, params, state->data, finish_reply, pending);
    else finish_reply(state->dispatch(verb, id, params, state->data), pending);
    return TRUE;
}

static void serve_document(WebKitURISchemeRequest *request, gpointer data)
{
    Scripted *state = data;
    if (g_strcmp0(webkit_uri_scheme_request_get_uri(request), state->uri) ||
        g_strcmp0(webkit_uri_scheme_request_get_http_method(request), "GET")) {
        g_autoptr(GError) error = g_error_new_literal(G_IO_ERROR, G_IO_ERROR_PERMISSION_DENIED, "Resource denied");
        webkit_uri_scheme_request_finish_error(request, error);
        return;
    }
    g_autoptr(GBytes) bytes = g_bytes_new(state->html, strlen(state->html));
    g_autoptr(GInputStream) stream = g_memory_input_stream_new_from_bytes(bytes);
    g_autoptr(WebKitURISchemeResponse) response = webkit_uri_scheme_response_new(stream, g_bytes_get_size(bytes));
    webkit_uri_scheme_response_set_content_type(response, "text/html; charset=utf-8");
    SoupMessageHeaders *headers = soup_message_headers_new(SOUP_MESSAGE_HEADERS_RESPONSE);
    soup_message_headers_append(headers, "Content-Security-Policy", state->csp);
    soup_message_headers_append(headers, "Cache-Control", "no-store");
    soup_message_headers_append(headers, "Referrer-Policy", "no-referrer");
    webkit_uri_scheme_response_set_http_headers(response, headers);
    webkit_uri_scheme_request_finish_with_response(request, response);
}

static void filter_ready(GObject *source, GAsyncResult *result, void *data)
{
    Scripted *state = data;
    WebKitUserContentFilter *filter = webkit_user_content_filter_store_save_finish(WEBKIT_USER_CONTENT_FILTER_STORE(source), result, NULL);
    if (!filter) {
        state->ready(NULL, state->ready_data);
        release_scripted(state);
        return;
    }
    g_autoptr(WebKitWebContext) context = webkit_web_context_new();
    g_autoptr(WebKitNetworkSession) session = webkit_network_session_new_ephemeral();
    g_autoptr(WebKitSettings) settings = webkit_settings_new_with_settings(
        "enable-javascript", TRUE, "enable-media-stream", FALSE, "enable-webrtc", FALSE,
        "enable-dns-prefetching", FALSE, "allow-file-access-from-file-urls", FALSE,
        "allow-universal-access-from-file-urls", FALSE, "enable-developer-extras", FALSE, NULL);
    g_autoptr(WebKitUserContentManager) manager = webkit_user_content_manager_new();
    webkit_user_content_manager_add_filter(manager, filter);
    webkit_user_content_filter_unref(filter);
    g_signal_connect(manager, "script-message-with-reply-received::" BRIDGE_CHANNEL, G_CALLBACK(message_received), state);
    if (!webkit_user_content_manager_register_script_message_handler_with_reply(manager, BRIDGE_CHANNEL, BRIDGE_WORLD)) {
        state->ready(NULL, state->ready_data);
        release_scripted(state);
        return;
    }
    WebKitUserScript *script = webkit_user_script_new_for_world(
        "window.addEventListener('message', async (event) => {"
        " if (event.source !== window) return;"
        " try { const reply = await window.webkit.messageHandlers.metiqComponent.postMessage(event.data);"
        " if (Array.isArray(reply)) { for (const message of reply) window.postMessage(message, '*'); }"
        " else if (reply != null) window.postMessage(reply, '*'); } catch {}"
        "});", WEBKIT_USER_CONTENT_INJECT_TOP_FRAME, WEBKIT_USER_SCRIPT_INJECT_AT_DOCUMENT_START,
        BRIDGE_WORLD, NULL, NULL);
    webkit_user_content_manager_add_script(manager, script);
    webkit_user_script_unref(script);
    if (!state->board) webkit_web_context_register_uri_scheme(context, "metiq-component", serve_document, state, NULL);
    state->view = g_object_new(WEBKIT_TYPE_WEB_VIEW, "web-context", context, "network-session", session,
        "settings", settings, "user-content-manager", manager, NULL);
    g_object_set_data_full(G_OBJECT(state->view), "metiq-scripted", state, release_scripted);
    g_object_set_data(G_OBJECT(state->view), "metiq-initial-document", GINT_TO_POINTER(1));
    g_object_set_data(G_OBJECT(state->view), "metiq-document-uri", state->uri);
    g_signal_connect(state->view, "decide-policy", G_CALLBACK(decide), NULL);
    g_signal_connect(state->view, "permission-request", G_CALLBACK(deny_permission), NULL);
    g_signal_connect(state->view, "run-file-chooser", G_CALLBACK(deny_file_chooser), NULL);
    GtkWidget *host = g_object_new(METIQ_TYPE_WEB_COMPONENT_HOST, NULL);
    gtk_widget_set_hexpand(GTK_WIDGET(state->view), TRUE);
    gtk_widget_set_vexpand(GTK_WIDGET(state->view), TRUE);
    gtk_box_append(GTK_BOX(host), GTK_WIDGET(state->view));
    webkit_web_view_load_uri(state->view, state->uri);
    state->ready(host, state->ready_data);
}

static char *network_origin(GUri *uri)
{
    const char *scheme = g_uri_get_scheme(uri), *host = g_uri_get_host(uri);
    if (!host || !g_regex_match_simple("^[a-z0-9.-]+$", host, 0, 0) || g_uri_get_userinfo(uri) ||
        (g_strcmp0(scheme, "https") && (g_strcmp0(scheme, "http") || strcmp(host, "127.0.0.1")))) return NULL;
    int port = g_uri_get_port(uri);
    if (port == 443 && !strcmp(scheme, "https")) port = -1;
    if (port == 80 && !strcmp(scheme, "http")) port = -1;
    return g_uri_join(G_URI_FLAGS_NONE, scheme, NULL, host, port, "", NULL, NULL);
}

static void allow_filter(json_t *rules, const char *literal, const char *suffix)
{
    g_autofree char *escaped = g_regex_escape_string(literal, -1);
    g_autofree char *pattern = g_strconcat("^", escaped, suffix, NULL);
    json_array_append_new(rules, json_pack("{s:{s:s,s:b},s:{s:s}}", "trigger", "url-filter", pattern,
        "url-filter-is-case-sensitive", 1, "action", "type", "ignore-previous-rules"));
}
#endif

static void new_scripted(const char *mcp_html, const char *ticketed_board_uri,
    const char *const *granted_origins, MetiqWebAuthorize authorize, MetiqWebDispatch dispatch, MetiqWebDispatchAsync async,
    void *dispatch_data, GDestroyNotify release, MetiqWebReady ready, void *ready_data)
{
#ifdef METIQ_HAVE_WEBKIT
    if ((mcp_html != NULL) == (ticketed_board_uri != NULL) || !authorize || (!dispatch && !async)) {
        if (release) release(dispatch_data);
        ready(NULL, ready_data);
        return;
    }
    if (ticketed_board_uri) {
        g_autoptr(GUri) url = g_uri_parse(ticketed_board_uri, G_URI_FLAGS_ENCODED, NULL);
        g_autofree char *origin = url ? network_origin(url) : NULL;
        if (!origin || g_uri_get_fragment(url) ||
            !g_regex_match_simple("\\A/__metiq__/board/[^/]+/[^/]+/index\\.html\\z", g_uri_get_path(url), 0, 0) ||
            !g_uri_get_query(url) || !g_regex_match_simple("\\Abt=[^&]+\\z", g_uri_get_query(url), 0, 0)) {
            if (release) release(dispatch_data);
            ready(NULL, ready_data);
            return;
        }
    }
    g_autofree char *directory = g_dir_make_tmp("metiq-component-XXXXXX", NULL);
    if (!directory) {
        if (release) release(dispatch_data);
        ready(NULL, ready_data);
        return;
    }
    Scripted *state = g_new0(Scripted, 1);
    state->directory = g_steal_pointer(&directory);
    state->board = ticketed_board_uri != NULL;
    g_autofree char *uuid = g_uuid_string_random();
    state->uri = state->board ? g_strdup(ticketed_board_uri) : g_strdup_printf("metiq-component://%s/index", uuid);
    state->html = g_strdup(mcp_html);
    state->authorize = authorize;
    state->dispatch = dispatch;
    state->dispatch_async = async;
    state->data = dispatch_data;
    state->release = release;
    state->ready = ready;
    state->ready_data = ready_data;
    json_auto_t *rules = json_pack("[{s:{s:s},s:{s:s}}]", "trigger", "url-filter", ".*", "action", "type", "block");
    allow_filter(rules, state->uri, "$");
    allow_filter(rules, "data:", "");
    g_autoptr(GString) connect = g_string_new(NULL);
    for (; granted_origins && *granted_origins; granted_origins++) {
        g_autoptr(GUri) uri = g_uri_parse(*granted_origins, G_URI_FLAGS_NONE, NULL);
        g_autofree char *origin = uri ? network_origin(uri) : NULL;
        if (!origin || g_uri_get_query(uri) || g_uri_get_fragment(uri) ||
            (*g_uri_get_path(uri) && strcmp(g_uri_get_path(uri), "/"))) continue;
        allow_filter(rules, origin, "/");
        g_string_append_printf(connect, " %s", origin);
    }
    state->csp = g_strconcat("default-src 'none'; script-src 'unsafe-inline'; img-src data:; style-src 'unsafe-inline'; "
        "base-uri 'none'; form-action 'none'; connect-src", connect->len ? connect->str : " 'none'", NULL);
    g_autofree char *encoded = json_dumps(rules, JSON_COMPACT);
    g_autoptr(GBytes) bytes = g_bytes_new(encoded, strlen(encoded));
    g_autoptr(WebKitUserContentFilterStore) store = webkit_user_content_filter_store_new(state->directory);
    webkit_user_content_filter_store_save(store, "ContentPolicy", bytes, NULL, filter_ready, state);
#else
    (void) mcp_html; (void) ticketed_board_uri; (void) granted_origins; (void) authorize; (void) dispatch; (void) async;
    if (release) release(dispatch_data);
    ready(NULL, ready_data);
#endif
}

void metiq_web_component_new_scripted(const char *html, const char *board, const char *const *origins,
    MetiqWebAuthorize authorize, MetiqWebDispatch dispatch, void *data, GDestroyNotify release,
    MetiqWebReady ready, void *ready_data)
{
    new_scripted(html, board, origins, authorize, dispatch, NULL, data, release, ready, ready_data);
}

void metiq_web_component_new_board(const char *uri, const char *const *origins,
    MetiqWebAuthorize authorize, MetiqWebDispatchAsync dispatch, void *data, GDestroyNotify release,
    MetiqWebReady ready, void *ready_data)
{
    new_scripted(NULL, uri, origins, authorize, NULL, dispatch, data, release, ready, ready_data);
}

void metiq_web_component_new_mcp(const char *html, MetiqWebAuthorize authorize, MetiqWebDispatchAsync dispatch,
    void *data, GDestroyNotify release, MetiqWebReady ready, void *ready_data)
{
    new_scripted(html, NULL, NULL, authorize, NULL, dispatch, data, release, ready, ready_data);
}
