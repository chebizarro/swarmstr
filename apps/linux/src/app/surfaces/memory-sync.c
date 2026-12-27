#include "memory-sync.h"
#include "connections.h"
#include <adwaita.h>
#include <zbar.h>

#define METHOD(name) METIQ_DESKTOP_METHOD_memory_sync_ ## name

typedef struct {
    GtkWidget *root, *status, *devices, *notice, *progress, *qr, *uri, *signer, *invite;
    GtkWidget *signer_group, *pair_group, *copy, *compare, *code, *pass, *yes, *remove;
    GtkWidget *methods, *method_switcher, *progress_page, *progress_group, *details, *details_text, *relay_details, *relay_text;
    GtkWidget *accept_code;
    gboolean compared;
    AppController *controller;
    AppFence fence;
    guint epoch, operation;
    char *id, *shown, *message;
    const char *kind;
    json_t *early, *relays;
    GHashTable *opened;
    json_int_t ignored;
    gboolean local, active, answered, removing;
} Page;

typedef struct { GWeakRef root; guint epoch, operation; const char *method; } Request;
static void refresh(Page *);
static void apply_event(Page *, const json_t *);
static const char removal[] = "The device keeps memory already synced. Revoke signer access in the signer, especially if logout is unconfirmed. Key copies cannot be revoked; rotate the agent key to invalidate them.";

static gboolean same(AppFence a, AppFence b) { return a.owner == b.owner && a.generation == b.generation; }
static gboolean allows(Page *p, const char *method) { return p->controller && app_controller_allows(p->controller, method); }
static gboolean pairing(Page *p)
{
    return p->controller && app_controller_memory_sync_pairing_allowed(p->controller);
}
static void label(GtkWidget *w, const char *value) { gtk_label_set_text(GTK_LABEL(w), value ? value : ""); }
static GtkWidget *text(GtkWidget *box, const char *value)
{
    GtkWidget *w = gtk_label_new(value);
    gtk_label_set_xalign(GTK_LABEL(w), 0);
    gtk_label_set_wrap(GTK_LABEL(w), TRUE);
    gtk_label_set_wrap_mode(GTK_LABEL(w), PANGO_WRAP_WORD_CHAR);
    gtk_label_set_selectable(GTK_LABEL(w), TRUE);
    gtk_box_append(GTK_BOX(box), w);
    return w;
}
static GtkWidget *group(GtkWidget *parent, const char *heading)
{
    GtkWidget *box = gtk_box_new(GTK_ORIENTATION_VERTICAL, 8);
    if (heading) {
        GtkWidget *prefs = adw_preferences_group_new();
        adw_preferences_group_set_title(ADW_PREFERENCES_GROUP(prefs), heading);
        adw_preferences_group_add(ADW_PREFERENCES_GROUP(prefs), box);
        gtk_box_append(GTK_BOX(parent), prefs);
    } else gtk_box_append(GTK_BOX(parent), box);
    return box;
}
static GtkWidget *button(Page *p, GtkWidget *box, const char *title, GCallback callback)
{
    GtkWidget *w = gtk_button_new_with_mnemonic(title);
    gtk_widget_set_halign(w, GTK_ALIGN_START);
    gtk_box_append(GTK_BOX(box), w);
    g_signal_connect(w, "clicked", callback, p);
    return w;
}
static void render(Page *p, const char *message)
{
    if (message) { g_free(p->message); p->message = g_strdup(message); }
    {
        g_autoptr(GString) detail = g_string_new(NULL);
        size_t i; json_t *relay;
        json_array_foreach(p->relays, i, relay)
            if (json_is_string(relay)) g_string_append_printf(detail, "%s%s", detail->len ? "\n" : "", json_string_value(relay));
        if (p->ignored > 0) g_string_append_printf(detail, "%sIgnored later offers: %" JSON_INTEGER_FORMAT, detail->len ? "\n" : "", p->ignored);
        label(p->details_text, detail->str);
        gtk_widget_set_visible(p->details, detail->len > 0);
        label(p->progress, p->message);
        gtk_widget_set_visible(p->progress_group, p->message && *p->message);
        adw_status_page_set_title(ADW_STATUS_PAGE(p->progress_page), p->active ?
            (p->shown && !p->answered ? "3. Compare Codes" : "2. Pairing Progress") : "Pairing Result");
    }
    gtk_widget_set_visible(p->method_switcher, pairing(p) && !p->active);
    gtk_widget_set_visible(p->methods, pairing(p) && !p->active);
    gtk_widget_set_visible(p->copy, p->local);
    gtk_widget_set_sensitive(p->signer_group, !p->active && !p->removing);
    gtk_widget_set_sensitive(p->pair_group, !p->active && !p->removing);
    gtk_widget_set_visible(p->remove, allows(p, METHOD(disconnect)));
    gtk_widget_set_sensitive(p->remove, !p->active && !p->removing);
    gtk_widget_set_visible(p->qr, gtk_picture_get_paintable(GTK_PICTURE(p->qr)) != NULL);
    gtk_widget_set_visible(p->uri, *gtk_label_get_text(GTK_LABEL(p->uri)) != '\0');
    gtk_widget_set_visible(p->compare, p->shown && !p->answered);
    if (!p->shown || p->answered) {
        p->compared = FALSE;
        gtk_editable_set_text(GTK_EDITABLE(p->pass), "");
        label(p->code, NULL);
    }
    gtk_widget_set_visible(p->pass, p->compared);
    gtk_widget_set_visible(p->yes, p->compared);
    gtk_widget_set_visible(p->accept_code, !p->compared);
}
static void clear_invitation(Page *p)
{
    gtk_picture_set_paintable(GTK_PICTURE(p->qr), NULL);
    label(p->uri, NULL);
}
static void finish(Page *p, const char *message)
{
    p->active = p->answered = FALSE;
    g_clear_pointer(&p->id, g_free);
    g_clear_pointer(&p->shown, g_free);
    json_array_clear(p->early);
    g_hash_table_remove_all(p->opened);
    clear_invitation(p);
    render(p, message);
}
static void set_relays(Page *p, const json_t *frame)
{
    json_t *relays = json_object_get(frame, "relays");
    if (!json_is_array(relays)) return;
    json_incref(relays);
    json_decref(p->relays);
    p->relays = relays;
}
static void apply_event(Page *p, const json_t *event)
{
    const char *id = app_string(event, "id");
    if (!p->active || !id || g_strcmp0(p->kind, app_string(event, "kind"))) return;
    if (!p->id) {
        if (json_array_size(p->early) == 32) finish(p, "Too many pairing events. Check the destination before trying again.");
        else json_array_append(p->early, (json_t *)event);
        return;
    }
    if (strcmp(p->id, id)) return;
    set_relays(p, event);
    p->ignored = MAX(p->ignored, json_integer_value(json_object_get(event, "ignoredOffers")));
    const char *state = app_string(event, "state");
    if (!g_strcmp0(state, "authorize")) {
        const char *raw = app_string(event, "authUrl");
        g_autoptr(GUri) url = raw ? g_uri_parse(raw, G_URI_FLAGS_NONE, NULL) : NULL;
        const char *scheme = url ? g_uri_get_scheme(url) : NULL;
        if (url && g_uri_get_host(url) && *g_uri_get_host(url) && !g_uri_get_userinfo(url) &&
            (!g_strcmp0(scheme, "https") || !g_strcmp0(scheme, "http")) &&
            g_hash_table_add(p->opened, g_strdup(raw))) {
            g_autoptr(GtkUriLauncher) launcher = gtk_uri_launcher_new(raw);
            GtkRoot *root = gtk_widget_get_root(p->root);
            gtk_uri_launcher_launch(launcher, GTK_IS_WINDOW(root) ? GTK_WINDOW(root) : NULL, NULL, NULL, NULL);
        }
        render(p, "Approve this connection in your signer.");
    } else if (!g_strcmp0(state, "compare") && !p->answered && !strcmp(p->kind, "pair")) {
        const char *code = app_string(event, "code");
        if (!code || strlen(code) != 6 || strspn(code, "0123456789") != 6) { render(p, NULL); return; }
        if (g_strcmp0(p->shown, code)) {
            p->compared = FALSE;
            gtk_editable_set_text(GTK_EDITABLE(p->pass), "");
        }
        g_free(p->shown); p->shown = g_strdup(code);
        label(p->code, code);
        render(p, "Compare this code on both devices.");
    } else if (!g_strcmp0(state, "transferring")) {
        p->answered = TRUE;
        g_clear_pointer(&p->shown, g_free);
        clear_invitation(p);
        render(p, "Copying the key…");
    } else if (!g_strcmp0(state, "complete")) {
        finish(p, !strcmp(p->kind, "pair") ? "Key copy complete." : "Signer connected.");
        refresh(p);
    } else if (!g_strcmp0(state, "failed")) {
        const char *reason = app_string(event, "reason");
        g_autofree char *fallback = reason ? g_strdup_printf("The operation failed. Reason: %s", reason) : NULL;
        finish(p, (!g_strcmp0(reason, "codes_do_not_match") || !g_strcmp0(reason, "code_mismatch")) ? "The codes did not match. The copy ended." :
                  (!g_strcmp0(reason, "pairing_expired") || !g_strcmp0(reason, "signer_invitation_expired")) ? "The invitation expired. Start again." :
                  !g_strcmp0(reason, "pairing_denied") ? "The request was declined." :
                  !g_strcmp0(reason, "transfer_outcome_unknown_check_target") ?
                      "The outcome is unknown. Check the destination before trying again." :
                      fallback ? fallback : "The operation failed.");
    } else render(p, NULL);
}
static gboolean flag(const json_t *row, const char *key) { return json_is_true(json_object_get(row, key)); }
static void show_status(Page *p, const json_t *data)
{
    const char *holder = app_string(data, "keyHolder");
    p->local = !g_strcmp0(holder, "local");
    g_autoptr(GString) info = g_string_new(NULL);
    g_string_append_printf(info, "Key holder: %s", holder ? holder : "Unknown");
    if (!flag(data, "canDerive") || !flag(data, "enabled")) {
        const char *reason = app_string(data, "reason");
        g_string_append_printf(info, "\n%s", reason ? reason : flag(data, "enabled") ? "This device is read-only." : "Memory sync is off.");
    }
    if (flag(data, "incomplete")) g_string_append(info, "\nSync history is incomplete.");
    const char *keys[] = {"Held", "Staged", "Sealed", "Unpublished", "Unverified", "Signer"};
    for (guint i = 0; i < G_N_ELEMENTS(keys); i++) {
        g_autofree char *key = g_ascii_strdown(keys[i], -1);
        json_t *value = json_object_get(data, key);
        if (json_is_integer(value)) g_string_append_printf(info, "\n%s: %" JSON_INTEGER_FORMAT, keys[i], json_integer_value(value));
    }
    g_autoptr(GString) relay_info = g_string_new(NULL);
    size_t i; json_t *relay;
    json_array_foreach(json_object_get(data, "relays"), i, relay) {
        const char *url = app_string(relay, "url"), *reason = app_string(relay, "reason");
        g_string_append_printf(relay_info, "%s%s · %s · %s%s%s%s%s%s", relay_info->len ? "\n" : "", url ? url : "Relay",
            flag(relay, "connected") ? "Connected" : "Offline",
            flag(relay, "authenticated") ? "Authenticated" : "Not authenticated",
            flag(relay, "negentropy") ? " · Reconciliation available" : "",
            flag(relay, "degraded") ? " · Degraded" : "", flag(relay, "incomplete") ? " · Incomplete" : "",
            reason ? " · " : "", reason ? reason : "");
    }
    label(p->status, info->str);
    label(p->relay_text, relay_info->str);
    gtk_widget_set_visible(p->relay_details, relay_info->len > 0);
}
static void show_devices(Page *p, const json_t *data)
{
    g_autoptr(GString) info = g_string_new("");
    size_t i; json_t *row;
    json_array_foreach(json_object_get(data, "devices"), i, row) {
        const char *id = app_string(row, "id"), *name = app_string(row, "label"), *at = app_string(row, "pairedAt");
        g_string_append_printf(info, "\n%s · %s · %s", name && *name ? name : "Device", id ? id : "", at ? at : "");
    }
    label(p->devices, info->len ? info->str + 1 : "No key copies recorded.");
}
static Page *resolve(Request *r, GObject **root)
{
    *root = g_weak_ref_get(&r->root);
    Page *p = *root ? g_object_get_data(*root, "memory-sync") : NULL;
    return p && p->epoch == r->epoch ? p : NULL;
}
static void request_free(Request *r) { g_weak_ref_clear(&r->root); g_free(r); }
static Request *request(Page *p, const char *method)
{
    Request *r = g_new0(Request, 1);
    g_weak_ref_init(&r->root, p->root); r->epoch = p->epoch; r->method = method; r->operation = p->operation;
    return r;
}
static void result(SurfaceStatus status, const json_t *data, gpointer user)
{
    Request *r = user;
    g_autoptr(GObject) root = NULL;
    Page *p = resolve(r, &root);
    const char *method = r->method;
    guint operation = r->operation;
    request_free(r);
    if (!p) return;
    if (!strcmp(method, METHOD(status))) {
        if (status == SURFACE_OK) show_status(p, data);
        else { p->local = FALSE; label(p->status, "Could not load memory sync status."); }
    } else if (!strcmp(method, METHOD(devices_list))) {
        if (status == SURFACE_OK) show_devices(p, data);
        else label(p->devices, "Could not load key copies.");
    } else if (!strcmp(method, METHOD(disconnect))) {
        p->removing = FALSE;
        label(p->notice, status != SURFACE_OK ? "Could not confirm removal. Check the signer and daemon status." :
            !g_strcmp0(app_string(data, "state"), "disconnected_logout_unconfirmed") ?
            "Sync stopped. Logout was not confirmed. Revoke the session in the signer." : "Memory sync stopped on this daemon.");
        refresh(p);
    } else if (!strcmp(method, METHOD(pair_confirm))) {
        /* The terminal event, unlike this reply, identifies an unknown outcome. */
        if (status != SURFACE_OK && p->active && p->operation == operation) finish(p, "The outcome is unknown. Check the destination before trying again.");
    } else if (p->active && p->operation == operation) {
        const char *id = app_string(data, !strcmp(p->kind, "pair") ? "pairingId" : "connectId");
        if (status != SURFACE_OK || !id || !*id) {
            finish(p, "Could not start. Check the other device before trying again.");
            return;
        }
        p->id = g_strdup(id);
        const char *uri = app_string(data, "uri");
        if (uri) {
            g_autoptr(GdkTexture) qr = connections_qr(uri);
            gtk_picture_set_paintable(GTK_PICTURE(p->qr), qr ? GDK_PAINTABLE(qr) : NULL);
            label(p->uri, uri);
        }
        set_relays(p, data);
        render(p, "Waiting for the other device…");
        json_t *early = p->early;
        p->early = json_array();
        size_t i; json_t *event;
        json_array_foreach(early, i, event) apply_event(p, event);
        json_decref(early);
    }
    render(p, NULL);
}
static void call(Page *p, const char *method, json_t *params)
{
    app_surface_call_advertised(p->controller, method, params, NULL, result, request(p, method));
    json_decref(params);
}
static void refresh(Page *p)
{
    if (allows(p, METHOD(status))) call(p, METHOD(status), json_object());
    if (allows(p, METHOD(devices_list))) call(p, METHOD(devices_list), json_object());
}
static void refresh_clicked(GtkButton *unused G_GNUC_UNUSED, Page *p) { refresh(p); }

static void start(GtkButton *button, Page *p)
{
    const char *action = g_object_get_data(G_OBJECT(button), "sync-method");
    if (!pairing(p) || p->active || p->removing || (!strcmp(action, METHOD(pair_start)) && !p->local)) return;
    const char *field = g_object_get_data(G_OBJECT(button), "sync-field");
    GtkWidget *entry = g_object_get_data(G_OBJECT(button), "sync-entry");
    g_autofree char *value = entry ? g_strdup(gtk_editable_get_text(GTK_EDITABLE(entry))) : NULL;
    if (value) {
        g_strstrip(value);
        if (!g_str_has_prefix(value, entry == p->signer ? "bunker://" : "nostrpair://")) {
            label(p->notice, entry == p->signer ? "Enter a bunker:// URI." : "Enter a nostrpair:// invitation.");
            return;
        }
        gtk_editable_set_text(GTK_EDITABLE(entry), "");
    }
    p->kind = !strcmp(action, METHOD(connect_start)) ? "connect" : "pair";
    p->active = TRUE; p->ignored = 0; p->operation++;
    g_clear_pointer(&p->relays, json_decref);
    label(p->notice, NULL);
    render(p, "Waiting for the other device…");
    call(p, action, field ? json_pack("{s:s}", field, value) : json_object());
}
static void start_button(Page *p, GtkWidget *box, const char *title, const char *method, const char *field, GtkWidget *entry, GtkWidget **out)
{
    GtkWidget *w = button(p, box, title, G_CALLBACK(start));
    g_object_set_data(G_OBJECT(w), "sync-method", (gpointer)method);
    g_object_set_data(G_OBJECT(w), "sync-field", (gpointer)field);
    g_object_set_data(G_OBJECT(w), "sync-entry", entry);
    if (out) *out = w;
}
static void confirm(GtkButton *button, Page *p)
{
    gboolean matches = GTK_WIDGET(button) == p->yes;
    if (!p->active || !p->id || !p->shown || p->answered) return;
    const char *pass = gtk_editable_get_text(GTK_EDITABLE(p->pass));
    if (matches && (!p->compared || !*pass)) return;
    json_t *params = json_pack("{s:s,s:b,s:s}", "pairingId", p->id, "matches", matches, "passphrase", matches ? pass : "");
    p->answered = TRUE;
    clear_invitation(p);
    render(p, matches ? "Waiting for confirmation on both devices…" : "Ending the copy…");
    call(p, METHOD(pair_confirm), params);
}
static void accept_code(GtkButton *unused G_GNUC_UNUSED, Page *p)
{
    if (!p->active || !p->shown || p->answered) return;
    p->compared = TRUE;
    render(p, NULL);
    gtk_widget_grab_focus(p->pass);
}

static void pass_changed(GtkEditable *field, Page *p) { gtk_widget_set_sensitive(p->yes, *gtk_editable_get_text(field) != '\0'); }

static char *scan_qr(GFile *file)
{
    g_autofree char *path = g_file_get_path(file);
    gint width, height;
    if (!path || !gdk_pixbuf_get_file_info(path, &width, &height) || width <= 0 || height <= 0 ||
        (guint64)width * height > 20000000) return NULL;
    g_autoptr(GdkPixbuf) pixbuf = gdk_pixbuf_new_from_file(path, NULL);
    if (!pixbuf || gdk_pixbuf_get_width(pixbuf) != width || gdk_pixbuf_get_height(pixbuf) != height) return NULL;
    int stride = gdk_pixbuf_get_rowstride(pixbuf), channels = gdk_pixbuf_get_n_channels(pixbuf);
    const guchar *pixels = gdk_pixbuf_read_pixels(pixbuf);
    g_autofree guint8 *gray = g_malloc((gsize)width * height);
    for (int y = 0; y < height; y++)
        for (int x = 0; x < width; x++) {
            const guint8 *rgb = pixels + y * stride + x * channels;
            gray[y * width + x] = (77 * rgb[0] + 150 * rgb[1] + 29 * rgb[2]) >> 8;
        }
    zbar_image_scanner_t *scanner = zbar_image_scanner_create();
    zbar_image_scanner_set_config(scanner, ZBAR_NONE, ZBAR_CFG_ENABLE, 0);
    zbar_image_scanner_set_config(scanner, ZBAR_QRCODE, ZBAR_CFG_ENABLE, 1);
    zbar_image_t *image = zbar_image_create();
    zbar_image_set_format(image, zbar_fourcc('Y', '8', '0', '0'));
    zbar_image_set_size(image, width, height);
    zbar_image_set_data(image, gray, (gulong)width * height, NULL);
    char *value = NULL;
    if (zbar_scan_image(scanner, image) == 1) {
        const zbar_symbol_t *symbol = zbar_image_first_symbol(image);
        const char *raw = zbar_symbol_get_data(symbol);
        if (g_str_has_prefix(raw, "nostrpair://")) value = g_strdup(raw);
    }
    zbar_image_destroy(image); zbar_image_scanner_destroy(scanner);
    return value;
}
static void image_result(GObject *source, GAsyncResult *res, gpointer data)
{
    Request *r = data;
    g_autoptr(GObject) root = NULL;
    Page *p = resolve(r, &root);
    request_free(r);
    g_autoptr(GFile) file = gtk_file_dialog_open_finish(GTK_FILE_DIALOG(source), res, NULL);
    if (!p || !file || p->active || p->removing) return;
    g_autofree char *value = scan_qr(file);
    if (value) { gtk_editable_set_text(GTK_EDITABLE(p->invite), value); label(p->notice, "QR invitation loaded."); }
    else label(p->notice, "Select an image with one key copy QR code.");
}
static void scan(GtkButton *unused G_GNUC_UNUSED, Page *p)
{
    g_autoptr(GtkFileDialog) dialog = gtk_file_dialog_new();
    gtk_file_dialog_set_title(dialog, "Read Key Copy QR Image");
    GtkRoot *root = gtk_widget_get_root(p->root);
    gtk_file_dialog_open(dialog, GTK_IS_WINDOW(root) ? GTK_WINDOW(root) : NULL, NULL, image_result, request(p, NULL));
}
static void disconnect_response(AdwAlertDialog *dialog G_GNUC_UNUSED, const char *response, gpointer data)
{
    Request *r = data;
    g_autoptr(GObject) root = NULL;
    Page *p = resolve(r, &root);
    if (!p) return;
    if (!strcmp(response, "disconnect")) call(p, METHOD(disconnect), json_object());
    else { p->removing = FALSE; render(p, NULL); }
}
static void request_closure(gpointer data, GClosure *unused G_GNUC_UNUSED) { request_free(data); }
static void disconnect_clicked(GtkButton *unused G_GNUC_UNUSED, Page *p)
{
    if (p->active || p->removing || !allows(p, METHOD(disconnect))) return;
    p->removing = TRUE; render(p, NULL);
    AdwDialog *dialog = adw_alert_dialog_new("Disconnect Memory Sync?", removal);
    adw_alert_dialog_add_responses(ADW_ALERT_DIALOG(dialog), "cancel", "_Cancel", "disconnect", "_Disconnect", NULL);
    adw_alert_dialog_set_response_appearance(ADW_ALERT_DIALOG(dialog), "disconnect", ADW_RESPONSE_DESTRUCTIVE);
    adw_alert_dialog_set_default_response(ADW_ALERT_DIALOG(dialog), "cancel");
    adw_alert_dialog_set_close_response(ADW_ALERT_DIALOG(dialog), "cancel");
    g_signal_connect_data(dialog, "response", G_CALLBACK(disconnect_response), request(p, NULL), request_closure, 0);
    adw_dialog_present(dialog, p->root);
}
static void free_page(gpointer data)
{
    Page *p = data;
    g_free(p->id); g_free(p->shown); g_free(p->message);
    json_decref(p->early); json_decref(p->relays); g_hash_table_unref(p->opened);
    g_free(p);
}
GtkWidget *memory_sync_page(void)
{
    Page *p = g_new0(Page, 1);
    p->early = json_array();
    p->opened = g_hash_table_new_full(g_str_hash, g_str_equal, g_free, NULL);
    p->root = gtk_scrolled_window_new();
    gtk_scrolled_window_set_policy(GTK_SCROLLED_WINDOW(p->root), GTK_POLICY_NEVER, GTK_POLICY_AUTOMATIC);
    g_object_set_data_full(G_OBJECT(p->root), "memory-sync", p, free_page);
    GtkWidget *clamp = adw_clamp_new(), *content = gtk_box_new(GTK_ORIENTATION_VERTICAL, 18);
    gtk_scrolled_window_set_child(GTK_SCROLLED_WINDOW(p->root), clamp);
    adw_clamp_set_child(ADW_CLAMP(clamp), content);
    GtkWidget *status = group(content, "Sync Status");
    p->status = text(status, NULL);
    button(p, status, "_Refresh Status and Key Copies", G_CALLBACK(refresh_clicked));
    p->relay_details = gtk_expander_new("Relay Details");
    GtkWidget *relay_box = gtk_box_new(GTK_ORIENTATION_VERTICAL, 4);
    p->relay_text = text(relay_box, NULL);
    gtk_expander_set_child(GTK_EXPANDER(p->relay_details), relay_box);
    gtk_widget_set_visible(p->relay_details, FALSE);
    gtk_box_append(GTK_BOX(status), p->relay_details);
    p->methods = gtk_stack_new();
    gtk_stack_set_vhomogeneous(GTK_STACK(p->methods), FALSE);
    p->method_switcher = gtk_stack_switcher_new();
    gtk_widget_set_halign(p->method_switcher, GTK_ALIGN_CENTER);
    gtk_stack_switcher_set_stack(GTK_STACK_SWITCHER(p->method_switcher), GTK_STACK(p->methods));
    gtk_accessible_update_property(GTK_ACCESSIBLE(p->method_switcher), GTK_ACCESSIBLE_PROPERTY_LABEL, "Choose a pairing method", -1);
    gtk_box_append(GTK_BOX(content), p->method_switcher);
    gtk_box_append(GTK_BOX(content), p->methods);
    GtkWidget *signer_page = gtk_box_new(GTK_ORIENTATION_VERTICAL, 0);
    gtk_stack_add_titled(GTK_STACK(p->methods), signer_page, "signer", "Connect a Signer");
    p->signer_group = group(signer_page, "1. Connect a Signer");
    p->signer = gtk_password_entry_new();
    g_object_set(p->signer, "placeholder-text", "Bunker URI", NULL);
    gtk_accessible_update_property(GTK_ACCESSIBLE(p->signer), GTK_ACCESSIBLE_PROPERTY_LABEL, "Bunker URI", -1);
    gtk_box_append(GTK_BOX(p->signer_group), p->signer);
    start_button(p, p->signer_group, "_Connect Signer", METHOD(connect_start), "signerUri", p->signer, NULL);
    start_button(p, p->signer_group, "Show _Signer QR Code", METHOD(connect_start), NULL, NULL, NULL);
    GtkWidget *copy_page = gtk_box_new(GTK_ORIENTATION_VERTICAL, 0);
    gtk_stack_add_titled(GTK_STACK(p->methods), copy_page, "copy", "Copy a Key");
    p->pair_group = group(copy_page, "1. Copy a Key");
    start_button(p, p->pair_group, "Show _Key Copy QR Code", METHOD(pair_start), NULL, NULL, &p->copy);
    p->invite = gtk_password_entry_new();
    g_object_set(p->invite, "placeholder-text", "Key Copy Invitation", NULL);
    gtk_accessible_update_property(GTK_ACCESSIBLE(p->invite), GTK_ACCESSIBLE_PROPERTY_LABEL, "Key copy invitation", -1);
    gtk_box_append(GTK_BOX(p->pair_group), p->invite);
    button(p, p->pair_group, "Read QR _Image…", G_CALLBACK(scan));
    start_button(p, p->pair_group, "_Accept Key Copy", METHOD(pair_accept), "uri", p->invite, NULL);
    GtkWidget *progress_box = p->progress_group = group(content, NULL);
    p->progress_page = adw_status_page_new();
    gtk_widget_add_css_class(p->progress_page, "compact");
    gtk_box_append(GTK_BOX(progress_box), p->progress_page);
    p->progress = text(progress_box, NULL);
    p->qr = gtk_picture_new();
    gtk_picture_set_alternative_text(GTK_PICTURE(p->qr), "Pairing invitation QR code");
    gtk_widget_set_size_request(p->qr, 228, 228);
    gtk_widget_set_halign(p->qr, GTK_ALIGN_CENTER);
    gtk_box_append(GTK_BOX(progress_box), p->qr);
    p->uri = text(progress_box, NULL);
    p->details = gtk_expander_new("Pairing Details");
    GtkWidget *details_box = gtk_box_new(GTK_ORIENTATION_VERTICAL, 4);
    p->details_text = text(details_box, NULL);
    gtk_expander_set_child(GTK_EXPANDER(p->details), details_box);
    gtk_box_append(GTK_BOX(progress_box), p->details);
    p->compare = group(progress_box, NULL);
    p->code = text(p->compare, NULL);
    gtk_widget_add_css_class(p->code, "title-1");
    p->accept_code = button(p, p->compare, "Codes _Match", G_CALLBACK(accept_code));
    p->pass = gtk_password_entry_new();
    g_object_set(p->pass, "placeholder-text", "4. Enter Passphrase", NULL);
    gtk_accessible_update_property(GTK_ACCESSIBLE(p->pass), GTK_ACCESSIBLE_PROPERTY_LABEL, "Passphrase", -1);
    gtk_box_append(GTK_BOX(p->compare), p->pass);
    p->yes = button(p, p->compare, "_Confirm Key Copy", G_CALLBACK(confirm));
    gtk_widget_set_sensitive(p->yes, FALSE);
    g_signal_connect(p->pass, "changed", G_CALLBACK(pass_changed), p);
    button(p, p->compare, "Codes Do _Not Match", G_CALLBACK(confirm));
    p->devices = text(group(content, "Key Copies"), NULL);
    GtkWidget *remove = group(content, "Removal");
    text(remove, removal);
    p->remove = button(p, remove, "_Disconnect Memory Sync…", G_CALLBACK(disconnect_clicked));
    p->notice = text(content, NULL);
    render(p, "");
    return p->root;
}
void memory_sync_bind(GtkWidget *root, AppController *controller, gboolean visible)
{
    Page *p = g_object_get_data(G_OBJECT(root), "memory-sync");
    AppFence fence = controller ? app_controller_fence(controller) : (AppFence){0};
    if (p->controller != controller || !same(p->fence, fence)) {
        p->controller = controller; p->fence = fence; p->epoch++;
        p->local = p->removing = FALSE; p->ignored = 0;
        g_clear_pointer(&p->relays, json_decref);
        finish(p, "");
        label(p->status, NULL); label(p->devices, NULL); label(p->notice, NULL);
        label(p->relay_text, NULL); gtk_widget_set_visible(p->relay_details, FALSE);
        gtk_editable_set_text(GTK_EDITABLE(p->signer), ""); gtk_editable_set_text(GTK_EDITABLE(p->invite), "");
    }
    if (visible) refresh(p);
    else {
        gtk_editable_set_text(GTK_EDITABLE(p->pass), "");
        gtk_editable_set_text(GTK_EDITABLE(p->signer), "");
        gtk_editable_set_text(GTK_EDITABLE(p->invite), "");
    }
}
void memory_sync_event(GtkWidget *widget, AppController *controller)
{
    Page *p = g_object_get_data(G_OBJECT(widget), "memory-sync");
    if (p->controller == controller && same(p->fence, app_controller_fence(controller)))
        apply_event(p, app_controller_memory_sync_event(controller));
}
