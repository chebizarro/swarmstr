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

static gboolean smoke_send(gpointer data)
{
    Desktop *w = data;
    select_session(w, "contract-live");
    gtk_editable_set_text(GTK_EDITABLE(UI(w, "message")), "Say contract ok");
    g_action_group_activate_action(G_ACTION_GROUP(w->app), "send", NULL);
    return G_SOURCE_REMOVE;
}

static void smoke_changed(Desktop *w, AppChange which)
{
    AppState state = app_controller_state(w->controller);
    if (which == APP_STATE && state == APP_READY && w->smoke_step == 1) {
        receipt("paired and subscribed");
        w->smoke_step = 2;
        g_idle_add(smoke_send, w);
    }
    if (which == APP_CHAT && state == APP_READY && w->smoke_step == 2 &&
        !strcmp(gtk_label_get_text(GTK_LABEL(UI(w, "preview"))), "contract ")) {
        w->smoke_step = 3;
        /* The terminal push must still arrive with the window hidden. */
        gtk_window_close(w->window);
        g_assert_false(gtk_widget_get_visible(GTK_WIDGET(w->window)));
        receipt("provisional reply rendered");
    }
    if (which == APP_CHAT && w->smoke_step == 3 &&
        !g_strcmp0(app_controller_run_status(w->controller), "Reply complete")) {
        const MetiqChatPreview *p = app_controller_preview(w->controller);
        if (p->text && !strcmp(p->text, "contract ok")) {
            receipt("terminal reply rendered");
            w->smoke_step = 4;
            g_idle_add(smoke_quit, w);
        }
    }
    if (which == APP_STATE && w->smoke_step > 0 && state >= APP_DENIED && state < APP_STOPPED) {
        g_printerr("Unexpected desktop state %d: %s\n", state,
                   adw_banner_get_title(ADW_BANNER(UI(w, "banner"))));
        w->exit_status = 1;
        g_idle_add(smoke_quit, w);
    }
}

static void smoke_start(Desktop *w)
{
    const char *endpoint = g_getenv("METIQ_SMOKE_ENDPOINT"), *boot = g_getenv("METIQ_SMOKE_BOOTSTRAP");
    g_assert_nonnull(endpoint);
    g_assert_nonnull(boot);
    w->smoke_step = 1;
    g_action_group_activate_action(G_ACTION_GROUP(w->app), "add", NULL);
    AdwDialog *dialog = adw_application_window_get_visible_dialog(ADW_APPLICATION_WINDOW(w->window));
    g_assert_true(ADW_IS_ALERT_DIALOG(dialog));
    g_object_ref(dialog);
    Setup *s = g_object_get_data(G_OBJECT(dialog), "setup");
    gtk_editable_set_text(GTK_EDITABLE(s->endpoint), endpoint);
    gtk_editable_set_text(GTK_EDITABLE(s->path), boot);
    g_signal_emit_by_name(dialog, "response", "pair");
    adw_dialog_close(dialog);
    g_object_unref(dialog);
    g_assert_nonnull(w->profile);
}
