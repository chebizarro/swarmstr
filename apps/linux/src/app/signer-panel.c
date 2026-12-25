#include "signer-panel.h"
#include "signer-identity.h"
#include "metiq-signer.h"
#include <qrencode.h>
#include <sodium.h>
#include <string.h>

#define PANEL "metiq-signer-panel"

typedef struct {
    GtkWindow *window;
    AdwDialog *dialog, *identity;
    AdwComboRow *backend;
    GtkEditable *input;
    GtkWidget *qr, *browser, *controls, *connect, *disconnect, *rotate, *details;
    GtkLabel *status, *npub;
    GtkSpinner *spinner;
    char *slot;
    MetiqSigner *signer;
    guint signer_backend, epoch;
    GCancellable *cancel;
    GSourceFunc idle;
    gpointer idle_data;
} Panel;

typedef struct {
    GtkWindow *window;
    guint backend;
    char *slot;
    MetiqSigner *remote;
    gboolean rotate;
    GMainContext *context;
} Work;

static void panel_free(gpointer data)
{
    Panel *p = data;
    metiq_signer_free(p->signer);
    g_free(p->slot);
    g_free(p);
}

static void work_free(gpointer data)
{
    Work *w = data;
    metiq_signer_free(w->remote);
    g_object_unref(w->window);
    g_main_context_unref(w->context);
    g_free(w->slot);
    g_free(w);
}

static void redraw(Panel *p)
{
    if (!p->dialog) return;
    guint index = adw_combo_row_get_selected(p->backend);
    gtk_widget_set_visible(GTK_WIDGET(p->input), index == 1 || index == 2);
    adw_preferences_row_set_title(ADW_PREFERENCES_ROW(p->input), index == 1 ? "Bunker URI" : "Signer relay address");
    gtk_widget_set_sensitive(p->controls, !p->cancel && !p->signer);
    gtk_widget_set_sensitive(p->connect, !p->cancel && !p->signer);
    gtk_widget_set_sensitive(p->disconnect, p->cancel || p->signer);
    gtk_widget_set_visible(p->rotate, p->signer && p->signer_backend != 0);
    gtk_button_set_label(GTK_BUTTON(p->disconnect), p->cancel ? "_Cancel" : "_Disconnect");
    if (p->cancel) gtk_spinner_start(p->spinner);
    else gtk_spinner_stop(p->spinner);
    g_autofree char *npub = p->signer ? metiq_signer_npub(p->signer) : NULL;
    gtk_label_set_text(p->npub, npub ? npub : "Not connected");
    gtk_widget_set_visible(p->details, npub != NULL);
}

static void selected(GObject *obj G_GNUC_UNUSED, GParamSpec *spec G_GNUC_UNUSED, gpointer data)
{
    Panel *p = data;
    gtk_editable_set_text(p->input, "");
    redraw(p);
}

static void clear_qr(Panel *p)
{
    gtk_widget_set_visible(p->qr, FALSE);
    gtk_drawing_area_set_draw_func(GTK_DRAWING_AREA(p->qr), NULL, NULL, NULL);
    gtk_widget_set_visible(p->browser, FALSE);
    gtk_link_button_set_uri(GTK_LINK_BUTTON(p->browser), "");
}

static void dialog_closed(AdwDialog *dialog G_GNUC_UNUSED, gpointer data)
{
    Panel *p = data;
    if (p->identity) adw_dialog_force_close(p->identity);
    p->epoch++;
    if (p->cancel) g_cancellable_cancel(p->cancel);
    gtk_editable_set_text(p->input, "");
    clear_qr(p);
    p->dialog = NULL;
}

void app_signer_reset(GtkWindow *window)
{
    Panel *p = g_object_get_data(G_OBJECT(window), PANEL);
    if (!p) return;
    if (p->dialog) adw_dialog_force_close(p->dialog);
    if (p->cancel) g_cancellable_cancel(p->cancel);
    g_clear_pointer(&p->signer, metiq_signer_free);
}

gboolean app_signer_busy(GtkWindow *window)
{
    Panel *p = g_object_get_data(G_OBJECT(window), PANEL);
    return p && p->cancel;
}

void app_signer_on_idle(GtkWindow *window, GSourceFunc idle, gpointer data)
{
    Panel *p = g_object_get_data(G_OBJECT(window), PANEL);
    if (p) { p->idle = idle; p->idle_data = data; }
}

static void qr_draw(GtkDrawingArea *area G_GNUC_UNUSED, cairo_t *cr, int width, int height, gpointer data)
{
    QRcode *qr = data;
    int scale = MIN(width, height) / (qr->width + 8);
    if (!scale) return;
    cairo_set_source_rgb(cr, 1, 1, 1);
    cairo_paint(cr);
    cairo_set_source_rgb(cr, 0, 0, 0);
    int ox = (width - qr->width * scale) / 2, oy = (height - qr->width * scale) / 2;
    for (int y = 0; y < qr->width; y++)
        for (int x = 0; x < qr->width; x++)
            if (qr->data[y * qr->width + x] & 1)
                cairo_rectangle(cr, ox + x * scale, oy + y * scale, scale, scale);
    cairo_fill(cr);
}

static void qr_free(gpointer data)
{
    QRcode *qr = data;
    sodium_memzero(qr->data, qr->width * qr->width);
    QRcode_free(qr);
}

typedef struct { GtkWindow *window; GCancellable *cancel; char *url; } Authorize;
static void authorize_free(gpointer data)
{
    Authorize *a = data;
    sodium_memzero(a->url, strlen(a->url));
    g_free(a->url);
    g_object_unref(a->cancel);
    g_object_unref(a->window);
    g_free(a);
}

static gboolean show_authorization(gpointer data)
{
    Authorize *a = data;
    Panel *p = g_object_get_data(G_OBJECT(a->window), PANEL);
    if (p && p->cancel == a->cancel && !g_cancellable_is_cancelled(a->cancel) && p->dialog) {
        g_autoptr(GUri) uri = g_uri_parse(a->url, 0, NULL);
        g_autofree char *label = g_strdup_printf("Authorize at %s", g_uri_get_host(uri));
        gtk_link_button_set_uri(GTK_LINK_BUTTON(p->browser), a->url);
        gtk_button_set_label(GTK_BUTTON(p->browser), label);
        gtk_widget_set_visible(p->browser, TRUE);
        gtk_label_set_text(p->status, "The signer requires browser authorization. Verify the site before opening it.");
    }
    return G_SOURCE_REMOVE;
}

static void authorization(const char *url, gpointer data)
{
    GTask *task = data;
    Work *w = g_task_get_task_data(task);
    Authorize *a = g_new(Authorize, 1);
    *a = (Authorize){g_object_ref(w->window), g_object_ref(g_task_get_cancellable(task)), g_strdup(url)};
    g_main_context_invoke_full(w->context, G_PRIORITY_DEFAULT, show_authorization, a, authorize_free);
}

static void pair_work(GTask *task, gpointer source G_GNUC_UNUSED, gpointer data, GCancellable *cancel)
{
    Work *w = data;
    g_autoptr(GError) error = NULL;
    MetiqSigner *s = NULL;
    if (w->backend == 0) s = metiq_signer_dbus(cancel, &error);
    else if (w->backend == 3) s = w->rotate ? metiq_signer_rotate_local(w->slot, NULL, cancel, &error) :
                                              metiq_signer_local(w->slot, TRUE, NULL, cancel, &error);
    else if (metiq_signer_pair(w->remote, cancel, authorization, task, &error)) s = g_steal_pointer(&w->remote);
    g_clear_pointer(&w->remote, metiq_signer_free);
    if (s) g_task_return_pointer(task, s, (GDestroyNotify)metiq_signer_free);
    else g_task_return_error(task, g_steal_pointer(&error));
}

static const char *pair_error(GError *e)
{
    if (g_error_matches(e, G_IO_ERROR, G_IO_ERROR_CANCELLED)) return "Connection cancelled.";
    g_autofree char *code = g_dbus_error_get_remote_error(e);
    if (code && g_str_has_suffix(code, ".ApprovalDenied")) return "The local signer denied approval.";
    if (code && g_str_has_suffix(code, ".NoApprovalAgent")) return "Open the local signer’s approval app and try again.";
    if (code && g_str_has_suffix(code, ".ApprovalTimedOut")) return "The local signer’s approval request expired.";
    if (g_error_matches(e, G_IO_ERROR, G_IO_ERROR_PERMISSION_DENIED)) return "The signer or relay denied access, or the key is locked.";
    if (g_error_matches(e, G_IO_ERROR, G_IO_ERROR_TIMED_OUT)) return "The signer did not answer before the deadline.";
    return "Could not connect. Check that the signer and its selected relay or key store are available.";
}

static void paired(GObject *source G_GNUC_UNUSED, GAsyncResult *result, gpointer data)
{
    Panel *p = data;
    Work *w = g_task_get_task_data(G_TASK(result));
    g_autoptr(GError) error = NULL;
    g_autoptr(MetiqSigner) s = g_task_propagate_pointer(G_TASK(result), &error);
    g_clear_object(&p->cancel);
    if (p->dialog) {
        p->signer = g_steal_pointer(&s);
        p->signer_backend = w->backend;
        clear_qr(p);
        gtk_label_set_text(p->status, p->signer ? "Signer connected. The signer still controls which requests it approves." : pair_error(error));
        redraw(p);
    }
    if (p->idle) p->idle(p->idle_data);
}

static void connect_signer(GtkButton *button G_GNUC_UNUSED, gpointer data)
{
    Panel *p = data;
    if (p->cancel || p->signer) return;
    guint index = adw_combo_row_get_selected(p->backend);
    Work *w = g_new0(Work, 1);
    *w = (Work){.window = g_object_ref(p->window), .backend = index,
                .slot = g_strdup(p->slot), .context = g_main_context_ref_thread_default()};
    if (index == 1 || index == 2) {
        char *invite = NULL;
        const char *input = gtk_editable_get_text(p->input);
        w->remote = metiq_signer_remote(input, index == 2, &invite, NULL);
        GtkDrawingArea *area = GTK_DRAWING_AREA(p->qr);
        QRcode *qr = invite ? QRcode_encodeString8bit(invite, 0, QR_ECLEVEL_M) : NULL;
        if (invite) { sodium_memzero(invite, strlen(invite)); g_free(invite); }
        if (index == 1) gtk_editable_set_text(p->input, "");
        if (!w->remote || (index == 2 && !qr)) {
            work_free(w);
            if (qr) qr_free(qr);
            gtk_label_set_text(p->status, "Enter a valid bunker URI or a secure WebSocket relay address.");
            return;
        }
        if (qr) {
            gtk_drawing_area_set_draw_func(area, qr_draw, qr, qr_free);
            gtk_widget_set_visible(p->qr, TRUE);
        }
    }
    gtk_label_set_text(p->status, index == 0 ? "Approve the identity request in your local signer." :
                          index == 2 ? "Scan this private invitation with your signer. Do not share it." : "Connecting…");
    p->cancel = g_cancellable_new();
    g_autoptr(GTask) task = g_task_new(NULL, p->cancel, paired, p);
    g_task_set_task_data(task, w, work_free);
    g_task_run_in_thread(task, pair_work);
    redraw(p);
}

static void disconnect(GtkButton *button G_GNUC_UNUSED, gpointer data)
{
    Panel *p = data;
    p->epoch++;
    if (p->cancel) g_cancellable_cancel(p->cancel);
    g_clear_pointer(&p->signer, metiq_signer_free);
    clear_qr(p);
    gtk_label_set_text(p->status, "Disconnected locally. Revoke remembered permissions in your signer.");
    redraw(p);
}

static void rotate_confirmed(AdwAlertDialog *dialog, const char *response, gpointer data)
{
    Panel *p = data;
    if (strcmp(response, "rotate") || !p->dialog || p->cancel || !p->signer ||
        p->epoch != GPOINTER_TO_UINT(g_object_get_data(G_OBJECT(dialog), "epoch"))) return;
    guint backend = p->signer_backend;
    disconnect(NULL, p);
    if (backend != 3) {
        gtk_label_set_text(p->status, "Pair again with a fresh invitation or bunker URI. Revoke the old grant in the remote signer.");
        return;
    }
    Work *w = g_new0(Work, 1);
    *w = (Work){.window = g_object_ref(p->window), .backend = backend, .rotate = TRUE,
                .slot = g_strdup(p->slot), .context = g_main_context_ref_thread_default()};
    p->cancel = g_cancellable_new();
    g_autoptr(GTask) task = g_task_new(NULL, p->cancel, paired, p);
    g_task_set_task_data(task, w, work_free);
    g_task_run_in_thread(task, pair_work);
    gtk_label_set_text(p->status, "Replacing the device Nostr key…");
    redraw(p);
}

static void rotate_signer(GtkButton *button G_GNUC_UNUSED, gpointer data)
{
    Panel *p = data;
    if (!p->signer || p->cancel) return;
    gboolean local = p->signer_backend == 3;
    AdwAlertDialog *dialog = ADW_ALERT_DIALOG(adw_alert_dialog_new(local ? "Replace Device Nostr Key?" : "Rotate Remote Pairing?",
        local ? "The old Nostr key will be overwritten. Metiq will no longer be able to sign as that identity or decrypt its old messages." :
                "Metiq will disconnect and use a new client key next time you pair. This does not revoke the old grant at the remote signer."));
    adw_alert_dialog_add_responses(dialog, "cancel", "_Cancel", "rotate", "_Rotate", NULL);
    adw_alert_dialog_set_close_response(dialog, "cancel");
    if (local) adw_alert_dialog_set_response_appearance(dialog, "rotate", ADW_RESPONSE_DESTRUCTIVE);
    g_object_set_data(G_OBJECT(dialog), "epoch", GUINT_TO_POINTER(p->epoch));
    g_signal_connect(dialog, "response", G_CALLBACK(rotate_confirmed), p);
    adw_dialog_present(ADW_DIALOG(dialog), GTK_WIDGET(p->window));
}

static void identity_closed(AdwDialog *dialog G_GNUC_UNUSED, gpointer data)
{
    ((Panel *)data)->identity = NULL;
}

static void show_identity(GtkButton *button G_GNUC_UNUSED, gpointer data)
{
    Panel *p = data;
    if (!p->signer || !p->dialog || p->identity) return;
    g_autofree char *npub = metiq_signer_npub(p->signer);
    GtkWidget *view = app_signer_identity_new(npub);
    if (!view) {
        gtk_label_set_text(p->status, "Could not display the connected signer’s public identity.");
        return;
    }
    p->identity = adw_dialog_new();
    adw_dialog_set_title(p->identity, "Signer Identity");
    adw_dialog_set_content_width(p->identity, 460);
    adw_dialog_set_content_height(p->identity, 640);
    adw_dialog_set_child(p->identity, view);
    g_signal_connect(p->identity, "closed", G_CALLBACK(identity_closed), p);
    adw_dialog_present(p->identity, GTK_WIDGET(p->window));
}

static GtkLabel *label(GtkBox *box, const char *text, gboolean selectable)
{
    GtkLabel *label = GTK_LABEL(gtk_label_new(text));
    gtk_label_set_xalign(label, 0);
    gtk_label_set_wrap(label, TRUE);
    gtk_label_set_wrap_mode(label, PANGO_WRAP_WORD_CHAR);
    gtk_label_set_selectable(label, selectable);
    gtk_box_append(box, GTK_WIDGET(label));
    return label;
}

void app_signer_present(GtkWindow *window, const char *slot)
{
    Panel *p = g_object_get_data(G_OBJECT(window), PANEL);
    if (!p) {
        p = g_new0(Panel, 1);
        p->window = window;
        g_object_set_data_full(G_OBJECT(window), PANEL, p, panel_free);
    }
    if (p->dialog || p->cancel) return;
    g_free(p->slot);
    p->slot = g_strdup(slot);
    p->dialog = adw_dialog_new();
    adw_dialog_set_title(p->dialog, "Nostr Signer");
    adw_dialog_set_content_width(p->dialog, 460);
    adw_dialog_set_content_height(p->dialog, 640);
    g_signal_connect(p->dialog, "closed", G_CALLBACK(dialog_closed), p);
    AdwToolbarView *toolbar = ADW_TOOLBAR_VIEW(adw_toolbar_view_new());
    adw_toolbar_view_add_top_bar(toolbar, adw_header_bar_new());
    adw_dialog_set_child(p->dialog, GTK_WIDGET(toolbar));
    GtkScrolledWindow *scroll = GTK_SCROLLED_WINDOW(gtk_scrolled_window_new());
    gtk_scrolled_window_set_policy(scroll, GTK_POLICY_NEVER, GTK_POLICY_AUTOMATIC);
    adw_toolbar_view_set_content(toolbar, GTK_WIDGET(scroll));
    GtkBox *box = GTK_BOX(gtk_box_new(GTK_ORIENTATION_VERTICAL, 12));
    gtk_widget_set_margin_start(GTK_WIDGET(box), 18);
    gtk_widget_set_margin_end(GTK_WIDGET(box), 18);
    gtk_widget_set_margin_top(GTK_WIDGET(box), 18);
    gtk_widget_set_margin_bottom(GTK_WIDGET(box), 18);
    gtk_scrolled_window_set_child(scroll, GTK_WIDGET(box));
    AdwPreferencesGroup *group = ADW_PREFERENCES_GROUP(adw_preferences_group_new());
    p->controls = GTK_WIDGET(group);
    gtk_box_append(box, p->controls);
    AdwActionRow *identity = ADW_ACTION_ROW(adw_action_row_new());
    adw_preferences_row_set_title(ADW_PREFERENCES_ROW(identity), "Operator Nostr identity");
    adw_preferences_group_add(group, GTK_WIDGET(identity));
    p->backend = ADW_COMBO_ROW(adw_combo_row_new());
    adw_preferences_row_set_title(ADW_PREFERENCES_ROW(p->backend), "Signer");
    const char *options[] = {"Local Signer (NIP-55L)", "Remote Signer (Bunker URI)",
                              "Remote Signer (QR Invitation)", "Device Nostr Key (Secret Service)", NULL};
    g_autoptr(GtkStringList) names = gtk_string_list_new(options);
    adw_combo_row_set_model(p->backend, G_LIST_MODEL(names));
    if (p->signer) adw_combo_row_set_selected(p->backend, p->signer_backend);
    adw_preferences_group_add(group, GTK_WIDGET(p->backend));
    p->input = GTK_EDITABLE(adw_password_entry_row_new());
    adw_preferences_group_add(group, GTK_WIDGET(p->input));
    p->npub = label(box, "", TRUE);
    p->details = gtk_button_new_with_mnemonic("_Identity Details");
    gtk_widget_set_halign(p->details, GTK_ALIGN_START);
    gtk_box_append(box, p->details);
    g_signal_connect(p->details, "clicked", G_CALLBACK(show_identity), p);
    label(box, "Requested access: read the public key, sign message seals (kind 13), and encrypt or decrypt messages (NIP-44). This does not grant access to the daemon.", FALSE);
    p->status = label(box, "Choose a signer you trust. Connecting to Secret Service creates a Nostr key if none exists for this profile.", FALSE);
    p->spinner = GTK_SPINNER(gtk_spinner_new());
    gtk_box_append(box, GTK_WIDGET(p->spinner));
    p->qr = gtk_drawing_area_new();
    gtk_widget_set_size_request(p->qr, -1, 260);
    gtk_accessible_update_property(GTK_ACCESSIBLE(p->qr), GTK_ACCESSIBLE_PROPERTY_LABEL, "Private signer invitation QR code", -1);
    gtk_box_append(box, p->qr);
    p->browser = gtk_link_button_new("");
    gtk_box_append(box, p->browser);
    GtkBox *buttons = GTK_BOX(gtk_box_new(GTK_ORIENTATION_HORIZONTAL, 6));
    gtk_box_append(box, GTK_WIDGET(buttons));
    p->connect = gtk_button_new_with_mnemonic("_Connect");
    p->disconnect = gtk_button_new_with_mnemonic("_Disconnect");
    p->rotate = gtk_button_new_with_mnemonic("_Rotate…");
    gtk_widget_add_css_class(p->connect, "suggested-action");
    gtk_box_append(buttons, p->connect);
    gtk_box_append(buttons, p->disconnect);
    gtk_box_append(buttons, p->rotate);
    g_signal_connect(p->rotate, "clicked", G_CALLBACK(rotate_signer), p);
    g_signal_connect(p->connect, "clicked", G_CALLBACK(connect_signer), p);
    g_signal_connect(p->disconnect, "clicked", G_CALLBACK(disconnect), p);
    g_signal_connect(p->backend, "notify::selected", G_CALLBACK(selected), p);
    clear_qr(p);
    redraw(p);
    adw_dialog_present(p->dialog, GTK_WIDGET(window));
}
