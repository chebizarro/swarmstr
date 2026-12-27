#include "review.h"
#include "canvas.h"
#include <string.h>

#define LIST METIQ_DESKTOP_FEATURE_worktree_list
#define REVIEW METIQ_DESKTOP_FEATURE_worktree_review
#define MANAGE METIQ_DESKTOP_FEATURE_worktree_manage
#define TOUCHED METIQ_DESKTOP_FEATURE_session_touched_files

typedef struct {
    GtkWidget *root, *refresh, *notice, *receipt, *rows, *pane, *status_rows, *admin, *repo, *name, *base, *restore;
    AppController *controller;
    guint64 epoch, binding, revision;
    AppFence fence;
    char *session, *endpoint;
    gboolean changes, busy;
} Page;

typedef struct {
    GWeakRef root;
    guint64 binding, revision;
    const char *method;
    char *id, *cursor;
    json_t *params;
} Request;

static GtkWidget *label(const char *text)
{
    GtkWidget *widget = gtk_label_new(text);
    gtk_label_set_xalign(GTK_LABEL(widget), 0);
    gtk_label_set_wrap(GTK_LABEL(widget), TRUE);
    gtk_label_set_selectable(GTK_LABEL(widget), TRUE);
    return widget;
}

static void clear(GtkWidget *box)
{
    GtkWidget *child;
    while ((child = gtk_widget_get_first_child(box))) gtk_box_remove(GTK_BOX(box), child);
}

static void notice(Page *p, const char *message) { gtk_label_set_text(GTK_LABEL(p->notice), message); }

static gboolean allowed(Page *p, const char *feature)
{
    return app_surface_gate(p->controller, app_surface_feature(feature)) == SURFACE_OK;
}

static const char *problem(SurfaceStatus status)
{
    if (status == SURFACE_DENIED) return "Permission denied by the gateway.";
    if (status == SURFACE_UNAVAILABLE || status == SURFACE_STALE) return "Unavailable on this connection.";
    return "The gateway did not confirm the request.";
}

static Request *request(Page *p, const char *method, const char *id, const char *cursor, json_t *params)
{
    Request *r = g_new0(Request, 1);
    g_weak_ref_init(&r->root, p->root);
    r->binding = p->binding; r->revision = p->revision; r->method = method;
    r->id = g_strdup(id); r->cursor = g_strdup(cursor); r->params = json_incref(params);
    return r;
}

static void request_free(Request *r)
{
    g_weak_ref_clear(&r->root);
    g_free(r->id); g_free(r->cursor); json_decref(r->params); g_free(r);
}
G_DEFINE_AUTOPTR_CLEANUP_FUNC(Request, request_free)

static Page *current(Request *r, GtkWidget *root, gboolean revision)
{
    Page *p = root ? g_object_get_data(G_OBJECT(root), "review-page") : NULL;
    return p && p->binding == r->binding && (!revision || p->revision == r->revision) ? p : NULL;
}

static void call(Page *p, const char *feature, Request *r, SurfaceReply done)
{
    app_surface_call(p->controller, app_surface_feature(feature), r->method, r->params, done, r);
}

GtkWidget *worktree_review_pane(void)
{
    GtkWidget *pane = gtk_box_new(GTK_ORIENTATION_VERTICAL, 6);
    gtk_widget_set_name(pane, "worktree-review-read-only");
    return pane;
}

static GtkWidget *text_view(const char *text, gboolean patch)
{
    GtkWidget *view = gtk_text_view_new();
    gtk_text_view_set_editable(GTK_TEXT_VIEW(view), FALSE);
    gtk_text_view_set_monospace(GTK_TEXT_VIEW(view), TRUE);
    gtk_text_view_set_wrap_mode(GTK_TEXT_VIEW(view), GTK_WRAP_CHAR);
    GtkTextBuffer *buffer = gtk_text_view_get_buffer(GTK_TEXT_VIEW(view));
    if (!patch) { gtk_text_buffer_set_text(buffer, text, -1); return view; }
    GtkTextTag *header = gtk_text_buffer_create_tag(buffer, NULL, "weight", PANGO_WEIGHT_BOLD, NULL);
    GtkTextTag *add = gtk_text_buffer_create_tag(buffer, NULL, "weight", PANGO_WEIGHT_BOLD, "underline", PANGO_UNDERLINE_SINGLE, NULL);
    GtkTextTag *del = gtk_text_buffer_create_tag(buffer, NULL, "weight", PANGO_WEIGHT_BOLD, "style", PANGO_STYLE_ITALIC, NULL);
    GtkTextIter end;
    gtk_text_buffer_get_end_iter(buffer, &end);
    while (*text) {
        const char *newline = strchr(text, '\n');
        gssize size = newline ? newline - text + 1 : (gssize)strlen(text);
        GtkTextTag *tag = g_str_has_prefix(text, "@@") || g_str_has_prefix(text, "+++ ") || g_str_has_prefix(text, "--- ") ? header :
            *text == '+' ? add : *text == '-' ? del : NULL;
        if (tag) gtk_text_buffer_insert_with_tags(buffer, &end, text, size, tag, NULL);
        else gtk_text_buffer_insert(buffer, &end, text, size);
        text += size;
    }
    return view;
}

static void load(Page *p);
static void load_diff(Page *p, const char *id, const char *cursor);
static void load_status(Page *p, const char *id, const char *cursor);

static void more_clicked(GtkButton *button, Page *p)
{
    g_autofree char *id = g_strdup(g_object_get_data(G_OBJECT(button), "id"));
    g_autofree char *cursor = g_strdup(g_object_get_data(G_OBJECT(button), "cursor"));
    gboolean status_page = GPOINTER_TO_INT(g_object_get_data(G_OBJECT(button), "status-page"));
    gtk_box_remove(GTK_BOX(gtk_widget_get_parent(GTK_WIDGET(button))), GTK_WIDGET(button));
    if (status_page) load_status(p, id, cursor);
    else load_diff(p, id, cursor);
}

static void more_button(Page *p, const char *id, const char *cursor, const char *title, gboolean status_page)
{
    GtkWidget *button = gtk_button_new_with_label(title);
    g_object_set_data_full(G_OBJECT(button), "id", g_strdup(id), g_free);
    g_object_set_data_full(G_OBJECT(button), "cursor", g_strdup(cursor), g_free);
    g_object_set_data(G_OBJECT(button), "status-page", GINT_TO_POINTER(status_page));
    g_signal_connect(button, "clicked", G_CALLBACK(more_clicked), p);
    gtk_box_append(GTK_BOX(status_page ? p->status_rows : p->pane), button);
}

static void diff_done(SurfaceStatus status, const json_t *out, gpointer data)
{
    g_autoptr(Request) r = data;
    g_autoptr(GtkWidget) root = g_weak_ref_get(&r->root);
    Page *p = current(r, root, TRUE);
    if (!p) return;
    const char *next = app_string(out, "cursor");
    json_t *files = json_object_get(out, "files");
    if (status != SURFACE_OK || !json_is_array(files) || (next && !g_strcmp0(next, r->cursor))) {
        notice(p, status == SURFACE_OK ? "Invalid diff page." : problem(status));
        if (allowed(p, REVIEW)) more_button(p, r->id, r->cursor, "Retry Diff Page", FALSE);
        return;
    }
    notice(p, "");
    if (!r->cursor && !json_array_size(files)) gtk_box_append(GTK_BOX(p->pane), label("No diff files."));
    size_t i; json_t *file;
    json_array_foreach(files, i, file) {
        const char *path = app_string(file, "path"), *patch = app_string(file, "patch");
        if (!path) continue;
        const char *suffix = json_is_true(json_object_get(file, "binary")) ? " (Binary; patch omitted)" :
            json_is_true(json_object_get(file, "truncated")) ? " (Truncated)" : "";
        g_autofree char *heading = g_strconcat(path, suffix, NULL);
        GtkWidget *file_view = gtk_expander_new(heading);
        gtk_expander_set_child(GTK_EXPANDER(file_view), text_view(patch ? patch : "", TRUE));
        gtk_box_append(GTK_BOX(p->pane), file_view);
    }
    if (next && *next) more_button(p, r->id, next, "Load More Diff Files", FALSE);
}

static void load_diff(Page *p, const char *id, const char *cursor)
{
    g_autoptr(json_t) params = json_pack("{s:s}", "id", id);
    if (cursor) json_object_set_new(params, "cursor", json_string(cursor));
    call(p, REVIEW, request(p, METIQ_DESKTOP_METHOD_worktrees_diff, id, cursor, params), diff_done);
}

static void status_done(SurfaceStatus status, const json_t *out, gpointer data)
{
    g_autoptr(Request) r = data;
    g_autoptr(GtkWidget) root = g_weak_ref_get(&r->root);
    Page *p = current(r, root, TRUE);
    if (!p) return;
    const char *branch = app_string(out, "branch");
    json_t *files = json_object_get(out, "files");
    const char *next = app_string(out, "cursor");
    if (status != SURFACE_OK || !branch || !json_is_array(files) ||
        (next && (!*next || !g_strcmp0(next, r->cursor))) ||
        (!!next != json_is_true(json_object_get(out, "truncated")))) {
        notice(p, status == SURFACE_OK ? "Invalid worktree status page." : problem(status));
        if (allowed(p, REVIEW)) more_button(p, r->id, r->cursor, "Retry Status Page", TRUE);
        return;
    }
    notice(p, "");
    if (!r->cursor) {
        g_autofree char *heading = g_strdup_printf("%s · Ahead %lld · Behind %lld", branch,
            (long long)json_integer_value(json_object_get(out, "ahead")), (long long)json_integer_value(json_object_get(out, "behind")));
        gtk_box_append(GTK_BOX(p->status_rows), label(heading));
        if (!json_array_size(files) && !next) gtk_box_append(GTK_BOX(p->status_rows), label("No uncommitted changes."));
    }
    size_t i; json_t *file;
    json_array_foreach(files, i, file) {
        const char *path = app_string(file, "path"), *index = app_string(file, "index"), *tree = app_string(file, "worktree");
        if (!path) continue;
        g_autofree char *text = g_strdup_printf("%s%s  %s", index ? index : "", tree ? tree : "", path);
        gtk_box_append(GTK_BOX(p->status_rows), label(text));
    }
    if (next) more_button(p, r->id, next, "Load More Status Files", TRUE);
    if (!r->cursor) {
        gtk_box_append(GTK_BOX(p->pane), label("Unified Diff"));
        load_diff(p, r->id, NULL);
    }
}

static void load_status(Page *p, const char *id, const char *cursor)
{
    g_autoptr(json_t) params = json_pack("{s:s}", "id", id);
    if (cursor) json_object_set_new(params, "cursor", json_string(cursor));
    call(p, REVIEW, request(p, METIQ_DESKTOP_METHOD_worktrees_status, id, cursor, params), status_done);
}

static void preview_released(SurfaceStatus status G_GNUC_UNUSED, const json_t *out G_GNUC_UNUSED, gpointer data G_GNUC_UNUSED) {}

static void preview_done(SurfaceStatus status, const json_t *out, gpointer data)
{
    g_autoptr(Request) r = data;
    g_autoptr(GtkWidget) root = g_weak_ref_get(&r->root);
    Page *p = current(r, root, FALSE);
    if (!p) return;
    const char *id = app_string(out, "previewId"), *html = app_string(out, "html");
    if (status == SURFACE_OK && id) {
        json_auto_t *params = json_pack("{s:s,s:s,s:s}", "sessionKey", p->session, "path", r->id, "previewId", id);
        app_surface_call(p->controller, app_surface_feature(METIQ_DESKTOP_FEATURE_session_files),
            METIQ_DESKTOP_METHOD_sessions_files_preview_release, params, preview_released, NULL);
    }
    if (!current(r, root, TRUE)) return;
    if (status != SURFACE_OK || g_strcmp0(app_string(out, "status"), "ready") || !html || !id) {
        notice(p, "HTML preview is unavailable.");
        return;
    }
    notice(p, "");
    gtk_box_append(GTK_BOX(p->pane), canvas_static_html(html));
}

static void file_done(SurfaceStatus status, const json_t *out, gpointer data)
{
    g_autoptr(Request) r = data;
    g_autoptr(GtkWidget) root = g_weak_ref_get(&r->root);
    Page *p = current(r, root, TRUE);
    if (!p) return;
    const json_t *file = json_object_get(out, "file");
    if (status != SURFACE_OK || g_strcmp0(app_string(out, "sessionKey"), p->session) || g_strcmp0(app_string(file, "path"), r->id)) {
        notice(p, status == SURFACE_OK ? "Invalid file preview." : problem(status)); return;
    }
    notice(p, "");
    const char *text = app_string(file, "content");
    gtk_box_append(GTK_BOX(p->pane), label(r->id));
    const char *extension = strrchr(r->id, '.');
    if (extension && (!g_ascii_strcasecmp(extension, ".html") || !g_ascii_strcasecmp(extension, ".htm"))) {
        notice(p, "Loading HTML preview…");
        json_auto_t *params = json_pack("{s:s,s:s,s:s}", "sessionKey", p->session, "path", r->id, "html", text ? text : "");
        call(p, METIQ_DESKTOP_FEATURE_session_files,
             request(p, METIQ_DESKTOP_METHOD_sessions_files_preview, r->id, NULL, params), preview_done);
    } else gtk_box_append(GTK_BOX(p->pane), text_view(text ? text : "", FALSE));
}

static void select_row(GtkButton *button, Page *p)
{
    const char *id = g_object_get_data(G_OBJECT(button), "id");
    p->revision++;
    clear(p->pane);
    notice(p, "Loading…");
    if (!p->changes) {
        p->status_rows = gtk_box_new(GTK_ORIENTATION_VERTICAL, 6);
        gtk_box_append(GTK_BOX(p->pane), p->status_rows);
        load_status(p, id, NULL);
        return;
    }
    g_autoptr(json_t) params = json_pack("{s:s,s:s}", "sessionKey", p->session, "path", id);
    call(p, TOUCHED, request(p, METIQ_DESKTOP_METHOD_sessions_files_get, id, NULL, params), file_done);
}

static void mutation_done(SurfaceStatus status, const json_t *result, gpointer data)
{
    g_autoptr(Request) r = data;
    g_autoptr(GtkWidget) root = g_weak_ref_get(&r->root);
    Page *p = current(r, root, FALSE);
    if (!p) return;
    p->busy = FALSE;
    g_autofree char *text = NULL;
    if (status != SURFACE_OK) text = g_strdup(problem(status));
    else if (!strcmp(r->method, METIQ_DESKTOP_METHOD_worktrees_remove)) {
        const char *snapshot = app_string(result, "snapshotRef"), *error = app_string(result, "snapshotError");
        if (json_is_true(json_object_get(result, "removed"))) {
            gtk_editable_set_text(GTK_EDITABLE(p->restore), r->id);
            text = g_strdup_printf("Removed %s. %s%s", r->id, error ? "Snapshot failed: " : snapshot ? "Snapshot: " : "No snapshot returned.", error ? error : snapshot ? snapshot : "");
        }
    } else if (!strcmp(r->method, METIQ_DESKTOP_METHOD_worktrees_gc)) {
        json_t *removed = json_object_get(result, "removed");
        if (json_is_array(removed)) {
            if (app_contains(removed, gtk_editable_get_text(GTK_EDITABLE(p->restore)))) gtk_editable_set_text(GTK_EDITABLE(p->restore), "");
            text = g_strdup_printf("Garbage collection removed %zu entries.", json_array_size(removed));
        }
    } else if (app_string(result, "id")) {
        text = g_strdup_printf("%s %s.", !strcmp(r->method, METIQ_DESKTOP_METHOD_worktrees_create) ? "Created" : "Restored", app_string(result, "id"));
    }
    gtk_label_set_text(GTK_LABEL(p->receipt), text ? text : "Invalid worktree operation receipt.");
    if (status == SURFACE_OK) load(p);
}

static void confirmed(AdwAlertDialog *dialog G_GNUC_UNUSED, const char *response, Request *r)
{
    g_autoptr(GtkWidget) root = g_weak_ref_get(&r->root);
    Page *p = current(r, root, FALSE);
    if (g_strcmp0(response, "confirm") || !p || !gtk_widget_get_mapped(p->root) || p->busy || !allowed(p, MANAGE)) return;
    p->busy = TRUE;
    gtk_label_set_text(GTK_LABEL(p->receipt), "Waiting for the daemon…");
    call(p, MANAGE, request(p, r->method, r->id, NULL, r->params), mutation_done);
}

static void admin_click(GtkButton *button, Page *p)
{
    if (p->busy || !allowed(p, MANAGE)) return;
    const char *method = g_object_get_data(G_OBJECT(button), "method"), *title, *accept, *id = NULL;
    gboolean destructive = FALSE;
    g_autoptr(json_t) params = NULL;
    g_autofree char *detail = NULL;
    if (!strcmp(method, METIQ_DESKTOP_METHOD_worktrees_create)) {
        g_autofree char *repo = g_strdup(gtk_editable_get_text(GTK_EDITABLE(p->repo)));
        if (!*g_strstrip(repo)) { notice(p, "Enter a repository path on the daemon."); return; }
        const char *name = gtk_editable_get_text(GTK_EDITABLE(p->name)), *base = gtk_editable_get_text(GTK_EDITABLE(p->base));
        params = json_pack("{s:s,s:s,s:s}", "repoRoot", repo, "name", name, "baseRef", base);
        title = "Create Worktree?"; accept = "_Create";
        detail = g_strdup_printf("Repository: %s\nName: %s\nBase: %s", repo, *name ? name : "Automatic", *base ? base : "HEAD");
    } else if (!strcmp(method, METIQ_DESKTOP_METHOD_worktrees_gc)) {
        title = "Garbage Collect Worktrees?"; accept = "_Garbage Collect"; destructive = TRUE;
        detail = g_strdup("Removed entries will no longer be available for restore."); params = json_object();
    } else {
        gboolean remove = !strcmp(method, METIQ_DESKTOP_METHOD_worktrees_remove);
        id = remove ? g_object_get_data(G_OBJECT(button), "id") : gtk_editable_get_text(GTK_EDITABLE(p->restore));
        if (!id || !*id) { notice(p, "Enter the removed worktree ID."); return; }
        params = json_pack("{s:s}", "id", id);
        title = remove ? "Remove Worktree?" : "Restore Worktree?"; accept = remove ? "_Remove" : "_Restore"; destructive = remove;
        detail = g_strdup_printf("%s%s", id, remove ? "\nUncommitted changes may prevent removal." : "");
    }
    g_autofree char *body = g_strdup_printf("%s\n%s", p->endpoint ? p->endpoint : "", detail);
    AdwAlertDialog *dialog = ADW_ALERT_DIALOG(adw_alert_dialog_new(title, body));
    Request *r = request(p, method, id, NULL, params);
    g_object_set_data_full(G_OBJECT(dialog), "request", r, (GDestroyNotify)request_free);
    adw_alert_dialog_add_responses(dialog, "cancel", "_Cancel", "confirm", accept, NULL);
    adw_alert_dialog_set_close_response(dialog, "cancel");
    if (destructive) adw_alert_dialog_set_response_appearance(dialog, "confirm", ADW_RESPONSE_DESTRUCTIVE);
    g_signal_connect(dialog, "response", G_CALLBACK(confirmed), r);
    adw_dialog_present(ADW_DIALOG(dialog), p->root);
}

static GtkWidget *admin_button(Page *p, const char *title, const char *method, const char *id)
{
    GtkWidget *button = gtk_button_new_with_label(title);
    g_object_set_data(G_OBJECT(button), "method", (gpointer)method);
    g_object_set_data_full(G_OBJECT(button), "id", g_strdup(id), g_free);
    g_signal_connect(button, "clicked", G_CALLBACK(admin_click), p);
    return button;
}

static void listed(SurfaceStatus status, const json_t *out, gpointer data)
{
    g_autoptr(Request) r = data;
    g_autoptr(GtkWidget) root = g_weak_ref_get(&r->root);
    Page *p = current(r, root, TRUE);
    if (!p) return;
    json_t *files = json_object_get(out, p->changes ? "files" : "worktrees");
    if (status != SURFACE_OK || !json_is_array(files) || (p->changes && g_strcmp0(app_string(out, "sessionKey"), p->session))) {
        notice(p, status == SURFACE_OK ? "Invalid listing." : problem(status)); return;
    }
    notice(p, json_array_size(files) ? "" : p->changes ? "No touched files reported." : "No managed worktrees.");
    size_t i; json_t *item;
    json_array_foreach(files, i, item) {
        const char *id = app_string(item, p->changes ? "path" : "id");
        if (!id || !*id) continue;
        const char *name = app_string(item, "name"), *branch = app_string(item, "branch"), *base = app_string(item, "baseRef");
        gboolean missing = p->changes && json_is_true(json_object_get(item, "missing"));
        g_autofree char *title = p->changes ? g_strdup_printf("%s%s", id, missing ? " (Unavailable)" : "") :
            g_strdup_printf("%s · %s · Base: %s", name ? name : id, branch ? branch : "", base ? base : "");
        GtkWidget *row = gtk_box_new(GTK_ORIENTATION_HORIZONTAL, 6);
        if (!missing && allowed(p, p->changes ? TOUCHED : REVIEW)) {
            GtkWidget *button = gtk_button_new();
            gtk_widget_set_name(button, p->changes ? "open-touched-file" : "open-worktree-review");
            gtk_button_set_child(GTK_BUTTON(button), gtk_label_new(title));
            gtk_label_set_wrap(GTK_LABEL(gtk_button_get_child(GTK_BUTTON(button))), TRUE);
            g_object_set_data_full(G_OBJECT(button), "id", g_strdup(id), g_free);
            g_signal_connect(button, "clicked", G_CALLBACK(select_row), p);
            gtk_box_append(GTK_BOX(row), button);
        } else gtk_box_append(GTK_BOX(row), label(title));
        if (!p->changes && allowed(p, MANAGE)) gtk_box_append(GTK_BOX(row), admin_button(p, "Remove…", METIQ_DESKTOP_METHOD_worktrees_remove, id));
        gtk_box_append(GTK_BOX(p->rows), row);
    }
}

static void load(Page *p)
{
    p->revision++;
    clear(p->rows); clear(p->pane);
    const char *feature = p->changes ? TOUCHED : LIST;
    if (!allowed(p, feature) || (p->changes && !p->session)) { notice(p, "Unavailable on this connection."); return; }
    notice(p, "Loading…");
    g_autoptr(json_t) params = p->changes ? json_pack("{s:s}", "sessionKey", p->session) : json_object();
    call(p, feature, request(p, p->changes ? METIQ_DESKTOP_METHOD_sessions_files_list : METIQ_DESKTOP_METHOD_worktrees_list,
        NULL, NULL, params), listed);
}

static void mapped(GtkWidget *widget G_GNUC_UNUSED, Page *p) { load(p); }
static void refresh(GtkButton *button G_GNUC_UNUSED, Page *p) { load(p); }

static void free_page(gpointer data)
{
    Page *p = data;
    g_free(p->session); g_free(p->endpoint); g_free(p);
}

static GtkWidget *entry_row(GtkWidget *group, const char *title)
{
    GtkWidget *row = adw_entry_row_new();
    adw_preferences_row_set_title(ADW_PREFERENCES_ROW(row), title);
    adw_preferences_group_add(ADW_PREFERENCES_GROUP(group), row);
    return row;
}

GtkWidget *review_page_new(gboolean changes)
{
    Page *p = g_new0(Page, 1);
    p->changes = changes;
    p->root = gtk_scrolled_window_new();
    gtk_scrolled_window_set_policy(GTK_SCROLLED_WINDOW(p->root), GTK_POLICY_NEVER, GTK_POLICY_AUTOMATIC);
    GtkWidget *box = gtk_box_new(GTK_ORIENTATION_VERTICAL, 8);
    gtk_widget_set_margin_start(box, 12); gtk_widget_set_margin_end(box, 12);
    gtk_widget_set_margin_top(box, 12); gtk_widget_set_margin_bottom(box, 12);
    gtk_scrolled_window_set_child(GTK_SCROLLED_WINDOW(p->root), box);
    if (changes) {
        gtk_box_append(GTK_BOX(box), label("Files Touched by This Session"));
        gtk_box_append(GTK_BOX(box), label("This list is not a Git diff."));
    } else {
        p->admin = adw_preferences_group_new();
        adw_preferences_group_set_title(ADW_PREFERENCES_GROUP(p->admin), "Worktree Administration");
        p->repo = entry_row(p->admin, "Repository Path on Daemon");
        p->name = entry_row(p->admin, "Name (Optional)");
        p->base = entry_row(p->admin, "Base Ref (Optional)");
        adw_preferences_group_add(ADW_PREFERENCES_GROUP(p->admin), admin_button(p, "Create…", METIQ_DESKTOP_METHOD_worktrees_create, NULL));
        p->restore = entry_row(p->admin, "Removed Worktree ID");
        adw_preferences_group_add(ADW_PREFERENCES_GROUP(p->admin), admin_button(p, "Restore…", METIQ_DESKTOP_METHOD_worktrees_restore, NULL));
        adw_preferences_group_add(ADW_PREFERENCES_GROUP(p->admin), admin_button(p, "Garbage Collect…", METIQ_DESKTOP_METHOD_worktrees_gc, NULL));
        gtk_widget_set_visible(p->admin, FALSE);
        gtk_box_append(GTK_BOX(box), p->admin);
    }
    p->refresh = gtk_button_new_with_label("Refresh");
    gtk_widget_set_halign(p->refresh, GTK_ALIGN_START);
    gtk_widget_set_sensitive(p->refresh, FALSE);
    g_signal_connect(p->refresh, "clicked", G_CALLBACK(refresh), p);
    gtk_box_append(GTK_BOX(box), p->refresh);
    p->notice = label(""); p->receipt = label("");
    p->rows = gtk_box_new(GTK_ORIENTATION_VERTICAL, 6); p->pane = worktree_review_pane();
    gtk_box_append(GTK_BOX(box), p->notice); gtk_box_append(GTK_BOX(box), p->receipt);
    gtk_box_append(GTK_BOX(box), p->rows); gtk_box_append(GTK_BOX(box), p->pane);
    g_object_set_data_full(G_OBJECT(p->root), "review-page", p, free_page);
    g_signal_connect(p->root, "map", G_CALLBACK(mapped), p);
    return p->root;
}

void review_page_bind(GtkWidget *root, AppController *controller, guint64 epoch, const char *session, const char *endpoint)
{
    Page *p = g_object_get_data(G_OBJECT(root), "review-page");
    AppFence fence = controller ? app_controller_fence(controller) : (AppFence){0};
    gboolean changed = p->controller != controller || p->epoch != epoch || g_strcmp0(p->session, session) ||
        p->fence.owner != fence.owner || p->fence.generation != fence.generation;
    p->fence = fence;
    if (!changed) return;
    p->controller = controller; p->epoch = epoch; p->binding++; p->busy = FALSE;
    g_free(p->session); p->session = g_strdup(session);
    g_free(p->endpoint); p->endpoint = g_strdup(endpoint);
    clear(p->rows); clear(p->pane); notice(p, "");
    gtk_label_set_text(GTK_LABEL(p->receipt), "");
    if (p->admin) {
        gtk_editable_set_text(GTK_EDITABLE(p->repo), ""); gtk_editable_set_text(GTK_EDITABLE(p->name), "");
        gtk_editable_set_text(GTK_EDITABLE(p->base), ""); gtk_editable_set_text(GTK_EDITABLE(p->restore), "");
        gtk_widget_set_visible(p->admin, allowed(p, MANAGE));
    }
    gtk_widget_set_sensitive(p->refresh, allowed(p, p->changes ? TOUCHED : LIST));
    if (gtk_widget_get_mapped(root)) load(p);
}
