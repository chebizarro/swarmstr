#include "connections.h"
#include "../service-controller.h"
#include <qrencode.h>

typedef struct {
    AppController *controller;
    AppFence fence;
    AdwPreferencesGroup *groups[6];
    GtkLabel *feedback;
    GtkPicture *qr;
    GtkLabel *code;
    GHashTable *denied;
    gboolean busy;
} Page;
typedef struct {
    GWeakRef page;
    AppController *controller;
    AppFence fence;
    const char *feature, *method, *refresh, *title, *secret;
    json_t *params;
    GtkEditable *first, *second; /* siblings of the initiating button */
    const char *first_key, *second_key;
} Action;

static Page *model(GtkWidget *page) { return g_object_get_data(G_OBJECT(page), "connections"); }
static void free_page(gpointer data)
{
    Page *p = data;
    g_hash_table_unref(p->denied);
    g_free(p);
}
static void free_action(gpointer data)
{
    Action *a = data;
    g_weak_ref_clear(&a->page);
    json_decref(a->params);
    g_free(a);
}
static void closure_free(gpointer data, GClosure *closure G_GNUC_UNUSED) { free_action(data); }
static gboolean same(AppFence a, AppFence b) { return a.owner == b.owner && a.generation == b.generation; }

GdkTexture *connections_qr(const char *value)
{
    if (!value || !*value || strlen(value) > 2000) return NULL;
    QRcode *qr = QRcode_encodeString8bit(value, 0, QR_ECLEVEL_M);
    if (!qr) return NULL;
    int width = (qr->width + 8) * 4;
    guint8 *pixels = g_malloc((gsize)width * width * 4);
    memset(pixels, 255, (gsize)width * width * 4);
    for (int y = 0; y < qr->width * 4; y++)
        for (int x = 0; x < qr->width * 4; x++)
            if (qr->data[y / 4 * qr->width + x / 4] & 1)
                memset(pixels + ((y + 16) * width + x + 16) * 4, 0, 3);
    QRcode_free(qr);
    g_autoptr(GBytes) bytes = g_bytes_new_take(pixels, (gsize)width * width * 4);
    return gdk_memory_texture_new(width, width, GDK_MEMORY_R8G8B8A8, bytes, width * 4);
}

const char *connections_link_value(const json_t *payload, const char *field)
{
    if (!g_strcmp0(field, "qr") || !g_strcmp0(field, "pairing_code"))
        payload = json_object_get(payload, "result");
    const char *value = app_string(payload, field);
    return value && *value ? value : NULL;
}

static void result(json_t *reply, const GError *error, gpointer data)
{
    Action *a = data;
    g_autoptr(GtkWidget) widget = g_weak_ref_get(&a->page);
    if (widget) {
        Page *p = model(widget);
        if (a->controller == p->controller && same(a->fence, p->fence)) {
            p->busy = FALSE;
            const json_t *remote = json_object_get(reply, "error");
            if (!reply || !json_is_true(json_object_get(reply, "ok"))) {
                const char *reason = app_string(json_object_get(remote, "details"), "code");
                const char *code = app_string(remote, "code");
                if (!g_strcmp0(reason, "METHOD_SCOPE_REQUIRED") || !g_strcmp0(reason, "METHOD_ROLE_DENIED") ||
                    !g_strcmp0(code, "NOT_PAIRED") || !g_strcmp0(code, "NOT_LINKED"))
                    g_hash_table_add(p->denied, (gpointer)a->method);
                connections_page_update(widget, p->controller, NULL);
                gtk_label_set_text(p->feedback, error || !reply ? "Action not confirmed. It was not retried." :
                    g_hash_table_contains(p->denied, a->method) ? "The daemon denied this action." : "The daemon rejected this action.");
            } else {
                const json_t *payload = json_object_get(reply, "payload");
                connections_page_update(widget, p->controller, NULL);
                if (a->secret) {
                    gboolean qr = !strcmp(a->secret, "qr");
                    const char *value = connections_link_value(payload, a->secret);
                    if (qr && value) {
                        g_autoptr(GdkTexture) texture = connections_qr(value);
                        gtk_picture_set_paintable(p->qr, GDK_PAINTABLE(texture));
                        gtk_widget_set_visible(GTK_WIDGET(p->qr), texture != NULL);
                        if (!texture) value = NULL;
                    } else if (value) {
                        gtk_label_set_text(p->code, value);
                        gtk_widget_set_visible(GTK_WIDGET(p->code), TRUE);
                    }
                    gtk_label_set_text(p->feedback, value ? "Use this value only with the intended device." :
                        "The daemon did not return the requested linking value.");
                } else gtk_label_set_text(p->feedback, "Action completed.");
            }
        }
    }
    free_action(a);
}

static void submit(Action *a, gboolean confirmed)
{
    g_autoptr(GtkWidget) widget = g_weak_ref_get(&a->page);
    if (!widget || !gtk_widget_get_mapped(widget)) { free_action(a); return; }
    Page *p = model(widget);
    if (p->busy || a->controller != p->controller || !same(a->fence, p->fence)) { free_action(a); return; }
    p->busy = TRUE;
    gtk_picture_set_paintable(p->qr, NULL);
    gtk_widget_set_visible(GTK_WIDGET(p->qr), FALSE);
    gtk_label_set_text(p->code, "");
    gtk_widget_set_visible(GTK_WIDGET(p->code), FALSE);
    if (!app_controller_connection_action(p->controller, a->fence, a->feature, a->method,
            a->params, confirmed, a->refresh, result, a)) {
        p->busy = FALSE;
        gtk_label_set_text(p->feedback, "Action unavailable on this connection.");
        free_action(a);
    }
}
static void confirmed(GObject *dialog, GAsyncResult *res, gpointer data)
{
    if (!g_strcmp0(adw_alert_dialog_choose_finish(ADW_ALERT_DIALOG(dialog), res), "confirm")) submit(data, TRUE);
    else free_action(data);
}

static void clicked(GtkButton *button, gpointer data)
{
    Action *template = data;
    g_autoptr(GtkWidget) widget = g_weak_ref_get(&template->page);
    if (!widget || model(widget)->busy) return;
    Action *a = g_new(Action, 1);
    *a = (Action){.controller = template->controller, .fence = template->fence,
        .feature = template->feature, .method = template->method, .refresh = template->refresh,
        .title = template->title, .secret = template->secret};

    g_weak_ref_init(&a->page, widget);
    a->params = json_deep_copy(template->params);
    GtkEditable *inputs[] = {template->first, template->second};
    const char *keys[] = {template->first_key, template->second_key};
    for (guint i = 0; i < 2; i++) {
        if (!inputs[i]) continue;
        g_autofree char *text = g_strdup(gtk_editable_get_text(inputs[i]));
        if (!*g_strstrip(text)) {
            gtk_label_set_text(model(widget)->feedback, "Fill in the required fields.");
            free_action(a);
            return;
        }
        json_object_set_new(a->params, keys[i], json_string(text));
    }
    if (!app_connection_destructive(a->method)) { submit(a, FALSE); return; }
    AdwAlertDialog *dialog = ADW_ALERT_DIALOG(adw_alert_dialog_new(a->title,
        "This action can interrupt access or remove credentials."));
    adw_alert_dialog_add_responses(dialog, "cancel", "Cancel", "confirm", a->title, NULL);
    adw_alert_dialog_set_close_response(dialog, "cancel");
    adw_alert_dialog_set_response_appearance(dialog, "confirm", ADW_RESPONSE_DESTRUCTIVE);
    adw_alert_dialog_choose(dialog, GTK_WIDGET(button), NULL, confirmed, a);
}

static AdwActionRow *row(AdwPreferencesGroup *group, const char *title, const char *subtitle)
{
    AdwActionRow *r = ADW_ACTION_ROW(adw_action_row_new());
    adw_preferences_row_set_title(ADW_PREFERENCES_ROW(r), title);
    adw_preferences_row_set_use_markup(ADW_PREFERENCES_ROW(r), FALSE);
    if (subtitle) adw_action_row_set_subtitle(r, subtitle);
    adw_preferences_group_add(group, GTK_WIDGET(r));
    return r;
}
static GtkEditable *field(AdwPreferencesGroup *group, const char *title)
{
    GtkWidget *entry = adw_entry_row_new();
    adw_preferences_row_set_title(ADW_PREFERENCES_ROW(entry), title);
    adw_preferences_group_add(group, entry);
    return GTK_EDITABLE(entry);
}
static Action *action(GtkWidget *page, AdwPreferencesGroup *group, const char *title,
                      const char *feature, const char *method, json_t *params,
                      const char *refresh, const char *secret)
{
    Page *p = model(page);
    gboolean allowed = p->controller && app_controller_state(p->controller) == APP_READY &&
        app_controller_connection_feature(p->controller, feature) && !g_hash_table_contains(p->denied, method);
    AdwActionRow *r = row(group, title, allowed ? NULL : "Unavailable on this connection");
    GtkWidget *button = gtk_button_new_with_label(title);
    gtk_widget_set_sensitive(button, allowed);
    gtk_widget_set_valign(button, GTK_ALIGN_CENTER);
    adw_action_row_add_suffix(r, button);
    Action *a = g_new0(Action, 1);
    g_weak_ref_init(&a->page, page);
    a->controller = p->controller;
    a->fence = p->fence; a->feature = feature; a->method = method; a->refresh = refresh; a->title = title;
    a->secret = secret; a->params = params;
    g_signal_connect_data(button, "clicked", G_CALLBACK(clicked), a, closure_free, 0);
    return a;
}

static void pair_rows(GtkWidget *page, AdwPreferencesGroup *g, gboolean device)
{
    Page *p = model(page);
    const char *feature = device ? "device-management" : "node-management";
    const char *read = device ? "device.pair.list" : "node.pair.list";
    const char *key = device ? "device_id" : "node_id";
    const json_t *snapshot = app_controller_connection_snapshot(p->controller, read);
    json_t *item, *token;
    size_t i, j;
    json_array_foreach(json_object_get(snapshot, "pending"), i, item) {
        const char *id = app_string(item, "request_id");
        if (!id) continue;
        row(g, "Pairing Request", app_string(item, "display_name") ?: id);
        action(page, g, "Approve", feature, device ? "device.pair.approve" : "node.pair.approve",
               json_pack("{s:s}", "request_id", id), read, NULL);
        action(page, g, "Reject", feature, device ? "device.pair.reject" : "node.pair.reject",
               json_pack("{s:s}", "request_id", id), read, NULL);
    }
    json_array_foreach(json_object_get(snapshot, "paired"), i, item) {
        const char *id = app_string(item, key);
        if (!id) continue;
        row(g, device ? "Paired Device" : "Paired Node", app_string(item, device ? "label" : "display_name") ?: id);
        GtkEditable *name = field(g, "New name");
        Action *rename = action(page, g, "Rename", feature, device ? "device.pair.rename" : "node.rename",
            json_pack("{s:s}", key, id), read, NULL);
        rename->first = name; rename->first_key = device ? "label" : "name";
        action(page, g, device ? "Remove Device" : "Remove Node and Revoke Access", feature,
            device ? "device.pair.remove" : "node.pair.remove", json_pack("{s:s}", key, id), read, NULL);
        if (!device) continue;
        json_array_foreach(json_object_get(item, "tokens"), j, token) {
            const char *role = app_string(token, "role");
            if (!role) continue;
            row(g, "Token Role", role);
            action(page, g, "Rotate Token", feature, "device.token.rotate",
                   json_pack("{s:s,s:s}", key, id, "role", role), read, "token");
            action(page, g, "Revoke Token", feature, "device.token.revoke",
                   json_pack("{s:s,s:s}", key, id, "role", role), read, NULL);
        }
    }
}

void connections_page_update(GtkWidget *widget, AppController *c, const char *error)
{
    Page *p = model(widget);
    AppFence fence = c ? app_controller_fence(c) : (AppFence){0};
    if (c != p->controller || !same(fence, p->fence) || !c || app_controller_state(c) != APP_READY) {
        g_hash_table_remove_all(p->denied);
        gtk_label_set_text(p->feedback, "");
        gtk_label_set_text(p->code, "");
        gtk_widget_set_visible(GTK_WIDGET(p->code), FALSE);
        gtk_picture_set_paintable(p->qr, NULL);
        gtk_widget_set_visible(GTK_WIDGET(p->qr), FALSE);
        p->busy = FALSE;
    }
    p->controller = c; p->fence = fence;
    if (error) gtk_label_set_text(p->feedback, error);
    const char *titles[] = {"Channels", "WhatsApp Linked Device", "Sender Requests", "Devices", "Nodes"};
    for (guint i = 0; i < G_N_ELEMENTS(titles); i++) {
        if (p->groups[i]) adw_preferences_page_remove(ADW_PREFERENCES_PAGE(widget), p->groups[i]);
        p->groups[i] = ADW_PREFERENCES_GROUP(adw_preferences_group_new());
        adw_preferences_group_set_title(p->groups[i], titles[i]);
        adw_preferences_page_add(ADW_PREFERENCES_PAGE(widget), p->groups[i]);
    }
    AdwPreferencesGroup *g = p->groups[0];
    const char *status = "channels.status";
    const char *control = "channels-control";
    const json_t *snapshot = app_controller_connection_snapshot(c, status);
    const char *arrays[] = {"channels", "channel_accounts"};
    size_t i;
    json_t *item;
    if (!snapshot) row(g, "Channel Status", "No current snapshot");
    for (guint k = 0; k < G_N_ELEMENTS(arrays); k++) {
        json_array_foreach(json_object_get(snapshot, arrays[k]), i, item) {
            const char *channel = app_string(item, "channel"), *id = app_string(item, "account_id");
            if (!channel) continue;
            const char *health = app_string(item, "health");
            const char *summary = g_strcmp0(health, "auth_failed") == 0 ? "Authentication required" :
                g_strcmp0(health, "connecting") == 0 ? "Connecting" :
                g_strcmp0(health, "disconnected") == 0 ? "Disconnected" :
                g_strcmp0(health, "connected") == 0 ? "Connected" :
                app_string(item, "state") ?: app_string(item, "status");
            row(g, channel, summary);
            if (id) {
                row(g, "Account", id);
                action(widget, g, "Start", control, "channels.start",
                       json_pack("{s:s,s:s}", "channel", channel, "account_id", id), status, NULL);
                action(widget, g, "Stop", control, "channels.stop",
                       json_pack("{s:s,s:s}", "channel", channel, "account_id", id), status, NULL);
            } else if (!strcmp(channel, "nostr")) {
                action(widget, g, "Log Out", control, "channels.logout", json_pack("{s:s}", "channel", channel), status, NULL);
            }
        }
    }
    const char *memberships = "channels.list";
    json_array_foreach(json_object_get(app_controller_connection_snapshot(c, memberships), "channels"), i, item) {
        const char *id = app_string(item, "id");
        if (!id || g_strcmp0(app_string(item, "type"), "nip29-group")) continue;
        row(g, "Group", id);
        action(widget, g, "Leave Group", control, "channels.leave", json_pack("{s:s}", "channel_id", id), memberships, NULL);
    }
    GtkEditable *address = field(g, "NIP-29 group address");
    Action *join = action(widget, g, "Join Group", control, "channels.join",
                          json_pack("{s:s}", "type", "nip29-group"), memberships, NULL);
    join->first = address; join->first_key = "group_address";
    g = p->groups[1];
    GtkEditable *account = field(g, "Account ID"), *phone = field(g, "Phone number");
    Action *qr = action(widget, g, "Show QR Code", "whatsapp-link", "whatsappweb.auth_qr", json_object(), NULL, "qr");
    qr->first = account; qr->first_key = "account_id";
    Action *code = action(widget, g, "Request Pairing Code", "whatsapp-link", "whatsappweb.auth_pair_code", json_object(), NULL, "pairing_code");
    code->first = account; code->first_key = "account_id"; code->second = phone; code->second_key = "phone_number";
    Action *logout = action(widget, g, "Log Out WhatsApp", "whatsapp-link", "whatsappweb.logout", json_object(), status, NULL);
    logout->first = account; logout->first_key = "account_id";
    g = p->groups[2];
    const char *senders = "channels.pairing.list";
    snapshot = app_controller_connection_snapshot(c, senders);
    if (!snapshot) row(g, "Sender Requests", "No current snapshot");
    json_array_foreach(json_object_get(snapshot, "requests"), i, item) {
        const char *id = app_string(item, "request_id"), *channel = app_string(item, "channel"), *account_id = app_string(item, "account_id");
        if (!id || !channel || !account_id) continue;
        row(g, "Sender", app_string(item, "sender_id") ?: id);
        g_autoptr(json_t) params = json_pack("{s:s,s:s,s:s}", "request_id", id, "channel", channel, "account_id", account_id);
        action(widget, g, "Approve Sender", "sender-pairing", "channels.pairing.approve", json_incref(params), senders, NULL);
        action(widget, g, "Dismiss Sender", "sender-pairing", "channels.pairing.dismiss", json_incref(params), senders, NULL);
    }
    action(widget, p->groups[3], "Create Read-Only Setup Code", "device-pair-code", "device.pair.code",
        json_pack("{s:[s]}", "scopes", "operator.read"), NULL, "code");
    pair_rows(widget, p->groups[3], TRUE);
    pair_rows(widget, p->groups[4], FALSE);
}

static const char *const local_actions[] = {
    "Check Status", "Install", "Start", "Stop", "Restart", "Uninstall", NULL
};

static void local_service_finished(GObject *source, GAsyncResult *result, gpointer data)
{
    g_autoptr(AdwPreferencesGroup) group = data;
    AdwActionRow *status = g_object_get_data(G_OBJECT(group), "status");
    AdwComboRow *action = g_object_get_data(G_OBJECT(group), "action");
    MetiqServiceResult value = metiq_service_finish(METIQ_SERVICE_CONTROLLER(source), result);
    const char *message = value.state;
    switch (value.outcome) {
    case METIQ_SERVICE_OBSERVED: break;
    case METIQ_SERVICE_RECONCILED: message = "Action not confirmed; current status:"; break;
    case METIQ_SERVICE_UNTRUSTED: message = "Could not verify the installed Metiq helper"; break;
    case METIQ_SERVICE_BUSY: message = "Another service action is in progress"; break;
    case METIQ_SERVICE_CANCELLED: message = "Service action cancelled"; break;
    case METIQ_SERVICE_UNKNOWN: message = "Status unknown; check status before trying again"; break;
    }
    g_autofree char *text = value.outcome == METIQ_SERVICE_RECONCILED
        ? g_strdup_printf("%s %s", message, value.state) : g_strdup(message);
    adw_action_row_set_subtitle(status, text);
    g_object_set_data(G_OBJECT(group), "known", GINT_TO_POINTER(value.state != NULL));
    adw_combo_row_set_selected(action, METIQ_SERVICE_STATUS);
    gtk_widget_set_sensitive(GTK_WIDGET(group), TRUE);
}

static void local_action_changed(AdwComboRow *action, GParamSpec *spec G_GNUC_UNUSED, GtkButton *button)
{
    AdwPreferencesGroup *group = g_object_get_data(G_OBJECT(button), "group");
    gtk_widget_set_sensitive(GTK_WIDGET(button), adw_combo_row_get_selected(action) == METIQ_SERVICE_STATUS ||
                             g_object_get_data(G_OBJECT(group), "known") != NULL);
}

static void local_service_clicked(GtkButton *button, AdwPreferencesGroup *group)
{
    AdwComboRow *action = g_object_get_data(G_OBJECT(group), "action");
    AdwActionRow *status = g_object_get_data(G_OBJECT(group), "status");
    guint selected = adw_combo_row_get_selected(action);
    if (selected >= METIQ_SERVICE_N_OPERATIONS || !gtk_widget_is_sensitive(GTK_WIDGET(button))) return;
    gtk_widget_set_sensitive(GTK_WIDGET(group), FALSE);
    adw_action_row_set_subtitle(status, "Service action in progress…");
    metiq_service_call(metiq_service_controller_local(), selected, NULL, local_service_finished, g_object_ref(group));
}

static void add_local_service(AdwPreferencesPage *page)
{
    AdwPreferencesGroup *group = ADW_PREFERENCES_GROUP(adw_preferences_group_new());
    adw_preferences_group_set_title(group, "Local Metiq Service");
    adw_preferences_group_set_description(group, "Manages the service for this OS account, not the selected connection. Uninstall keeps local data.");
    AdwActionRow *status = ADW_ACTION_ROW(adw_action_row_new());
    adw_preferences_row_set_title(ADW_PREFERENCES_ROW(status), "Supervisor Status");
    adw_action_row_set_subtitle(status, "Not checked");
    adw_preferences_group_add(group, GTK_WIDGET(status));
    AdwComboRow *action = ADW_COMBO_ROW(adw_combo_row_new());
    adw_preferences_row_set_title(ADW_PREFERENCES_ROW(action), "Service Action");
    g_autoptr(GtkStringList) options = gtk_string_list_new(local_actions);
    adw_combo_row_set_model(action, G_LIST_MODEL(options));
    adw_preferences_group_add(group, GTK_WIDGET(action));
    GtkWidget *button = gtk_button_new_with_mnemonic("_Run Service Action");
    gtk_widget_set_halign(button, GTK_ALIGN_START);
    adw_preferences_group_add(group, button);
    g_object_set_data(G_OBJECT(group), "status", status);
    g_object_set_data(G_OBJECT(group), "action", action);
    g_object_set_data(G_OBJECT(button), "group", group);
    g_signal_connect_object(action, "notify::selected", G_CALLBACK(local_action_changed), button, 0);
    g_signal_connect_object(button, "clicked", G_CALLBACK(local_service_clicked), group, 0);
    adw_preferences_page_add(page, group);
}

GtkWidget *connections_page_new(void)
{
    GtkWidget *page = adw_preferences_page_new();
    Page *p = g_new0(Page, 1);
    p->denied = g_hash_table_new(g_str_hash, g_str_equal);
    g_object_set_data_full(G_OBJECT(page), "connections", p, free_page);
    AdwPreferencesGroup *output = ADW_PREFERENCES_GROUP(adw_preferences_group_new());
    GtkWidget *add = gtk_button_new_with_mnemonic("_Add Daemon…");
    gtk_actionable_set_action_name(GTK_ACTIONABLE(add), "app.add");
    gtk_widget_set_halign(add, GTK_ALIGN_START);
    adw_preferences_group_add(output, add);
    p->feedback = GTK_LABEL(gtk_label_new(""));
    gtk_label_set_wrap(p->feedback, TRUE);
    p->qr = GTK_PICTURE(gtk_picture_new());
    gtk_widget_set_halign(GTK_WIDGET(p->qr), GTK_ALIGN_CENTER);
    gtk_accessible_update_property(GTK_ACCESSIBLE(p->qr), GTK_ACCESSIBLE_PROPERTY_LABEL, "WhatsApp linking QR code", -1);
    p->code = GTK_LABEL(gtk_label_new(""));
    gtk_label_set_selectable(p->code, TRUE);
    gtk_label_set_wrap(p->code, TRUE);
    adw_preferences_group_add(output, GTK_WIDGET(p->feedback));
    adw_preferences_group_add(output, GTK_WIDGET(p->qr));
    adw_preferences_group_add(output, GTK_WIDGET(p->code));
    adw_preferences_page_add(ADW_PREFERENCES_PAGE(page), output);
    add_local_service(ADW_PREFERENCES_PAGE(page));
    connections_page_update(page, NULL, NULL);
    return page;
}
