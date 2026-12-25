#include "webview-host.h"

struct _MetiqWebComponentHost { GtkBox parent_instance; };
G_DEFINE_FINAL_TYPE(MetiqWebComponentHost, metiq_web_component_host, GTK_TYPE_BOX)

static void metiq_web_component_host_class_init(MetiqWebComponentHostClass *klass) { (void) klass; }
static void metiq_web_component_host_init(MetiqWebComponentHost *host) { (void) host; }

#ifdef METIQ_HAVE_WEBKIT
#include <webkit/webkit.h>

static gboolean decide(WebKitWebView *view, WebKitPolicyDecision *decision,
                       WebKitPolicyDecisionType type, gpointer data)
{
    (void) data;
    if (type == WEBKIT_POLICY_DECISION_TYPE_NAVIGATION_ACTION) {
        WebKitNavigationAction *action = webkit_navigation_policy_decision_get_navigation_action(
            WEBKIT_NAVIGATION_POLICY_DECISION(decision));
        const char *uri = webkit_uri_request_get_uri(webkit_navigation_action_get_request(action));
        if (g_object_steal_data(G_OBJECT(view), "metiq-initial-document") &&
            !webkit_navigation_action_is_redirect(action) && !g_strcmp0(uri, "about:blank")) {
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
        if (!g_strcmp0(webkit_uri_response_get_uri(response), "about:blank") &&
            !g_strcmp0(webkit_uri_response_get_mime_type(response), "text/html")) {
            webkit_policy_decision_use(decision);
            return TRUE;
        }
    }
    webkit_policy_decision_ignore(decision);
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
    g_object_set_data(G_OBJECT(view), "metiq-initial-document", GINT_TO_POINTER(1));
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
