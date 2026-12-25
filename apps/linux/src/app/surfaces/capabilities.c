#include "capabilities.h"

typedef struct {
    GtkWidget *root, *controls, *mcp_apps;
    GtkLabel *feedback;
    GtkBox *rows[5], *catalog_results[2];
    GtkEditable *catalog_query[2];
    guint catalog_generation[2];
    GtkEditable *plugin_id, *path, *slug, *server, *endpoint;
    GtkDropDown *source;
    AppController *controller;
    AppFence fence;
    guint epoch, read_generation;
    gboolean busy, ready;
    GHashTable *denied;
    GCancellable *files;
} Page;

typedef struct {
    GWeakRef root;
    guint epoch, read_generation;
    const char *feature, *method;
    char *warning;
    json_t *params;
    guint panel;
    char *slug, *upload_id;
    GFileInputStream *stream;
    goffset size, offset;
} Request;

static void reload(Page *);
static void action(Page *, GtkBox *, const char *, const char *, const char *, json_t *, const char *);
static void upload_read(Request *);

static Page *model(GtkWidget *widget) { return g_object_get_data(G_OBJECT(widget), "capabilities"); }
static void dispose(gpointer data)
{
    Page *page = data;
    g_cancellable_cancel(page->files);
    g_object_unref(page->files);
    g_hash_table_unref(page->denied);
    g_free(page);
}

static Request *request(Page *page, const char *feature, const char *method)
{
    Request *r = g_new0(Request, 1);
    g_weak_ref_init(&r->root, page->root);
    r->epoch = page->epoch;
    r->feature = feature;
    r->method = method;
    return r;
}

static void release(gpointer data)
{
    Request *r = data;
    g_weak_ref_clear(&r->root);
    json_decref(r->params);
    g_free(r->slug);
    g_free(r->warning);
    g_free(r->upload_id);
    g_clear_object(&r->stream);
    g_free(r);
}

static void release_closure(gpointer data, GClosure *closure G_GNUC_UNUSED) { release(data); }

static Page *live(Request *r, GtkWidget **hold)
{
    *hold = g_weak_ref_get(&r->root);
    Page *page = *hold ? model(*hold) : NULL;
    return page && r->epoch == page->epoch && page->controller ? page : NULL;
}

static void note(Page *p, const char *text) { gtk_label_set_text(p->feedback, text); }
static void busy(Page *p, gboolean value)
{
    p->busy = value;
    gtk_widget_set_sensitive(p->controls, !value);
}

static gboolean allows(Page *p, const char *feature, const char *method)
{
    return p->controller && app_controller_state(p->controller) == APP_READY &&
        !g_hash_table_contains(p->denied, method) && app_surface_gate(p->controller, app_surface_feature(feature)) == SURFACE_OK;
}

static GtkWidget *text(GtkBox *box, const char *value)
{
    GtkWidget *label = gtk_label_new(value);
    gtk_label_set_xalign(GTK_LABEL(label), 0);
    gtk_label_set_wrap(GTK_LABEL(label), TRUE);
    gtk_label_set_wrap_mode(GTK_LABEL(label), PANGO_WRAP_WORD_CHAR);
    gtk_box_append(box, label);
    return label;
}

static void failure(Page *p, Request *r, SurfaceStatus status)
{
    if (status == SURFACE_DENIED) g_hash_table_add(p->denied, (gpointer)r->method);
    note(p, status == SURFACE_DENIED ? "The daemon denied access" :
        status == SURFACE_UNAVAILABLE ? "Unavailable on this connection" : "Operation not confirmed; it was not retried");
}

static GUri *https_endpoint(const char *raw)
{
    if (!raw) return NULL;
    for (const guint8 *p = (const guint8 *)raw; *p; p++)
        if (*p <= 32 || *p >= 127 || *p == '\\') return NULL;
    const char *authority = strstr(raw, "://");
    if (!authority) return NULL;
    authority += 3;
    for (const char *p = authority; *p && *p != '/' && *p != '?' && *p != '#'; p++)
        if (*p == '%' || *p == '@') return NULL;
    GUri *uri = g_uri_parse(raw, G_URI_FLAGS_NONE, NULL);
    if (!uri) return NULL;
    if (g_ascii_strcasecmp(g_uri_get_scheme(uri), "https") || !g_uri_get_host(uri) ||
        !*g_uri_get_host(uri) || g_uri_get_userinfo(uri) || g_uri_get_fragment(uri)) {
        g_uri_unref(uri);
        return NULL;
    }
    return uri;
}

gboolean capabilities_authorization_url(const char *candidate, const char *descriptor)
{
    g_autoptr(GUri) uri = https_endpoint(candidate);
    g_autoptr(GUri) expected = https_endpoint(descriptor);
    if (!uri || !expected) return FALSE;
    gint port = g_uri_get_port(uri), expected_port = g_uri_get_port(expected);
    return !g_ascii_strcasecmp(g_uri_get_host(uri), g_uri_get_host(expected)) &&
        (port == -1 ? 443 : port) == (expected_port == -1 ? 443 : expected_port);
}

static void browser_opened(GObject *source, GAsyncResult *result, gpointer data)
{
    Request *r = data;
    g_autoptr(GtkWidget) widget = NULL;
    gboolean opened = gtk_uri_launcher_launch_finish(GTK_URI_LAUNCHER(source), result, NULL);
    Page *p = live(r, &widget);
    if (p) note(p, opened ? "Continue in the browser, then refresh authorization status" :
        "The browser did not open. Cancel authorization or check its status.");
    release(r);
}

static void rejected_url_cleanup(SurfaceStatus status, const json_t *reply G_GNUC_UNUSED, gpointer data)
{
    Request *r = data;
    g_autoptr(GtkWidget) widget = NULL;
    Page *p = live(r, &widget);
    if (p) {
        note(p, status == SURFACE_OK ? "The authorization URL failed validation. No browser was opened." :
            "The authorization URL failed validation. No browser was opened; cancellation was not confirmed.");
        reload(p);
    }
    release(r);
}

static void written(SurfaceStatus status, const json_t *reply, gpointer data)
{
    Request *r = data;
    g_autoptr(GtkWidget) widget = NULL;
    Page *p = live(r, &widget);
    if (p) {
        busy(p, FALSE);
        if (status != SURFACE_OK) {
            failure(p, r, status);
            if (status == SURFACE_DENIED) reload(p);
        } else if (!json_is_true(json_object_get(reply, "ok"))) {
            const char *reason = app_string(reply, "message");
            if (!reason) reason = app_string(reply, "error");
            note(p, reason ? reason : "The daemon did not confirm the operation");
        } else {
            if (!strcmp(r->method, "mcp.auth.start")) {
                const char *server = app_string(r->params, "server");
                const char *flow = app_string(reply, "flowId");
                const char *url = app_string(reply, "authorize_url");
                GtkRoot *root = gtk_widget_get_root(widget);
                if (!server || g_strcmp0(server, app_string(reply, "server")) || !flow || !*flow) {
                    note(p, "The daemon did not return the authorization receipt");
                } else if (!capabilities_authorization_url(url, r->warning) || !GTK_IS_WINDOW(root) ||
                           !gtk_widget_get_mapped(widget)) {
                    g_autoptr(json_t) params = json_pack("{s:s,s:s}", "server", server, "flowId", flow);
                    app_surface_call(p->controller, app_surface_feature(r->feature), "mcp.auth.cancel",
                        params, rejected_url_cleanup, r);
                    return;
                } else {
                    g_autoptr(GtkUriLauncher) launch = gtk_uri_launcher_new(url);
                    gtk_uri_launcher_launch(launch, GTK_WINDOW(root), p->files, browser_opened, r);
                    reload(p);
                    return;
                }
            } else if (!strcmp(r->method, "mcp.auth.cancel")) {
                g_autofree char *state = g_strdup_printf("Daemon authorization state: %s",
                    app_string(reply, "flowState") ? app_string(reply, "flowState") : "unknown");
                note(p, state);
            } else if (!strcmp(r->method, "plugins.uninstall")) {
                json_t *flag = json_object_get(reply, "deletedFiles");
                note(p, json_is_false(flag) ?
                    "Removed. The daemon reported deletedFiles: false; this does not prove the source was preserved." :
                    json_is_true(flag) ? "Removed. The daemon reported deleting files." : "Removed; file deletion was not reported.");
            } else if (!strcmp(r->method, "plugins.update")) {
                const char *message = app_string(json_array_get(json_object_get(reply, "outcomes"), 0), "message");
                note(p, message ? message : "No update outcome was returned");
            } else note(p, "The daemon confirmed the operation");
            reload(p);
        }
    }
    release(r);
}

static void submit(Request *r)
{
    g_autoptr(GtkWidget) widget = NULL;
    Page *p = live(r, &widget);
    if (!p || p->busy || !gtk_widget_get_mapped(widget) || !allows(p, r->feature, r->method)) {
        release(r);
        return;
    }
    busy(p, TRUE);
    note(p, "Working…");
    app_surface_call(p->controller, app_surface_feature(r->feature), r->method, r->params, written, r);
}

static void confirm(GObject *source, GAsyncResult *result, gpointer data)
{
    if (!g_strcmp0(adw_alert_dialog_choose_finish(ADW_ALERT_DIALOG(source), result), "accept")) submit(data);
    else release(data);
}

static void clicked(GtkButton *button, gpointer data)
{
    Request *template = data;
    g_autoptr(GtkWidget) widget = NULL;
    Page *p = live(template, &widget);
    if (!p || p->busy || !allows(p, template->feature, template->method)) return;
    Request *r = request(p, template->feature, template->method);
    r->params = json_incref(template->params);
    if (!strcmp(r->method, "plugins.install")) {
        const char *id = gtk_editable_get_text(p->plugin_id), *path = gtk_editable_get_text(p->path);
        if (!*id || !*path) { note(p, "Enter a plugin ID and daemon path"); release(r); return; }
        gboolean git = gtk_drop_down_get_selected(p->source) == 1;
        r->params = json_pack("{s:s,s:{s:s,s:s}}", "plugin_id", id,
            "install", "source", git ? "git" : "path", git ? "url" : "sourcePath", path);
    } else if (!strcmp(r->method, "mcp.put")) {
        const char *name = gtk_editable_get_text(p->server), *url = gtk_editable_get_text(p->endpoint);
        if (!*name || !*url) { note(p, "Enter a server name and endpoint"); release(r); return; }
        r->params = json_pack("{s:s,s:{s:s,s:s}}", "server", name, "config", "type", "http", "url", url);
    }
    if (!strcmp(r->method, "mcp.auth.start")) {
        if (!capabilities_authorization_url(template->warning, template->warning)) {
            note(p, "The authorization descriptor does not contain a valid HTTPS origin");
            release(r);
            return;
        }
        r->warning = g_strdup(template->warning);
        submit(r);
        return;
    }
    if (!template->warning) { submit(r); return; }
    const char *title = gtk_button_get_label(button);
    AdwAlertDialog *dialog = ADW_ALERT_DIALOG(adw_alert_dialog_new(title, template->warning));
    adw_alert_dialog_add_responses(dialog, "cancel", "Cancel", "accept", "Continue", NULL);
    adw_alert_dialog_set_close_response(dialog, "cancel");
    adw_alert_dialog_set_response_appearance(dialog, "accept", ADW_RESPONSE_DESTRUCTIVE);
    adw_alert_dialog_choose(dialog, GTK_WIDGET(button), p->files, confirm, r);
}

static void action(Page *p, GtkBox *box, const char *title, const char *feature, const char *method, json_t *params, const char *warning)
{
    GtkWidget *button = gtk_button_new_with_label(title);
    Request *r = request(p, feature, method);
    r->params = params;
    r->warning = g_strdup(warning);
    gtk_widget_set_halign(button, GTK_ALIGN_START);
    gtk_widget_set_sensitive(button, allows(p, feature, method));
    g_signal_connect_data(button, "clicked", G_CALLBACK(clicked), r, release_closure, 0);
    gtk_box_append(box, button);
}

static GtkEditable *entry(GtkBox *box, const char *title, gboolean enabled)
{
    AdwEntryRow *row = ADW_ENTRY_ROW(adw_entry_row_new());
    adw_preferences_row_set_title(ADW_PREFERENCES_ROW(row), title);
    gtk_widget_set_sensitive(GTK_WIDGET(row), enabled);
    AdwPreferencesGroup *group = ADW_PREFERENCES_GROUP(adw_preferences_group_new());
    adw_preferences_group_add(group, GTK_WIDGET(row));
    gtk_box_append(box, GTK_WIDGET(group));
    return GTK_EDITABLE(row);
}

static void rendered(SurfaceStatus status, const json_t *reply, gpointer data)
{
    Request *r = data;
    g_autoptr(GtkWidget) widget = NULL;
    Page *p = live(r, &widget);
    if (!p || p->read_generation != r->read_generation) { release(r); return; }
    GtkBox *box = p->rows[r->panel];
    if (status != SURFACE_OK) {
        if (status == SURFACE_DENIED) g_hash_table_add(p->denied, (gpointer)r->method);
        text(box, status == SURFACE_DENIED ? "Permission denied" :
            status == SURFACE_UNAVAILABLE ? "Unavailable on this daemon build" : "Could not read this list");
        release(r);
        return;
    }
    const char *keys[] = {"plugins", "descriptors", "skills", "servers", "servers"};
    const json_t *rows = json_object_get(reply, keys[r->panel]);
    if (!json_is_array(rows)) text(box, "Invalid inventory reply");
    else if (!json_array_size(rows)) text(box, "No entries");
    size_t i;
    json_t *item;
    json_array_foreach(rows, i, item) {
        if (r->panel == 4) {
            const char *name = app_string(item, "serverName"), *flow = app_string(item, "flowId");
            const char *state = app_string(item, "flowState");
            if (!name) continue;
            g_autofree char *label = g_strdup_printf("%s — %s", name,
                state ? state : app_string(item, "state") ? app_string(item, "state") : "Unknown");
            text(box, label);
            if (!g_strcmp0(app_string(item, "state"), "authorized") && g_strcmp0(state, "pending")) {
                action(p, box, "Refresh Credential", "mcp-oauth", "mcp.auth.refresh",
                    json_pack("{s:s}", "server", name), NULL);
                action(p, box, "Clear Credential…", "mcp-oauth", "mcp.auth.clear",
                    json_pack("{s:s}", "server", name), "This removes the daemon's saved credential for this server.");
            }
            if (flow && !g_strcmp0(state, "pending"))
                action(p, box, "Cancel Authorization", "mcp-oauth", "mcp.auth.cancel",
                    json_pack("{s:s,s:s}", "server", name, "flowId", flow), NULL);
            continue;
        }
        const char *id = app_string(item, r->panel == 2 ? "skillKey" : r->panel == 3 ? "name" : "id");
        if (!id || !*id) continue;
        const char *name = app_string(item, "name");
        if (r->panel == 1) {
            const char *kind = app_string(item, "presentation");
            const char *title = app_string(item, "title"), *detail = app_string(item, "description");
            title = title && *title ? title : id;
            if (!kind || !*kind || !strcmp(kind, "card")) {
                GtkWidget *card = gtk_expander_new(title);
                GtkWidget *contents = gtk_box_new(GTK_ORIENTATION_VERTICAL, 4);
                text(GTK_BOX(contents), detail ? detail : "");
                gtk_expander_set_child(GTK_EXPANDER(card), contents);
                gtk_expander_set_expanded(GTK_EXPANDER(card), TRUE);
                gtk_box_append(box, card);
            } else if (!strcmp(kind, "full-bleed")) {
                gtk_widget_add_css_class(text(box, title), "heading");
                if (detail) text(box, detail);
            } else if (!strcmp(kind, "frameless")) {
                g_autofree char *line = g_strdup_printf("%s — %s", title, detail ? detail : "");
                text(box, line);
            }
            continue;
        }
        gtk_widget_add_css_class(text(box, name && *name ? name : id), "heading");
        const char *detail = app_string(item, "status");
        if (!detail) detail = app_string(item, "state");
        if (detail) text(box, detail);
        if (r->panel == 0) {
            json_t *enabled = json_object_get(item, "enabled");
            if (json_is_boolean(enabled)) action(p, box, json_is_true(enabled) ? "Disable…" : "Enable", "plugins-edit",
                "plugins.setEnabled", json_pack("{s:s,s:b}", "pluginId", id, "enabled", json_is_false(enabled)),
                json_is_true(enabled) ? "Disabling the plugin may interrupt its tools." : NULL);
            action(p, box, "Update", "plugins-edit", "plugins.update", json_pack("{s:[s]}", "plugin_ids", id), NULL);
            action(p, box, "Remove…", "plugins-edit", "plugins.uninstall", json_pack("{s:s}", "plugin_id", id),
                "The daemon can delete a local plugin source even if it reports otherwise. Back up the source before removal.");
        } else if (r->panel == 2) {
            json_t *disabled = json_object_get(item, "disabled");
            if (json_is_boolean(disabled)) action(p, box, json_is_true(disabled) ? "Enable" : "Disable…", "skills-edit",
                "skills.update", json_pack("{s:s,s:b}", "skill_key", id, "enabled", json_is_true(disabled)),
                json_is_false(disabled) ? "Disabling this skill may interrupt workflows." : NULL);
            size_t j;
            json_t *option;
            json_array_foreach(json_object_get(item, "install"), j, option) {
                const char *option_id = app_string(option, "id"), *label = app_string(option, "label");
                if (name && option_id) action(p, box, label ? label : "Install Dependency…", "skills-edit", "skills.install",
                    json_pack("{s:s,s:s}", "name", name, "install_id", option_id),
                    "The daemon will run the selected dependency installer.");
            }
        } else {
            action(p, box, "Test", "mcp-edit", "mcp.test", json_pack("{s:s}", "server", id), NULL);
            action(p, box, "Reconnect", "mcp-edit", "mcp.reconnect", json_pack("{s:s}", "server", id), NULL);
            action(p, box, "Remove…", "mcp-edit", "mcp.remove", json_pack("{s:s}", "server", id),
                "This removes the server configuration from the daemon.");
            if (json_is_true(json_object_get(item, "oauth_configured"))) {
                const char *expected = app_string(json_object_get(item, "oauth"), "authorize_url");
                if (app_controller_is_local(p->controller) && expected)
                    action(p, box, "Authorize in Browser", "mcp-oauth", "mcp.auth.start",
                        json_pack("{s:s}", "server", id), expected);
                else text(box, "Browser authorization is available only for a local daemon");
            }
        }
    }
    release(r);
}

static void reload(Page *p)
{
    p->read_generation++;
    const char *features[] = {"plugins-read", "plugins-read", "skills-read", "mcp-read", "mcp-oauth"};
    const char *methods[] = {"plugins.list", "plugins.uiDescriptors", "skills.status", "mcp.list", "mcp.authStatus"};
    for (guint i = 0; i < G_N_ELEMENTS(p->rows); i++) {
        GtkBox *box = p->rows[i];
        for (GtkWidget *child; (child = gtk_widget_get_first_child(GTK_WIDGET(box)));)
            gtk_box_remove(box, child);
        Request *r = request(p, features[i], methods[i]);
        r->panel = i;
        r->read_generation = p->read_generation;
        g_autoptr(json_t) params = json_object();
        app_surface_call(p->controller, app_surface_feature(r->feature), r->method, params, rendered, r);
    }
}

static void uploaded(SurfaceStatus status, const json_t *reply, gpointer data)
{
    Request *r = data;
    g_autoptr(GtkWidget) widget = NULL;
    Page *p = live(r, &widget);
    if (!p) { release(r); return; }
    json_t *count = json_object_get(reply, "receivedBytes");
    const char *id = app_string(reply, "uploadId");
    if (status != SURFACE_OK || !id || !*id || !json_is_integer(count) || json_integer_value(count) != r->offset ||
        (r->upload_id && strcmp(id, r->upload_id))) {
        failure(p, r, status);
        busy(p, FALSE);
        release(r);
        return;
    }
    if (!strcmp(r->method, "skills.upload.commit")) {
        json_t *blocked = json_object_get(json_object_get(reply, "verdicts"), "blockedCount");
        g_autofree char *message = json_is_integer(blocked) ?
            g_strdup_printf("Archive staged and scanned, not installed. Blocked findings: %" G_GINT64_FORMAT,
                (gint64)json_integer_value(blocked)) : g_strdup("Archive scan verdicts were not confirmed");
        note(p, message);
        busy(p, FALSE);
        release(r);
        return;
    }
    if (!r->upload_id) r->upload_id = g_strdup(id);
    upload_read(r);
}

static void chunk_read(GObject *source, GAsyncResult *result, gpointer data)
{
    Request *r = data;
    g_autoptr(GtkWidget) widget = NULL;
    Page *p = live(r, &widget);
    g_autoptr(GBytes) bytes = g_input_stream_read_bytes_finish(G_INPUT_STREAM(source), result, NULL);
    if (!p) { release(r); return; }
    gsize count = 0;
    const guchar *raw = bytes ? g_bytes_get_data(bytes, &count) : NULL;
    if (!raw || !count) {
        note(p, "The archive changed or could not be read; upload stopped");
        busy(p, FALSE);
        release(r);
        return;
    }
    g_autofree char *encoded = g_base64_encode(raw, count);
    g_autoptr(json_t) params = json_pack("{s:s,s:I,s:s}", "uploadId", r->upload_id,
        "offset", (json_int_t)r->offset, "dataBase64", encoded);
    r->offset += count;
    r->method = "skills.upload.chunk";
    app_surface_call(p->controller, app_surface_feature(r->feature), r->method, params, uploaded, r);
}

static void upload_read(Request *r)
{
    g_autoptr(GtkWidget) widget = NULL;
    Page *p = live(r, &widget);
    if (!p) { release(r); return; }
    if (r->offset == r->size) {
        g_autoptr(json_t) params = json_pack("{s:s}", "uploadId", r->upload_id);
        r->method = "skills.upload.commit";
        app_surface_call(p->controller, app_surface_feature(r->feature), r->method, params, uploaded, r);
    } else g_input_stream_read_bytes_async(G_INPUT_STREAM(r->stream), MIN(r->size - r->offset, 192 * 1024),
        G_PRIORITY_DEFAULT, p->files, chunk_read, r);
}

static void file_info(GObject *source, GAsyncResult *result, gpointer data)
{
    Request *r = data;
    g_autoptr(GFileInfo) info = g_file_input_stream_query_info_finish(G_FILE_INPUT_STREAM(source), result, NULL);
    g_autoptr(GtkWidget) widget = NULL;
    Page *p = live(r, &widget);
    if (!p) { release(r); return; }
    r->size = info ? g_file_info_get_size(info) : 0;
    if (r->size < 1 || r->size > 256 * 1024 * 1024) {
        note(p, "Choose a readable archive no larger than 256 MiB");
        busy(p, FALSE);
        release(r);
        return;
    }
    g_autoptr(json_t) params = json_pack("{s:s,s:s,s:I}", "kind", "skill-archive", "slug", r->slug, "sizeBytes", (json_int_t)r->size);
    app_surface_call(p->controller, app_surface_feature(r->feature), r->method, params, uploaded, r);
}

static void file_opened(GObject *source, GAsyncResult *result, gpointer data)
{
    Request *r = data;
    r->stream = g_file_read_finish(G_FILE(source), result, NULL);
    g_autoptr(GtkWidget) widget = NULL;
    Page *p = live(r, &widget);
    if (!p) { release(r); return; }
    if (!r->stream) {
        note(p, "The archive could not be opened");
        busy(p, FALSE);
        release(r);
        return;
    }
    g_file_input_stream_query_info_async(r->stream, G_FILE_ATTRIBUTE_STANDARD_SIZE, G_PRIORITY_DEFAULT, p->files, file_info, r);
}

static void file_selected(GObject *source, GAsyncResult *result, gpointer data)
{
    Request *r = data;
    g_autoptr(GFile) file = gtk_file_dialog_open_finish(GTK_FILE_DIALOG(source), result, NULL);
    g_autoptr(GtkWidget) widget = NULL;
    Page *p = live(r, &widget);
    if (!p || !file) {
        if (p) { note(p, "No archive selected"); busy(p, FALSE); }
        release(r);
        return;
    }
    g_file_read_async(file, G_PRIORITY_DEFAULT, p->files, file_opened, r);
}

static void choose_archive(GtkButton *button, gpointer data)
{
    Page *p = data;
    if (p->busy || !allows(p, "skills-upload", "skills.upload.begin")) return;
    g_autofree char *slug = g_strdup(gtk_editable_get_text(p->slug));
    if (!*g_strstrip(slug)) { note(p, "Enter an archive slug"); return; }
    GtkRoot *root = gtk_widget_get_root(GTK_WIDGET(button));
    if (!GTK_IS_WINDOW(root)) return;
    Request *r = request(p, "skills-upload", "skills.upload.begin");
    r->slug = g_steal_pointer(&slug);
    busy(p, TRUE);
    g_autoptr(GtkFileDialog) dialog = gtk_file_dialog_new();
    gtk_file_dialog_set_title(dialog, "Upload Skill Archive");
    gtk_file_dialog_open(dialog, GTK_WINDOW(root), p->files, file_selected, r);
}

static void catalog_reply(SurfaceStatus status, const json_t *reply, gpointer data)
{
    Request *r = data;
    g_autoptr(GtkWidget) widget = NULL;
    Page *p = live(r, &widget);
    guint tab = r->panel;
    if (!p || p->catalog_generation[tab] != r->read_generation) { release(r); return; }
    GtkBox *box = p->catalog_results[tab];
    gtk_box_remove(box, gtk_widget_get_first_child(GTK_WIDGET(box)));
    if (status != SURFACE_OK) { failure(p, r, status); release(r); return; }
    const json_t *results = json_object_get(reply, "results");
    if (!json_is_array(results)) text(box, "Invalid catalog reply");
    else if (!json_array_size(results)) text(box, "No catalog matches");
    size_t i;
    json_t *row;
    json_array_foreach(results, i, row) {
        const char *id = app_string(row, tab ? "skillKey" : "id");
        if (!id || !*id) continue;
        const char *label = app_string(row, tab ? "displayName" : "name");
        gtk_widget_add_css_class(text(box, label && *label ? label : id), "heading");
        const char *description = app_string(row, "description");
        if (description && *description) text(box, description);
        if (tab == 0) {
            const char *catalog_id = app_string(row, "catalogId"), *revision = app_string(row, "catalogRevision");
            if (catalog_id && !strcmp(id, catalog_id) && revision && *revision) {
                g_autofree char *warning = g_strdup_printf("Install %s from the daemon's configured catalog source?", id);
                action(p, box, "Install Plugin…", "plugin-catalog-install", "plugins.install",
                    json_pack("{s:s,s:s}", "catalog_id", catalog_id, "catalog_revision", revision), warning);
            }
        } else {
            size_t j;
            json_t *option;
            json_array_foreach(json_object_get(row, "install"), j, option) {
                const char *install_id = app_string(option, "id"), *name = app_string(option, "label");
                const char *revision = app_string(option, "catalogRevision");
                if (!install_id || !*install_id || !revision || !*revision) continue;
                g_autofree char *warning = g_strdup_printf("Run the daemon's dependency installer %s for %s?", name && *name ? name : install_id, id);
                action(p, box, "Install Dependency…", "skill-catalog-install", "skills.install",
                    json_pack("{s:s,s:s,s:s}", "skill_key", id, "install_id", install_id, "catalog_revision", revision), warning);
            }
        }
    }
    release(r);
}

static void search_catalog(GtkButton *button, gpointer data)
{
    Page *p = data;
    guint tab = GPOINTER_TO_UINT(g_object_get_data(G_OBJECT(button), "catalog-tab"));
    const char *feature = tab ? "skills-read" : "plugins-read";
    const char *method = tab ? "skills.search" : "plugins.search";
    if (p->busy || !allows(p, feature, method)) return;
    g_autofree char *query = g_strdup(gtk_editable_get_text(p->catalog_query[tab]));
    GtkBox *box = p->catalog_results[tab];
    GtkWidget *child;
    while ((child = gtk_widget_get_first_child(GTK_WIDGET(box)))) gtk_box_remove(box, child);
    text(box, "Searching…");
    Request *r = request(p, feature, method);
    r->panel = tab;
    r->read_generation = ++p->catalog_generation[tab];
    json_auto_t *params = json_pack("{s:s,s:i}", "query", g_strstrip(query), "limit", 20);
    app_surface_call(p->controller, app_surface_feature(feature), method, params, catalog_reply, r);
}

static void add_catalog(Page *p, guint tab)
{
    GtkBox *box = GTK_BOX(p->controls);
    gboolean enabled = allows(p, tab ? "skills-read" : "plugins-read", tab ? "skills.search" : "plugins.search");
    p->catalog_query[tab] = entry(box, tab ? "Search skills" : "Search plugins", enabled);
    GtkWidget *search = gtk_button_new_with_label(tab ? "Search Skills" : "Search Plugins");
    gtk_widget_set_sensitive(search, enabled);
    gtk_widget_set_halign(search, GTK_ALIGN_START);
    g_object_set_data(G_OBJECT(search), "catalog-tab", GUINT_TO_POINTER(tab));
    g_signal_connect(search, "clicked", G_CALLBACK(search_catalog), p);
    gtk_box_append(box, search);
    p->catalog_results[tab] = GTK_BOX(gtk_box_new(GTK_ORIENTATION_VERTICAL, 4));
    gtk_box_append(box, GTK_WIDGET(p->catalog_results[tab]));
}

static void refresh_roster(GtkButton *button G_GNUC_UNUSED, gpointer data)
{
    Page *p = data;
    if (!p->busy && p->ready) reload(p);
}

void capabilities_bind(GtkWidget *widget, AppController *controller)
{
    Page *p = model(widget);
    AppFence fence = controller ? app_controller_fence(controller) : (AppFence){0};
    gboolean ready = controller && app_controller_state(controller) == APP_READY;
    mcp_apps_bind(p->mcp_apps, ready ? controller : NULL);
    if (p->ready == ready && p->controller == controller && p->fence.owner == fence.owner && p->fence.generation == fence.generation && p->controls)
        return;
    p->controller = controller;
    p->ready = ready;
    p->fence = fence;
    p->epoch++;
    g_cancellable_cancel(p->files);
    g_clear_object(&p->files);
    p->files = g_cancellable_new();
    g_hash_table_remove_all(p->denied);
    GtkWidget *box = g_object_get_data(G_OBJECT(widget), "body");
    if (p->controls) gtk_box_remove(GTK_BOX(box), p->controls);
    p->controls = gtk_box_new(GTK_ORIENTATION_VERTICAL, 8);
    gtk_box_append(GTK_BOX(box), p->controls);
    busy(p, FALSE);
    if (!ready) { note(p, "Connect to a daemon to continue"); return; }
    note(p, "");
    GtkWidget *refresh = gtk_button_new_with_label("Refresh Capabilities");
    gtk_widget_set_halign(refresh, GTK_ALIGN_START);
    g_signal_connect(refresh, "clicked", G_CALLBACK(refresh_roster), p);
    gtk_box_append(GTK_BOX(p->controls), refresh);
    const char *titles[] = {"Plugins", "Plugin Descriptors", "Skills", "MCP Servers", "MCP Authorization"};
    for (guint i = 0; i < G_N_ELEMENTS(titles); ++i) {
        gtk_widget_add_css_class(text(GTK_BOX(p->controls), titles[i]), "title-3");
        p->rows[i] = GTK_BOX(gtk_box_new(GTK_ORIENTATION_VERTICAL, 4));
        gtk_box_append(GTK_BOX(p->controls), GTK_WIDGET(p->rows[i]));
        if (i == 0) {
            add_catalog(p, 0);
            gboolean install = allows(p, "plugins-edit", "plugins.install");
            p->plugin_id = entry(GTK_BOX(p->controls), "Plugin ID", install);
            const char *sources[] = {"Path on Daemon", "Git Repository", NULL};
            p->source = GTK_DROP_DOWN(gtk_drop_down_new_from_strings(sources));
            gtk_accessible_update_property(GTK_ACCESSIBLE(p->source), GTK_ACCESSIBLE_PROPERTY_LABEL, "Plugin source", -1);
            gtk_widget_set_sensitive(GTK_WIDGET(p->source), install);
            gtk_box_append(GTK_BOX(p->controls), GTK_WIDGET(p->source));
            p->path = entry(GTK_BOX(p->controls), "Plugin path or repository URL", install);
            action(p, GTK_BOX(p->controls), "Install Plugin…", "plugins-edit", "plugins.install", NULL,
                "Install only plugins from a source you trust. This can replace an existing install.");
            action(p, GTK_BOX(p->controls), "Reload Plugins", "plugins-edit", "plugins.refresh", json_object(), NULL);
        } else if (i == 2) {
            add_catalog(p, 1);
            gboolean upload = allows(p, "skills-upload", "skills.upload.begin");
            p->slug = entry(GTK_BOX(p->controls), "Archive slug", upload);
            GtkWidget *button = gtk_button_new_with_label("Upload Skill Archive…");
            gtk_widget_set_sensitive(button, upload);
            gtk_widget_set_halign(button, GTK_ALIGN_START);
            g_signal_connect(button, "clicked", G_CALLBACK(choose_archive), p);
            gtk_box_append(GTK_BOX(p->controls), button);
        } else if (i == 3) {
            gboolean edit = allows(p, "mcp-edit", "mcp.put");
            p->server = entry(GTK_BOX(p->controls), "Server name", edit);
            p->endpoint = entry(GTK_BOX(p->controls), "Server endpoint", edit);
            action(p, GTK_BOX(p->controls), "Save HTTP Server…", "mcp-edit", "mcp.put", NULL,
                "This saves the endpoint on the daemon and can replace an existing server with the same name.");
        }
    }
    reload(p);
}

GtkWidget *capabilities_page_new(void)
{
    GtkWidget *scroll = gtk_scrolled_window_new();
    GtkWidget *box = gtk_box_new(GTK_ORIENTATION_VERTICAL, 12);
    GtkWidget *clamp = adw_clamp_new();
    gtk_widget_set_margin_top(box, 16);
    gtk_widget_set_margin_bottom(box, 16);
    gtk_widget_set_margin_start(box, 16);
    gtk_widget_set_margin_end(box, 16);
    adw_clamp_set_child(ADW_CLAMP(clamp), box);
    gtk_scrolled_window_set_child(GTK_SCROLLED_WINDOW(scroll), clamp);
    Page *p = g_new0(Page, 1);
    p->root = scroll;
    p->files = g_cancellable_new();
    p->denied = g_hash_table_new(g_str_hash, g_str_equal);
    p->feedback = GTK_LABEL(text(GTK_BOX(box), ""));
    p->mcp_apps = mcp_apps_new();
    gtk_box_append(GTK_BOX(box), p->mcp_apps);
    mcp_apps_bind(p->mcp_apps, NULL);
    g_object_set_data_full(G_OBJECT(scroll), "capabilities", p, dispose);
    g_object_set_data(G_OBJECT(scroll), "body", box);
    return scroll;
}
