#include "management.h"
#include "canvas.h"
#include "memory.h"
#include "memory-sync.h"

typedef struct {
    GtkWidget *box, *refresh, *rows, *notice;
    gboolean pending, dirty;
} Panel;

typedef struct {
    GtkWidget *root, *run, *save, *cancel_save, *save_status;
    GCancellable *download;
    GtkWidget *library_tabs, *library_switcher, *memory, *memory_sync;
    const char *route;
    AppController *controller;
    AppFence fence;
    guint epoch;
    char *selection;
    Panel panels[MANAGEMENT_N_OPERATIONS];
} Page;

typedef struct {
    GWeakRef root;
    guint epoch;
    ManagementOperation op;
    char *id;
} Request;

static void read_panel(Page *, ManagementOperation);

static GtkWidget *text(const char *value)
{
    GtkWidget *label = gtk_label_new(value);
    gtk_label_set_xalign(GTK_LABEL(label), 0);
    gtk_label_set_wrap(GTK_LABEL(label), TRUE);
    gtk_label_set_wrap_mode(GTK_LABEL(label), PANGO_WRAP_WORD_CHAR);
    gtk_label_set_selectable(GTK_LABEL(label), TRUE);
    return label;
}

static void clear_rows(Panel *panel)
{
    for (GtkWidget *child; (child = gtk_widget_get_first_child(panel->rows));)
        gtk_box_remove(GTK_BOX(panel->rows), child);
}

static void request_free(Request *request)
{
    g_weak_ref_clear(&request->root);
    g_free(request->id);
    g_free(request);
}

static Request *request_new(Page *page, ManagementOperation op)
{
    Request *request = g_new0(Request, 1);
    g_weak_ref_init(&request->root, page->root);
    request->epoch = page->epoch;
    request->op = op;
    if (op == MANAGEMENT_HISTORY || op == MANAGEMENT_ARTIFACT || op == MANAGEMENT_PREVIEW || op == MANAGEMENT_RUN)
        request->id = g_strdup(page->selection);
    return request;
}

static gboolean ready(Page *page, ManagementOperation op)
{
    return page->controller && app_controller_state(page->controller) == APP_READY &&
        app_surface_gate(page->controller, management_feature(op)) == SURFACE_OK;
}

static void update_run(Page *page)
{
    if (page->run)
        gtk_widget_set_sensitive(page->run, page->selection && ready(page, MANAGEMENT_RUN) &&
            !page->panels[MANAGEMENT_RUN].pending);
}

typedef struct {
    Request *request;
    GCancellable *cancel;
    GBytes *contents;
} Download;

static void update_save(Page *page)
{
    if (!page->save) return;
    gtk_widget_set_sensitive(page->save, page->selection && !page->download && ready(page, MANAGEMENT_PREVIEW));
    gtk_widget_set_visible(page->cancel_save, page->download != NULL);
}

static void cancel_download(Page *page)
{
    if (page->download) g_cancellable_cancel(page->download);
    g_clear_object(&page->download);
    if (page->save_status) gtk_label_set_text(GTK_LABEL(page->save_status), "");
    update_save(page);
}

static Page *current_download(GtkWidget *root, Download *download)
{
    Page *page = root ? g_object_get_data(G_OBJECT(root), "management-page") : NULL;
    return page && page->download == download->cancel && page->epoch == download->request->epoch &&
        !g_strcmp0(page->selection, download->request->id) && !g_cancellable_is_cancelled(download->cancel) ? page : NULL;
}

static void download_done(Page *page, Download *download, const char *notice)
{
    if (page) {
        g_clear_object(&page->download);
        gtk_label_set_text(GTK_LABEL(page->save_status), notice ? notice : "");
        update_save(page);
    }
    request_free(download->request);
    g_clear_pointer(&download->contents, g_bytes_unref);
    g_object_unref(download->cancel);
    g_free(download);
}

static void artifact_written(GObject *file, GAsyncResult *result, gpointer data)
{
    Download *download = data;
    g_autoptr(GtkWidget) root = g_weak_ref_get(&download->request->root);
    gboolean ok = g_file_replace_contents_finish(G_FILE(file), result, NULL, NULL);
    download_done(current_download(root, download), download, ok ? "Artifact saved." : "Could not save the artifact.");
}

static void artifact_destination(GObject *dialog, GAsyncResult *result, gpointer data)
{
    Download *download = data;
    g_autoptr(GtkWidget) root = g_weak_ref_get(&download->request->root);
    g_autoptr(GFile) file = gtk_file_dialog_save_finish(GTK_FILE_DIALOG(dialog), result, NULL);
    Page *page = current_download(root, download);
    if (!file || !page) { download_done(page, download, NULL); return; }
    g_file_replace_contents_bytes_async(file, download->contents, NULL, FALSE,
        G_FILE_CREATE_PRIVATE | G_FILE_CREATE_REPLACE_DESTINATION, download->cancel, artifact_written, download);
}

static void artifact_received(SurfaceStatus status, const json_t *reply, gpointer data)
{
    Download *download = data;
    g_autoptr(GtkWidget) root = g_weak_ref_get(&download->request->root);
    Page *page = current_download(root, download);
    if (!page) { download_done(NULL, download, NULL); return; }
    if (status == SURFACE_OK) download->contents = management_artifact_bytes(reply, download->request->id);
    if (!download->contents) {
        download_done(page, download, status == SURFACE_DENIED ? "The daemon denied access." : "Could not download the artifact.");
        return;
    }
    GtkRoot *parent = gtk_widget_get_root(root);
    if (!GTK_IS_WINDOW(parent)) { download_done(page, download, NULL); return; }
    g_autoptr(GtkFileDialog) dialog = gtk_file_dialog_new();
    gtk_file_dialog_set_title(dialog, "Save Artifact");
    gtk_file_dialog_set_initial_name(dialog, "Artifact");
    gtk_file_dialog_save(dialog, GTK_WINDOW(parent), download->cancel, artifact_destination, download);
}

static void save_artifact(GtkButton *button G_GNUC_UNUSED, gpointer data)
{
    Page *page = data;
    if (page->download || !page->selection || !ready(page, MANAGEMENT_PREVIEW)) return;
    Download *download = g_new0(Download, 1);
    download->request = request_new(page, MANAGEMENT_PREVIEW);
    download->cancel = g_cancellable_new();
    page->download = g_object_ref(download->cancel);
    gtk_label_set_text(GTK_LABEL(page->save_status), "Downloading…");
    update_save(page);
    g_autoptr(json_t) params = json_pack("{s:s}", "artifactId", download->request->id);
    app_surface_call_cancellable(page->controller, management_feature(MANAGEMENT_PREVIEW), management_method(MANAGEMENT_PREVIEW),
                                 params, download->cancel, artifact_received, download);
}

static void cancel_save_clicked(GtkButton *button G_GNUC_UNUSED, gpointer data)
{
    cancel_download(data);
}

static void row_activated(GtkButton *button, gpointer data)
{
    Page *page = data;
    gboolean routine = page->run != NULL;
    ManagementOperation op = routine ? MANAGEMENT_HISTORY : MANAGEMENT_ARTIFACT;
    const char *id = g_object_get_data(G_OBJECT(button), "management-id");
    cancel_download(page);
    g_free(page->selection);
    page->selection = g_strdup(id);
    update_save(page);
    gtk_widget_set_visible(page->panels[op].box, TRUE);
    if (!routine) {
        Panel *preview = &page->panels[MANAGEMENT_PREVIEW];
        clear_rows(preview);
        gtk_widget_set_visible(preview->box, FALSE);
    }
    update_run(page);
    read_panel(page, op);
}

static void completed(SurfaceStatus status, const json_t *payload, gpointer data)
{
    Request *request = data;
    g_autoptr(GtkWidget) root = g_weak_ref_get(&request->root);
    Page *page = root ? g_object_get_data(G_OBJECT(root), "management-page") : NULL;
    if (!page || request->epoch != page->epoch) { request_free(request); return; }
    ManagementOperation op = request->op;
    Panel *panel = &page->panels[op];
    panel->pending = FALSE;
    gboolean selection_matches = !request->id || !g_strcmp0(request->id, page->selection);
    gboolean dirty = panel->dirty;
    panel->dirty = FALSE;
    if (panel->refresh) gtk_widget_set_sensitive(panel->refresh, ready(page, op));
    update_run(page);
    if (selection_matches && status != SURFACE_STALE) {
        clear_rows(panel);
        g_autoptr(json_t) rows = status == SURFACE_OK ? management_project(op, payload, request->id) : NULL;
        const char *notice = rows ? (json_array_size(rows) ? "" : "No results.") :
            status == SURFACE_DENIED ? "The daemon denied access." :
            status == SURFACE_UNAVAILABLE ? "Unavailable on this daemon build." :
            op == MANAGEMENT_RUN ? "Run not confirmed. Check history before trying again." :
            "Could not read a compatible response from the daemon.";
        gtk_label_set_text(GTK_LABEL(panel->notice), notice);
        gtk_widget_set_visible(panel->notice, *notice != 0);
        size_t i;
        json_t *row;
        gboolean selected_exists = FALSE;
        json_array_foreach(rows, i, row) {
            const char *id = app_string(row, "id"), *value = app_string(row, "text");
            if (!g_strcmp0(id, page->selection)) selected_exists = TRUE;
            g_autofree char *label = g_strdup_printf("%s: %s", id, value);
            GtkWidget *item = op == MANAGEMENT_PREVIEW && canvas_html_mime(app_string(json_object_get(payload, "artifact"), "mimeType")) ?
                canvas_static_html(value) : text(label);
            if (op == MANAGEMENT_JOBS || op == MANAGEMENT_ARTIFACTS) {
                GtkWidget *line = gtk_box_new(GTK_ORIENTATION_HORIZONTAL, 8);
                GtkWidget *button = gtk_button_new_with_label(op == MANAGEMENT_JOBS ? "History" : "Open");
                g_autofree char *accessible = g_strdup_printf("%s: %s", op == MANAGEMENT_JOBS ? "History" : "Open", id);
                gtk_accessible_update_property(GTK_ACCESSIBLE(button), GTK_ACCESSIBLE_PROPERTY_LABEL, accessible, -1);
                g_object_set_data_full(G_OBJECT(button), "management-id", g_strdup(id), g_free);
                g_signal_connect(button, "clicked", G_CALLBACK(row_activated), page);
                gtk_widget_set_hexpand(item, TRUE);
                gtk_box_append(GTK_BOX(line), item);
                gtk_box_append(GTK_BOX(line), button);
                item = line;
            }
            gtk_box_append(GTK_BOX(panel->rows), item);
        }
        if (op == MANAGEMENT_JOBS && !selected_exists) {
            g_clear_pointer(&page->selection, g_free);
            gtk_widget_set_visible(page->panels[MANAGEMENT_HISTORY].box, FALSE);
            update_run(page);
        }
        if (op == MANAGEMENT_RUN) read_panel(page, MANAGEMENT_HISTORY);
        if (op == MANAGEMENT_ARTIFACT && rows) {
            const json_t *artifact = json_object_get(payload, "artifact");
            const json_t *size = json_object_get(artifact, "sizeBytes");
            const char *mime = app_string(artifact, "mimeType");
            gboolean previewable = (!g_strcmp0(mime, "text/plain") || canvas_html_mime(mime)) &&
                json_is_integer(size) && json_integer_value(size) >= 0 && json_integer_value(size) <= 65536;
            gtk_widget_set_visible(page->panels[MANAGEMENT_PREVIEW].box, previewable);
            if (previewable) read_panel(page, MANAGEMENT_PREVIEW);
        }
    }
    request_free(request);
    if (dirty) read_panel(page, op);
}

static void read_panel(Page *page, ManagementOperation op)
{
    Panel *panel = &page->panels[op];
    if (!panel->box) return;
    if (panel->pending) { if (op != MANAGEMENT_RUN) panel->dirty = TRUE; return; }
    Request *request = request_new(page, op);
    if ((op == MANAGEMENT_HISTORY || op == MANAGEMENT_RUN || op == MANAGEMENT_ARTIFACT || op == MANAGEMENT_PREVIEW) &&
        !request->id) { request_free(request); return; }
    if (!ready(page, op)) {
        completed(app_surface_gate(page->controller, management_feature(op)) == SURFACE_DENIED
                  ? SURFACE_DENIED : SURFACE_UNAVAILABLE, NULL, request);
        return;
    }
    g_autoptr(json_t) params = op == MANAGEMENT_JOBS ? json_pack("{s:i}", "limit", 100) :
        request->id ? json_pack("{s:s}", op == MANAGEMENT_ARTIFACT || op == MANAGEMENT_PREVIEW ? "artifactId" : "id", request->id) :
        json_object();
    panel->pending = TRUE;
    if (panel->refresh) gtk_widget_set_sensitive(panel->refresh, FALSE);
    update_run(page);
    gtk_label_set_text(GTK_LABEL(panel->notice), "Loading…");
    gtk_widget_set_visible(panel->notice, TRUE);
    app_surface_call(page->controller, management_feature(op), management_method(op), params, completed, request);
}

static void refresh_clicked(GtkButton *button, gpointer data)
{
    read_panel(data, GPOINTER_TO_UINT(g_object_get_data(G_OBJECT(button), "management-op")));
}

static void confirmation(AdwAlertDialog *dialog G_GNUC_UNUSED, const char *response, gpointer data)
{
    Request *request = data;
    g_autoptr(GtkWidget) root = g_weak_ref_get(&request->root);
    Page *page = root ? g_object_get_data(G_OBJECT(root), "management-page") : NULL;
    if (page && request->epoch == page->epoch && !g_strcmp0(page->selection, request->id) &&
        !strcmp(response, "run") && ready(page, MANAGEMENT_RUN)) read_panel(page, MANAGEMENT_RUN);
}

static void free_confirmation(gpointer data, GClosure *closure G_GNUC_UNUSED)
{
    request_free(data);
}

static void confirm_run(GtkButton *button G_GNUC_UNUSED, gpointer data)
{
    Page *page = data;
    if (!page->selection || !ready(page, MANAGEMENT_RUN)) return;
    g_autofree char *title = g_strdup_printf("Run %s Now?", page->selection);
    AdwDialog *dialog = adw_alert_dialog_new(title, "This starts the job immediately and may change data or contact external services.");
    adw_alert_dialog_add_responses(ADW_ALERT_DIALOG(dialog), "cancel", "Cancel", "run", "Run Now", NULL);
    adw_alert_dialog_set_default_response(ADW_ALERT_DIALOG(dialog), "cancel");
    adw_alert_dialog_set_close_response(ADW_ALERT_DIALOG(dialog), "cancel");
    g_signal_connect_data(dialog, "response", G_CALLBACK(confirmation), request_new(page, MANAGEMENT_RUN),
                          free_confirmation, 0);
    adw_dialog_present(dialog, page->root);
}

static void panel_new(Page *page, ManagementOperation op, const char *title, gboolean selected)
{
    Panel *panel = &page->panels[op];
    panel->box = gtk_box_new(GTK_ORIENTATION_VERTICAL, 6);
    GtkWidget *heading = text(title);
    gtk_widget_add_css_class(heading, "heading");
    gtk_box_append(GTK_BOX(panel->box), heading);
    if (op != MANAGEMENT_RUN) {
        panel->refresh = gtk_button_new_with_label("Refresh");
        gtk_widget_set_halign(panel->refresh, GTK_ALIGN_START);
        g_object_set_data(G_OBJECT(panel->refresh), "management-op", GUINT_TO_POINTER(op));
        g_signal_connect(panel->refresh, "clicked", G_CALLBACK(refresh_clicked), page);
        gtk_box_append(GTK_BOX(panel->box), panel->refresh);
    }
    panel->notice = text(NULL);
    panel->rows = gtk_box_new(GTK_ORIENTATION_VERTICAL, 6);
    gtk_box_append(GTK_BOX(panel->box), panel->notice);
    gtk_box_append(GTK_BOX(panel->box), panel->rows);
    gtk_box_append(GTK_BOX(page->root), panel->box);
    gtk_widget_set_visible(panel->box, !selected);
}

static void page_free(gpointer data)
{
    Page *page = data;
    if (page->download) g_cancellable_cancel(page->download);
    g_clear_object(&page->download);
    g_free(page->selection);
    g_free(page);
}

static void library_tab_changed(GtkStack *stack, GParamSpec *unused G_GNUC_UNUSED, Page *page)
{
    memory_page_bind(page->memory, page->controller, gtk_stack_get_visible_child(stack) == page->memory);
    memory_sync_bind(page->memory_sync, page->controller, gtk_stack_get_visible_child(stack) == page->memory_sync);
}

static void library_memory_tab(Page *page)
{
    GtkWidget *artifacts = gtk_box_new(GTK_ORIENTATION_VERTICAL, 12);
    for (GtkWidget *child; (child = gtk_widget_get_first_child(page->root));) {
        g_object_ref(child);
        gtk_box_remove(GTK_BOX(page->root), child);
        gtk_box_append(GTK_BOX(artifacts), child);
        g_object_unref(child);
    }
    page->library_tabs = gtk_stack_new();
    gtk_widget_set_vexpand(page->root, TRUE);
    gtk_widget_set_vexpand(page->library_tabs, TRUE);
    gtk_stack_set_vhomogeneous(GTK_STACK(page->library_tabs), FALSE);
    page->library_switcher = gtk_stack_switcher_new();
    gtk_stack_switcher_set_stack(GTK_STACK_SWITCHER(page->library_switcher), GTK_STACK(page->library_tabs));
    gtk_box_append(GTK_BOX(page->root), page->library_switcher);
    gtk_box_append(GTK_BOX(page->root), page->library_tabs);
    GtkWidget *artifact_scroll = gtk_scrolled_window_new();
    gtk_scrolled_window_set_policy(GTK_SCROLLED_WINDOW(artifact_scroll), GTK_POLICY_NEVER, GTK_POLICY_AUTOMATIC);
    gtk_scrolled_window_set_child(GTK_SCROLLED_WINDOW(artifact_scroll), artifacts);
    gtk_stack_add_titled(GTK_STACK(page->library_tabs), artifact_scroll, "artifacts", "Artifacts");
    page->memory = memory_page();
    gtk_widget_set_visible(page->memory, FALSE);
    gtk_widget_set_visible(page->library_switcher, FALSE);
    gtk_stack_add_titled(GTK_STACK(page->library_tabs), page->memory, "memory", "Memory");
    page->memory_sync = memory_sync_page();
    GtkStackPage *sync_page = gtk_stack_add_titled(GTK_STACK(page->library_tabs), page->memory_sync, "memory-sync", "Memory Sync");
    gtk_stack_page_set_visible(sync_page, FALSE);
    g_signal_connect(page->library_tabs, "notify::visible-child", G_CALLBACK(library_tab_changed), page);
}

GtkWidget *management_page(const char *route)
{
    GtkWidget *root = gtk_box_new(GTK_ORIENTATION_VERTICAL, 12);
    Page *page = g_new0(Page, 1);
    page->root = root;
    page->route = route;
    if (!strcmp(route, METIQ_DESKTOP_ROUTE_routines)) {
        panel_new(page, MANAGEMENT_JOBS, "Scheduled Jobs", FALSE);
        panel_new(page, MANAGEMENT_HISTORY, "Run History", TRUE);
        page->run = gtk_button_new_with_label("Run Now…");
        gtk_widget_set_halign(page->run, GTK_ALIGN_START);
        g_signal_connect(page->run, "clicked", G_CALLBACK(confirm_run), page);
        gtk_box_append(GTK_BOX(root), page->run);
        panel_new(page, MANAGEMENT_RUN, "Manual Run", TRUE);
        g_object_bind_property(page->panels[MANAGEMENT_HISTORY].box, "visible",
                               page->panels[MANAGEMENT_RUN].box, "visible", G_BINDING_SYNC_CREATE);
    } else if (!strcmp(route, METIQ_DESKTOP_ROUTE_library)) {
        GtkWidget *canvases = canvas_library_new();
        g_object_set_data(G_OBJECT(root), "canvases", canvases);
        gtk_box_append(GTK_BOX(root), canvases);
        panel_new(page, MANAGEMENT_ARTIFACTS, "Artifacts", FALSE);
        panel_new(page, MANAGEMENT_ARTIFACT, "Artifact Details", TRUE);
        GtkWidget *actions = gtk_box_new(GTK_ORIENTATION_HORIZONTAL, 8);
        page->save = gtk_button_new_with_mnemonic("_Save Artifact…");
        page->cancel_save = gtk_button_new_with_mnemonic("_Cancel Download");
        page->save_status = text(NULL);
        g_signal_connect(page->save, "clicked", G_CALLBACK(save_artifact), page);
        g_signal_connect(page->cancel_save, "clicked", G_CALLBACK(cancel_save_clicked), page);
        gtk_box_append(GTK_BOX(actions), page->save);
        gtk_box_append(GTK_BOX(actions), page->cancel_save);
        gtk_box_append(GTK_BOX(root), actions);
        gtk_box_append(GTK_BOX(root), page->save_status);
        update_save(page);
        panel_new(page, MANAGEMENT_PREVIEW, "Preview", TRUE);
        library_memory_tab(page);
    } else if (!strcmp(route, METIQ_DESKTOP_ROUTE_overview)) {
        panel_new(page, MANAGEMENT_HEALTH, "Daemon Health", FALSE);
        panel_new(page, MANAGEMENT_STATUS, "Daemon Status", FALSE);
        panel_new(page, MANAGEMENT_USAGE, "Usage", FALSE);
    } else if (!strcmp(route, METIQ_DESKTOP_ROUTE_diagnostics)) {
        panel_new(page, MANAGEMENT_DOCTOR, "Daemon Checks", FALSE);
    } else {
        g_object_ref_sink(root);
        g_object_unref(root);
        g_free(page);
        return NULL;
    }
    g_object_set_data_full(G_OBJECT(root), "management-page", page, page_free);
    return root;
}

void management_bind(GtkWidget *root, AppController *controller, AppChange change)
{
    if (!root) return;
    Page *page = g_object_get_data(G_OBJECT(root), "management-page");
    if (change == APP_MEMORY_SYNC_PAIRING) {
        if (controller && page->memory_sync) memory_sync_event(page->memory_sync, controller);
        return;
    }
    if (controller && app_controller_state(controller) != APP_READY) controller = NULL;
    GtkWidget *canvases = g_object_get_data(G_OBJECT(root), "canvases");
    if (canvases) canvas_library_bind(canvases, controller, change);
    if (page->memory && change == APP_MEMORY_CHANGED) memory_page_invalidate(page->memory);
    AppFence fence = controller ? app_controller_fence(controller) : (AppFence){0};
    if (page->controller != controller || page->fence.owner != fence.owner ||
        page->fence.generation != fence.generation || change == APP_STATE) {
        page->fence = fence;
        page->controller = controller;
        if (page->memory) {
            gboolean available = memory_page_available(controller);
            gboolean sync = controller && (app_controller_allows(controller, METIQ_DESKTOP_METHOD_memory_sync_status) ||
                                            app_controller_memory_sync_pairing_allowed(controller));
            gtk_widget_set_visible(page->memory, available);
            gtk_stack_page_set_visible(gtk_stack_get_page(GTK_STACK(page->library_tabs), page->memory_sync), sync);
            gtk_widget_set_visible(page->library_switcher, available || sync);
            library_tab_changed(GTK_STACK(page->library_tabs), NULL, page);
        }
        page->epoch++;
        g_clear_pointer(&page->selection, g_free);
        cancel_download(page);
        for (guint op = 0; op < MANAGEMENT_N_OPERATIONS; op++) {
            Panel *panel = &page->panels[op];
            if (!panel->box) continue;
            panel->pending = panel->dirty = FALSE;
            clear_rows(panel);
            if (op == MANAGEMENT_ARTIFACT || op == MANAGEMENT_HISTORY || op == MANAGEMENT_PREVIEW || op == MANAGEMENT_RUN)
                gtk_widget_set_visible(panel->box, FALSE);
            else read_panel(page, op);
        }
        update_run(page);
    } else if (change == APP_ROUTINES_CHANGED) {
        read_panel(page, MANAGEMENT_JOBS);
        if (page->selection) read_panel(page, MANAGEMENT_HISTORY);
    } else if (change == APP_HEALTH_CHANGED) {
        read_panel(page, MANAGEMENT_HEALTH);
        read_panel(page, MANAGEMENT_STATUS);
    }
}
