#include "webview-host.h"

#ifdef METIQ_HAVE_WEBKIT
#include <webkit/webkit.h>

static void load_changed(WebKitWebView *view, WebKitLoadEvent event, gpointer data)
{
    (void) view;
    if (event == WEBKIT_LOAD_FINISHED) g_main_loop_quit(data);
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
    g_signal_connect(view, "load-changed", G_CALLBACK(load_changed), loop);
    g_main_loop_run(loop);
    g_assert_cmpstr(webkit_web_view_get_uri(view), ==, "about:blank");
    g_assert_cmpstr(webkit_web_view_get_title(view), ==, "Static preview");
    g_assert_cmpuint(requests, ==, 0);
    g_signal_handlers_disconnect_by_data(view, loop);
#else
    g_assert_false(metiq_web_component_engine_available());
    g_assert_null(metiq_web_component_new_static("<p>Unavailable</p>"));
#endif
}

int main(int argc, char **argv)
{
    g_test_init(&argc, &argv, NULL);
#ifdef METIQ_HAVE_WEBKIT
    gtk_init();
#endif
    g_test_add_func("/web-component/static-or-unavailable", static_component);
    return g_test_run();
}
