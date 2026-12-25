/* Included after main.c in the smoke-only executable. The installed binary
 * contains neither the synthetic vault nor the fixture control surface. */
#include <stdio.h>
#include <sodium.h>

static gchar *smoke_load(gpointer data, const gchar *profile, const gchar *slot,
                         GCancellable *cancel, GError **error)
{
    if (g_cancellable_set_error_if_cancelled(cancel, error)) return NULL;
    if (!strcmp(slot, "seed"))
        return g_strdup("2a00000000000000000000000000000000000000000000000000000000000000");
    g_autofree gchar *key = g_strconcat(profile, ":", slot, NULL);
    return g_strdup(g_hash_table_lookup(data, key));
}

static void smoke_wipe(gpointer data)
{
    app_wipe_entry_copy(data);
    g_free(data);
}

static gboolean smoke_store(gpointer data, const gchar *profile, const gchar *slot,
                            const gchar *value, GCancellable *cancel, GError **error)
{
    if (g_cancellable_set_error_if_cancelled(cancel, error)) return FALSE;
    g_hash_table_replace(data, g_strconcat(profile, ":", slot, NULL), g_strdup(value));
    return TRUE;
}

static MetiqVault *smoke_vault(void)
{
    GHashTable *slots = g_hash_table_new_full(g_str_hash, g_str_equal, g_free, smoke_wipe);
    return metiq_vault_new(smoke_load, smoke_store, slots, (GDestroyNotify)g_hash_table_unref);
}

static void receipt(const char *s)
{
    puts(s);
    fflush(stdout);
}

static gboolean smoke_quit(gpointer data)
{
    quit(data);
    return G_SOURCE_REMOVE;
}

static gboolean smoke_send(gpointer data);

/* Wait for both the live subscription and the setup alert to close before
 * exercising the no-tray window path. */
static void smoke_paired(WorkspaceWindow *w)
{
    if (w->smoke_step != 1 || !g_object_get_data(G_OBJECT(w->window), "smoke-ready") ||
        !g_object_get_data(G_OBJECT(w->window), "smoke-dialog-closed")) return;
    receipt("paired and subscribed");
    w->smoke_step = 2;
    g_idle_add(smoke_send, w);
}

static gboolean smoke_send(gpointer data)
{
    WorkspaceWindow *w = data;
    select_session(w, "contract-live", "main");
    gtk_editable_set_text(GTK_EDITABLE(UI(w, "message")), "Say contract ok");
    g_action_group_activate_action(G_ACTION_GROUP(w->desktop->app), "send", NULL);
    return G_SOURCE_REMOVE;
}

/* Optional G7 lane: use a build stamped at or above the management minima.
 * Requests use the same gates and live controller as the visible pages. */
static const struct { const char *route, *feature, *method; } g7_reads[] = {
    {"settings", "typed-settings-read", "config.desktopSchema"},
    {"settings", "typed-settings-read", "config.desktopGet"},
    {"connections", "channels-read", "channels.status"},
    {"capabilities", "plugins-read", "plugins.list"},
    {"capabilities", "skills-read", "skills.status"},
    {"capabilities", "mcp-read", "mcp.list"},
    {"settings", "user-badge", "users.self"},
    {"settings", "agents-read", "agents.list"},
    {"tasks", "task-read", "tasks.list"},
    {"routines", "routine-read", "cron.list"},
    {"library", "artifact-library", "artifacts.list"},
    {"overview", "daemon-health", "health"},
    {"overview", "usage", "usage.status"},
    {"diagnostics", "doctor", "diagnostics.doctor"},
};

static gboolean smoke_g7_read(gpointer data);

static void smoke_g7_result(SurfaceStatus status, const json_t *payload, gpointer data)
{
    WorkspaceWindow *w = data;
    guint i = GPOINTER_TO_UINT(g_object_get_data(G_OBJECT(w->window), "smoke-g7-read"));
    g_autofree char *label = g_strdup_printf("G7 fixture %s: %s", g7_reads[i].route, g7_reads[i].method);
    receipt(label);
    g_assert_cmpint(status, ==, SURFACE_OK);
    g_assert_true(json_is_object(payload) || json_is_array(payload));
    g_object_set_data(G_OBJECT(w->window), "smoke-g7-read", GUINT_TO_POINTER(i + 1));
    g_idle_add(smoke_g7_read, w);
}

static gboolean smoke_g7_read(gpointer data)
{
    WorkspaceWindow *w = data;
    guint i = GPOINTER_TO_UINT(g_object_get_data(G_OBJECT(w->window), "smoke-g7-read"));
    if (i == G_N_ELEMENTS(g7_reads)) {
        receipt("G7 management pages read (loopback fixtures)");
        return smoke_quit(w);
    }
    navigate(w, g7_reads[i].route, TRUE);
    g_assert_cmpstr(w->route, ==, g7_reads[i].route);
    g_autoptr(json_t) params = json_object();
    app_surface_call(controller(w), app_surface_feature(g7_reads[i].feature), g7_reads[i].method,
                     params, smoke_g7_result, w);
    return G_SOURCE_REMOVE;
}

static void smoke_changed(WorkspaceWindow *w, AppChange which)
{
    AppState state = app_controller_state(controller(w));
    if (which == APP_STATE && state == APP_READY && w->smoke_step == 1) {
        g_object_set_data(G_OBJECT(w->window), "smoke-ready", GINT_TO_POINTER(1));
        smoke_paired(w);
    }
    if (which == APP_CHAT && state == APP_READY && w->smoke_step == 2 &&
        !strcmp(gtk_label_get_text(GTK_LABEL(UI(w, "preview"))), "contract ")) {
        w->smoke_step = 3;
        /* The isolated app has no tray. Close must keep the window
         * recoverable and must not interrupt the streamed terminal push. */
        g_assert_false(app_os_has_tray(w->desktop->os));
        gtk_window_close(w->window);
        g_assert_true(gtk_widget_get_visible(GTK_WIDGET(w->window)));
        receipt("provisional reply rendered");
    }
    if (which == APP_CHAT && w->smoke_step == 3 &&
        !g_strcmp0(app_controller_run_status(controller(w)), "Reply complete")) {
        const MetiqChatPreview *p = app_controller_preview(controller(w));
        if (p->text && !strcmp(p->text, "contract ok")) {
            workspace_open(w->desktop);
            g_assert_true(gtk_widget_get_visible(GTK_WIDGET(w->window)));
            receipt("terminal reply rendered");
            w->smoke_step = 4;
            g_idle_add(g_getenv("METIQ_SMOKE_G7") ? smoke_g7_read : smoke_quit, w);
        }
    }
    if (which == APP_STATE && w->smoke_step > 0 && state >= APP_DENIED && state < APP_STOPPED) {
        g_printerr("GTK smoke: unexpected desktop state %d: %s\n", state,
                   adw_banner_get_title(ADW_BANNER(UI(w, "banner"))));
        w->desktop->exit_status = 1;
        g_idle_add(smoke_quit, w);
    }
}

static void smoke_dialog_closed(AdwDialog *dialog, WorkspaceWindow *w)
{
    g_object_set_data(G_OBJECT(dialog), "smoke-closed", GINT_TO_POINTER(1));
    g_object_set_data(G_OBJECT(w->window), "smoke-dialog-closed", GINT_TO_POINTER(1));
    smoke_paired(w);
}

static gboolean smoke_close_dialog(GtkWidget *widget, GdkFrameClock *clock, gpointer data)
{
    (void)clock; (void)data;
    if (g_object_get_data(G_OBJECT(widget), "smoke-closed")) return G_SOURCE_REMOVE;
    adw_dialog_close(ADW_DIALOG(widget));
    return g_object_get_data(G_OBJECT(widget), "smoke-closed") ? G_SOURCE_REMOVE : G_SOURCE_CONTINUE;
}

static GtkButton *smoke_connect_button(GtkWidget *root)
{
    if (GTK_IS_BUTTON(root) && !g_strcmp0(gtk_button_get_label(GTK_BUTTON(root)), "_Connect to a Daemon"))
        return GTK_BUTTON(root);
    for (GtkWidget *child = gtk_widget_get_first_child(root); child; child = gtk_widget_get_next_sibling(child)) {
        GtkButton *button = smoke_connect_button(child);
        if (button) return button;
    }
    return NULL;
}

static gboolean smoke_connect_existing(GtkWidget *wizard, GdkFrameClock *clock G_GNUC_UNUSED, gpointer data)
{
    WorkspaceWindow *w = data;
    GtkButton *button = smoke_connect_button(wizard);
    g_assert_nonnull(button);
    g_signal_emit_by_name(button, "clicked");
    AdwDialog *dialog = adw_application_window_get_visible_dialog(ADW_APPLICATION_WINDOW(w->window));
    g_assert_true(ADW_IS_ALERT_DIALOG(dialog));
    Setup *s = g_object_get_data(G_OBJECT(dialog), "setup");
    const char *endpoint = g_getenv("METIQ_SMOKE_ENDPOINT"), *boot = g_getenv("METIQ_SMOKE_BOOTSTRAP");
    g_assert_nonnull(endpoint);
    g_assert_nonnull(boot);
    gtk_editable_set_text(GTK_EDITABLE(s->endpoint), endpoint);
    gtk_editable_set_text(GTK_EDITABLE(s->path), boot);
    if (g_getenv("METIQ_SMOKE_G7")) adw_switch_row_set_active(s->administrator, TRUE);
    g_signal_emit_by_name(dialog, "response", "pair");
    g_assert_nonnull(w->profile);
    /* Dismiss from the frame clock: libadwaita 1.5 may defer sheet map. */
    g_signal_connect(dialog, "closed", G_CALLBACK(smoke_dialog_closed), w);
    gtk_widget_add_tick_callback(GTK_WIDGET(dialog), smoke_close_dialog, NULL, NULL);
    return G_SOURCE_REMOVE;
}

static void smoke_start(WorkspaceWindow *w)
{
    // A prepend must preserve the model item the viewport already anchors to.
    GtkListView *timeline = GTK_LIST_VIEW(UI(w, "chat_timeline"));
    GListModel *items = G_LIST_MODEL(gtk_list_view_get_model(timeline));
    g_autoptr(json_t) recent = json_pack("[{s:s,s:s}]", "role", "assistant", "text", "Current");
    update_timeline(w, recent);
    g_autoptr(GObject) anchor = g_list_model_get_item(items, 0);
    g_assert_nonnull(anchor);
    g_autoptr(json_t) older = json_pack("[{s:s,s:s},{s:s,s:s}]", "role", "user", "text", "Older",
                                       "role", "assistant", "text", "Current");
    update_timeline(w, older);
    g_autoptr(GObject) same = g_list_model_get_item(items, 1);
    g_assert_true(anchor == same);
    update_timeline(w, NULL);
    g_assert_cmpuint(g_list_model_get_n_items(items), ==, 0);

    w->smoke_step = 1;
    g_action_group_activate_action(G_ACTION_GROUP(w->desktop->app), "add", NULL);
    AdwDialog *wizard = adw_application_window_get_visible_dialog(ADW_APPLICATION_WINDOW(w->window));
    g_assert_nonnull(wizard);
    g_assert_false(ADW_IS_ALERT_DIALOG(wizard));
    gtk_widget_add_tick_callback(GTK_WIDGET(wizard), smoke_connect_existing, w, NULL);
}
