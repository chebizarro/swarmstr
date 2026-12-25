#include "signer-identity.h"
#include <grotto-panels.h>

int main(void)
{
    adw_init();
    const char *resources[] = {
        "identity-panel.ui", "apps-panel.ui", "activity-panel.ui", "remote-panel.ui",
        "icons/scalable/actions/grotto-qr-code-symbolic.svg",
    };
    for (guint i = 0; i < G_N_ELEMENTS(resources); i++) {
        g_autofree char *path = g_strconcat("/org/nostr/GrottoPanels/", resources[i], NULL);
        g_autoptr(GBytes) bytes = g_resources_lookup_data(path, G_RESOURCE_LOOKUP_FLAGS_NONE, NULL);
        g_assert_nonnull(bytes);
        g_assert_cmpuint(g_bytes_get_size(bytes), >, 0);
    }

    const char *npub = "npub1p3k7tpfvtknd3q5fqavg0x2trj8ldk5as65qawaz7av69v8sv7yqdwa37d";
    g_assert_null(app_signer_identity_new(NULL));
    g_assert_null(app_signer_identity_new("nsec1not-public"));
    GtkWidget *identity = app_signer_identity_new(npub);
    g_assert_true(GROTTO_IS_IDENTITY_PANEL(identity));
    GrottoPanelsService *service = grotto_panel_get_service(GROTTO_PANEL(identity));
    GListModel *identities = grotto_panels_service_get_model(service, GROTTO_PANELS_IDENTITIES);
    g_assert_cmpuint(g_list_model_get_n_items(identities), ==, 1);
    g_autoptr(GrottoPanelsItem) item = g_list_model_get_item(identities, 0);
    g_assert_cmpstr(grotto_panels_item_get_metadata(item)->public_key, ==, npub);
    g_assert_null(grotto_panels_service_get_model(service, GROTTO_PANELS_REQUESTS));
    for (int command = 0; command < GROTTO_PANEL_N_COMMANDS; command++)
        g_assert_false(grotto_panel_can_command(GROTTO_PANEL(identity), command));

    GtkWidget *panels[] = {
        identity, grotto_apps_panel_new(NULL), grotto_activity_panel_new(NULL),
        grotto_remote_panel_new(NULL),
    };
    g_assert_true(GROTTO_IS_APPS_PANEL(panels[1]));
    g_assert_true(GROTTO_IS_ACTIVITY_PANEL(panels[2]));
    g_assert_true(GROTTO_IS_REMOTE_PANEL(panels[3]));
    GtkWindow *window = GTK_WINDOW(adw_window_new());
    gtk_window_set_default_size(window, 360, 640);
    for (guint i = 0; i < G_N_ELEMENTS(panels); i++) {
        adw_window_set_content(ADW_WINDOW(window), panels[i]);
        gtk_window_present(window);
        g_assert_true(gtk_widget_get_mapped(panels[i]));
    }
    gtk_window_destroy(window);
    return 0;
}
