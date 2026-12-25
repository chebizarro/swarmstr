#include "os-integration.h"

#ifdef METIQ_HAVE_INDICATOR
#include <ayatana-appindicator.h>
#endif

struct AppOSIntegration {
    GApplication *app;
    char *profile, *last_run;
    GHashTable *approvals;
    AppFence fence;
    gboolean listening;
#ifdef METIQ_HAVE_INDICATOR
    AppIndicator *indicator;
    GMenu *menu;
    GSimpleActionGroup *actions;
    AppOSRestore restore;
    gpointer data;
    gboolean connected;
#endif
};

gboolean app_os_local(const char *feature)
{
    const MetiqDesktopFeatureRule *rule = app_surface_feature(feature);
    return rule && !rule->linux_exception && !g_strcmp0(rule->grant_predicate, "local") &&
        !g_strcmp0(rule->status, "local");
}

gboolean app_os_can_open(AppController *c, const char *feature)
{
    return c && app_controller_state(c) == APP_READY && app_surface_gate(c, app_surface_feature(feature)) == SURFACE_OK;
}

gboolean app_os_route(GVariant *value, const char **profile, const char **section, const char **session)
{
    if (!value || !g_variant_is_of_type(value, G_VARIANT_TYPE("(sss)"))) return FALSE;
    g_variant_get(value, "(&s&s&s)", profile, section, session);
    if (!g_uuid_string_is_valid(*profile)) return FALSE;
    if (!strcmp(*section, "inbox")) return !**session;
    if (strcmp(*section, "session") || !**session || strlen(*session) > 512) return FALSE;
    for (const char *p = *session; *p; p = g_utf8_next_char(p))
        if (g_unichar_iscntrl(g_utf8_get_char(p))) return FALSE;
    return TRUE;
}

#ifdef METIQ_HAVE_INDICATOR
static void tray_action(GSimpleAction *action, GVariant *target, gpointer data)
{
    GApplication *app = data;
    const char *name = g_action_get_name(G_ACTION(action));
    g_action_group_activate_action(G_ACTION_GROUP(app), name, target);
}

static void tray_activate(AppIndicator *indicator G_GNUC_UNUSED, gint x G_GNUC_UNUSED, gint y G_GNUC_UNUSED, gpointer data)
{
    AppOSIntegration *os = data;
    os->restore(os->data);
}

static void tray_connection(AppIndicator *indicator G_GNUC_UNUSED, gboolean connected, gpointer data)
{
    AppOSIntegration *os = data;
    gboolean lost = os->connected && !connected;
    os->connected = connected;
    if (lost) os->restore(os->data);
    g_action_group_activate_action(G_ACTION_GROUP(os->app), "wake-talk-state", NULL);
}

static void menu_route(GMenu *menu, const char *title, const char *profile, const char *section, const char *session)
{
    g_autoptr(GMenuItem) item = g_menu_item_new(title, NULL);
    g_menu_item_set_action_and_target(item, "indicator.notification-route", "(sss)", profile, section, session);
    g_menu_append_item(menu, item);
}
#endif

AppOSIntegration *app_os_new(GApplication *app, AppOSRestore restore G_GNUC_UNUSED, gpointer data G_GNUC_UNUSED)
{
    AppOSIntegration *os = g_new0(AppOSIntegration, 1);
    os->app = app;
#ifdef METIQ_HAVE_INDICATOR
    if (app_os_local(METIQ_DESKTOP_FEATURE_status_item)) {
        os->restore = restore;
        os->data = data;
        os->menu = g_menu_new();
        os->actions = g_simple_action_group_new();
        const GActionEntry actions[] = {
            {.name = "os-open", .activate = tray_action},
            {.name = "os-quick-entry", .activate = tray_action},
            {.name = "os-service-status", .activate = tray_action},
            {.name = "notification-route", .activate = tray_action, .parameter_type = "(sss)"},
            {.name = "quit", .activate = tray_action},
        };
        g_action_map_add_action_entries(G_ACTION_MAP(os->actions), actions, G_N_ELEMENTS(actions), app);
        os->indicator = app_indicator_new("org.metiq.Desktop", "network-offline", APP_INDICATOR_CATEGORY_APPLICATION_STATUS);
        app_indicator_set_menu(os->indicator, os->menu);
        app_indicator_set_actions(os->indicator, os->actions);
        g_signal_connect(os->indicator, "activate-event", G_CALLBACK(tray_activate), os);
        g_signal_connect(os->indicator, "connection-changed", G_CALLBACK(tray_connection), os);
        app_indicator_set_status(os->indicator, APP_INDICATOR_STATUS_ACTIVE);
    }
#endif
    return os;
}

void app_os_free(AppOSIntegration *os)
{
    if (!os) return;
#ifdef METIQ_HAVE_INDICATOR
    if (os->indicator) g_signal_handlers_disconnect_by_data(os->indicator, os);
    g_clear_object(&os->indicator);
    g_clear_object(&os->menu);
    g_clear_object(&os->actions);
#endif
    g_clear_pointer(&os->approvals, g_hash_table_unref);
    g_free(os->profile);
    g_free(os->last_run);
    g_free(os);
}

gboolean app_os_has_tray(AppOSIntegration *os G_GNUC_UNUSED)
{
#ifdef METIQ_HAVE_INDICATOR
    return os && os->connected;
#else
    return FALSE;
#endif
}

static void notify(AppOSIntegration *os, const char *section, const char *session)
{
    gboolean review = !strcmp(section, "inbox");
    g_autoptr(GVariant) target = g_variant_ref_sink(g_variant_new("(sss)", os->profile, section, session));
    const char *p, *s, *key;
    if (!app_os_route(target, &p, &s, &key)) return;
    g_autoptr(GNotification) notification = g_notification_new(review ? "Approval Requested" : "Session Updated");
    g_notification_set_body(notification, review ? "Open Metiq to review the request." : "Open Metiq to view the session.");
    g_notification_set_default_action_and_target_value(notification, "app.notification-route", target);
    g_notification_add_button_with_target_value(notification, review ? "Review Request" : "Open Session",
        "app.notification-route", target);
    g_autofree char *id = g_strdup_printf("%s-%s", os->profile, section);
    g_application_send_notification(os->app, id, notification);
}

void app_os_wake_listening(AppOSIntegration *os, gboolean listening)
{
    if (os) os->listening = listening;
}

void app_os_update(AppOSIntegration *os, AppController *c, const char *profile, AppChange which,
                   gboolean foreground, gboolean read_failed)
{
    if (!os) return;
    AppFence fence = c ? app_controller_fence(c) : (AppFence){0};
    if (g_strcmp0(os->profile, profile) || os->fence.owner != fence.owner ||
        os->fence.generation != fence.generation) {
        g_free(os->profile);
        os->profile = g_strdup(profile);
        os->fence = fence;
        g_clear_pointer(&os->approvals, g_hash_table_unref);
        g_clear_pointer(&os->last_run, g_free);
    }
    gboolean history = app_os_can_open(c, METIQ_DESKTOP_FEATURE_history);
    gboolean sessions = app_os_can_open(c, METIQ_DESKTOP_FEATURE_sessions);
    gboolean inbox = app_os_can_open(c, METIQ_DESKTOP_FEATURE_approvals_read);
    const json_t *rows = inbox ? app_controller_approvals(c) : NULL;
    gboolean notifications = profile && app_os_local(METIQ_DESKTOP_FEATURE_notification_routing);
    if (which == APP_APPROVALS && !read_failed && json_is_array(rows)) {
        GHashTable *ids = g_hash_table_new_full(g_str_hash, g_str_equal, g_free, NULL);
        gboolean added = FALSE;
        size_t i; json_t *row;
        json_array_foreach(rows, i, row) {
            const char *id = app_string(row, "id");
            if (!id || !*id) continue;
            g_hash_table_add(ids, g_strdup(id));
            added |= os->approvals && !g_hash_table_contains(os->approvals, id);
        }
        if (notifications && !foreground && added) notify(os, "inbox", "");
        g_clear_pointer(&os->approvals, g_hash_table_unref);
        os->approvals = ids;
    }
    if (which == APP_CHAT && history && sessions) {
        const MetiqChatPreview *preview = app_controller_preview(c);
        const char *session = app_controller_session(c);
        if (preview->terminal && preview->run && !g_strcmp0(preview->state, "final") &&
            g_strcmp0(os->last_run, preview->run)) {
            g_free(os->last_run);
            os->last_run = g_strdup(preview->run);
            if (notifications && !foreground && session) notify(os, "session", session);
        }
    }
#ifdef METIQ_HAVE_INDICATOR
    if (!os->indicator) return;
    const char *icon = "network-offline", *state = "Disconnected";
    switch (c ? app_controller_state(c) : APP_DISCONNECTED) {
    case APP_LOADING: case APP_PAIRING: case APP_RECONNECTING:
        icon = "network-transmit-receive"; state = "Connecting"; break;
    case APP_READY:
        icon = "emblem-ok"; state = "Ready";
        if (app_controller_busy(c)) { icon = "system-run"; state = "Active"; }
        if (json_array_size(rows)) { icon = "dialog-warning"; state = "Attention"; }
        break;
    case APP_FAILED: case APP_DENIED: case APP_LOCKED: case APP_UNSUPPORTED:
        icon = "dialog-warning"; state = "Attention"; break;
    default: break;
    }
    g_autofree char *summary = g_strdup_printf("Metiq: %s · %zu pending", state, json_array_size(rows));
    if (os->listening) {
        icon = "audio-input-microphone-symbolic";
        g_free(summary);
        summary = g_strdup("Metiq: Listening for Hey Metiq");
    }
    app_indicator_set_icon(os->indicator, icon, summary);
    app_indicator_set_tooltip(os->indicator, icon, summary, "");
    g_menu_remove_all(os->menu);
    g_menu_append(os->menu, "Open Metiq", "indicator.os-open");
    if (history && app_os_local(METIQ_DESKTOP_FEATURE_quick_entry))
        g_menu_append(os->menu, "Quick Entry", "indicator.os-quick-entry");
    if (profile && sessions && history) {
        g_autoptr(GMenu) recent = g_menu_new();
        const json_t *list = json_object_get(app_controller_sessions(c), "sessions");
        for (size_t i = 0; i < MIN(5, json_array_size(list)); i++) {
            const char *key = app_string(json_array_get(list, i), "key");
            if (!key || !*key) continue;
            g_autofree char *label = g_strdup_printf("Session %zu", i + 1);
            menu_route(recent, label, profile, "session", key);
        }
        if (g_menu_model_get_n_items(G_MENU_MODEL(recent))) g_menu_append_submenu(os->menu, "Recent Sessions", G_MENU_MODEL(recent));
    }
    if (profile && inbox) menu_route(os->menu, "Inbox", profile, "inbox", "");
    if (app_os_local(METIQ_DESKTOP_FEATURE_daemon_service))
        g_menu_append(os->menu, "Local Service Status", "indicator.os-service-status");
    g_menu_append(os->menu, "Quit Metiq", "indicator.quit");
#endif
}
