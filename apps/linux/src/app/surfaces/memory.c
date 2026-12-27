#include "memory.h"

#define METHOD(name) METIQ_DESKTOP_METHOD_##name

static const char *const scopes[] = {"Any Scope", "agent", "user", "project", "local", "session", "team", NULL};
static const char *const types[] = {"Any Type", "fact", "preference", "decision", "constraint", "episode",
    "tool_lesson", "summary", "artifact_ref", "feedback", "reference", NULL};

typedef struct {
    GtkWidget *root, *notice, *health, *status_box, *browse, *search, *results, *detail, *editor, *add;
    GtkWidget *history, *version_rows, *detail_actions, *more_versions, *truncation, *empty, *empty_detail, *spinner, *record_split, *views;
    GtkWidget *graph_canvas, *graph_scroll, *graph_empty, *graph_legend, *graph_node_detail;
    guint graph_selected;
    double graph_zoom, graph_pan_x, graph_pan_y;
    GtkWidget *scope, *type, *tag, *query, *draft, *subject, *next;
    GtkWidget *session_expander, *session_box, *sessions, *intents, *intent, *trigger, *reminder, *arm, *cancel;
    AppController *controller;
    AppFence fence;
    guint epoch;
    gboolean busy, recent, pending, truncated, graph_pending, graph_truncated;
    GtkWidget *graph_box, *graph_scope, *graph_type, *graph_tag, *graph_rows, *graph_evidence;
    GtkWidget *evidence_rows, *evidence_more, *link_source, *link_target, *link_type;
    json_t *graph_query, *graph_nodes, *graph_edges, *evidence_edge;
    GHashTable *graph_index, *edge_ids;
    char *graph_cursor, *evidence_cursor;
    guint revision;
    GHashTable *seen, *versions;
    char *lineage, *history_cursor;

    GCancellable *reads;
    AdwDialog *confirmation;
    json_t *selectors, *targets, *opened;
    char *cursor, *expected;
} Page;

typedef struct {
    GWeakRef root;
    guint epoch, revision;
    const char *method;
    json_t *target;
} Request;

static gboolean allows(AppController *c, const char *method)
{
    return c && app_controller_state(c) == APP_READY && app_controller_allows(c, method);
}

gboolean memory_page_available(AppController *c)
{
    return allows(c, METHOD(memory_list)) || allows(c, METHOD(memory_search)) || allows(c, METHOD(memory_status)) ||
        allows(c, METHOD(memory_put)) || (allows(c, METHOD(sessions_list)) &&
        (allows(c, METHOD(memory_intents_arm)) || allows(c, METHOD(memory_intents_cancel))));
}

static GtkWidget *label(const char *text)
{
    GtkWidget *w = gtk_label_new(text);
    gtk_label_set_wrap(GTK_LABEL(w), TRUE);
    gtk_label_set_wrap_mode(GTK_LABEL(w), PANGO_WRAP_WORD_CHAR);
    gtk_label_set_xalign(GTK_LABEL(w), 0);
    gtk_label_set_selectable(GTK_LABEL(w), TRUE);
    return w;
}

static GtkWidget *box(GtkWidget *parent)
{
    GtkWidget *w = gtk_box_new(GTK_ORIENTATION_VERTICAL, 8);
    gtk_box_append(GTK_BOX(parent), w);
    return w;
}

static GtkWidget *scroller(GtkWidget *child, GtkPolicyType horizontal)
{
    GtkWidget *w = gtk_scrolled_window_new();
    gtk_widget_set_vexpand(w, TRUE);
    gtk_scrolled_window_set_policy(GTK_SCROLLED_WINDOW(w), horizontal, GTK_POLICY_AUTOMATIC);
    gtk_scrolled_window_set_child(GTK_SCROLLED_WINDOW(w), child);
    return w;
}

static GtkWidget *placeholder(const char *title, const char *icon, const char *description)
{
    GtkWidget *w = adw_status_page_new();
    adw_status_page_set_title(ADW_STATUS_PAGE(w), title);
    adw_status_page_set_icon_name(ADW_STATUS_PAGE(w), icon);
    adw_status_page_set_description(ADW_STATUS_PAGE(w), description);
    gtk_widget_add_css_class(w, "compact");
    gtk_widget_set_vexpand(w, TRUE);
    return w;
}

static GtkWidget *boxed_rows(GtkWidget *parent)
{
    GtkWidget *rows = gtk_list_box_new();
    gtk_list_box_set_selection_mode(GTK_LIST_BOX(rows), GTK_SELECTION_NONE);
    gtk_widget_add_css_class(rows, "boxed-list");
    gtk_box_append(GTK_BOX(parent), rows);
    return rows;
}

static GtkWidget *row_button(GtkWidget *rows, const char *title, GCallback callback, Page *p)
{
    GtkWidget *row = gtk_list_box_row_new(), *w = gtk_button_new_with_label(title);
    gtk_list_box_row_set_activatable(GTK_LIST_BOX_ROW(row), FALSE);
    gtk_widget_set_focusable(row, FALSE);
    gtk_widget_add_css_class(w, "flat");
    gtk_widget_set_halign(w, GTK_ALIGN_FILL);
    gtk_label_set_xalign(GTK_LABEL(gtk_button_get_child(GTK_BUTTON(w))), 0);
    gtk_label_set_ellipsize(GTK_LABEL(gtk_button_get_child(GTK_BUTTON(w))), PANGO_ELLIPSIZE_END);
    g_signal_connect(w, "clicked", callback, p);
    gtk_list_box_row_set_child(GTK_LIST_BOX_ROW(row), w);
    gtk_list_box_append(GTK_LIST_BOX(rows), row);
    return w;
}

static GtkWidget *toolbar(GtkWidget *parent)
{
    GtkWidget *row = gtk_box_new(GTK_ORIENTATION_HORIZONTAL, 8);
    gtk_box_append(GTK_BOX(parent), row);
    return row;
}

static void named(GtkWidget *parent, GtkWidget *field, const char *title)
{
    GtkWidget *caption = gtk_label_new_with_mnemonic(title);
    gtk_label_set_xalign(GTK_LABEL(caption), 0);
    gtk_label_set_mnemonic_widget(GTK_LABEL(caption), field);
    gtk_accessible_update_relation(GTK_ACCESSIBLE(field), GTK_ACCESSIBLE_RELATION_LABELLED_BY, caption, NULL, -1);
    gtk_box_append(GTK_BOX(parent), caption);
    gtk_box_append(GTK_BOX(parent), field);
}

static GtkWidget *entry(GtkWidget *parent, const char *title)
{
    GtkWidget *w = gtk_entry_new();
    named(parent, w, title);
    return w;
}

static GtkWidget *button(GtkWidget *parent, const char *title, GCallback callback, Page *p)
{
    GtkWidget *w = gtk_button_new_with_mnemonic(title);
    gtk_widget_set_halign(w, GTK_ALIGN_START);
    g_signal_connect(w, "clicked", callback, p);
    gtk_box_append(GTK_BOX(parent), w);
    return w;
}

static void clear(GtkWidget *parent)
{
    for (GtkWidget *child; (child = gtk_widget_get_first_child(parent));)
        gtk_box_remove(GTK_BOX(parent), child);
}

static void set_notice(Page *p, const char *message)
{
    gtk_label_set_text(GTK_LABEL(p->notice), message);
    gtk_widget_set_visible(p->notice, message && *message);
}

static void working(Page *p, gboolean active)
{
    gtk_spinner_set_spinning(GTK_SPINNER(p->spinner), active);
    gtk_widget_set_visible(p->spinner, active);
}
static void reset_entry(GtkWidget *entry) { gtk_editable_set_text(GTK_EDITABLE(entry), ""); }
static char *input(GtkWidget *entry) { return g_strstrip(g_strdup(gtk_editable_get_text(GTK_EDITABLE(entry)))); }
static GtkTextBuffer *draft_buffer(Page *p) { return gtk_text_view_get_buffer(GTK_TEXT_VIEW(p->draft)); }

static void close_editor(Page *p)
{
    gtk_widget_set_visible(p->editor, FALSE);
    gtk_text_buffer_set_text(draft_buffer(p), "", -1);
    reset_entry(p->subject);
    g_clear_pointer(&p->expected, g_free);
    gtk_widget_set_visible(p->empty_detail, !p->opened);
}

static void clear_text(Page *p)
{
    g_clear_pointer(&p->opened, json_decref);
    close_editor(p);
    clear(p->detail);
    p->detail_actions = NULL;
}

static void clear_history(Page *p)
{
    clear(p->history);
    g_hash_table_remove_all(p->versions);
    g_clear_pointer(&p->history_cursor, g_free);
    gtk_widget_set_visible(p->more_versions, FALSE);
}

static void clear_detail(Page *p)
{
    clear_text(p); clear_history(p);
    g_clear_pointer(&p->lineage, g_free);
}

static void clear_list(Page *p)
{
    gtk_list_box_remove_all(GTK_LIST_BOX(p->results));
    gtk_widget_set_visible(p->empty, TRUE);
    g_hash_table_remove_all(p->seen);
    g_clear_pointer(&p->cursor, g_free);
    p->truncated = FALSE;
    gtk_label_set_text(GTK_LABEL(p->truncation), "");
    gtk_widget_set_visible(p->next, FALSE);
}

static void clear_results(Page *p)
{
    clear_detail(p);
    clear_list(p);
    g_clear_pointer(&p->selectors, json_decref);
}

static void clear_sessions(Page *p)
{
    gtk_drop_down_set_model(GTK_DROP_DOWN(p->sessions), NULL);
    g_clear_pointer(&p->targets, json_decref);
}

static const json_t *selected_session(Page *p)
{
    return json_array_get(p->targets, gtk_drop_down_get_selected(GTK_DROP_DOWN(p->sessions)));
}

static Request *request_new(Page *p, const char *method, json_t *target)
{
    Request *r = g_new0(Request, 1);
    g_weak_ref_init(&r->root, p->root);
    r->epoch = p->epoch; r->revision = p->revision;
    r->method = method;
    r->target = json_incref(target);
    return r;
}

static void request_free(Request *r)
{
    g_weak_ref_clear(&r->root);
    json_decref(r->target);
    g_free(r);
}
G_DEFINE_AUTOPTR_CLEANUP_FUNC(Request, request_free)

static void reply(SurfaceStatus, const json_t *, gpointer);

static void call(Page *p, const char *method, json_t *params, json_t *target)
{
    if (p->busy || !allows(p->controller, method)) return;
    p->busy = TRUE;
    gtk_widget_set_sensitive(p->root, FALSE);
    set_notice(p, "");
    working(p, TRUE);
    app_surface_call_advertised(p->controller, method, params, p->reads, reply, request_new(p, method, target));
}

static void edit(Page *p, const char *id, const char *text)
{
    close_editor(p);
    adw_navigation_split_view_set_show_content(ADW_NAVIGATION_SPLIT_VIEW(p->record_split), TRUE);
    p->expected = g_strdup(id);
    gtk_widget_set_visible(gtk_widget_get_parent(p->subject), !id);
    gtk_text_buffer_set_text(draft_buffer(p), text, -1);
    gtk_widget_set_visible(p->editor, TRUE);
    gtk_widget_set_visible(p->empty_detail, FALSE);
    gtk_widget_grab_focus(p->draft);
}

static void edit_clicked(GtkButton *w, Page *p)
{
    json_t *record = g_object_get_data(G_OBJECT(w), "record");
    edit(p, app_string(json_object_get(record, "reference"), "id"), app_string(record, "text"));
}

static void add_clicked(GtkButton *unused G_GNUC_UNUSED, Page *p) { clear_detail(p); edit(p, NULL, ""); }
static void cancel_edit(GtkButton *unused G_GNUC_UNUSED, Page *p) { close_editor(p); }

static void save_clicked(GtkButton *unused G_GNUC_UNUSED, Page *p)
{
    GtkTextIter first, last;
    gtk_text_buffer_get_bounds(draft_buffer(p), &first, &last);
    g_autofree char *text = gtk_text_buffer_get_text(draft_buffer(p), &first, &last, FALSE);
    if (!*g_strstrip(text)) { set_notice(p, "Enter memory text."); return; }
    g_autoptr(json_t) params = json_pack("{s:s}", "text", text);
    g_autofree char *subject = input(p->subject);
    if (p->expected) json_object_set_new(params, "id", json_string(p->expected));
    else if (*subject) json_object_set_new(params, "subject", json_string(subject));
    call(p, METHOD(memory_put), params, NULL);
}

static void read_history(Page *p, const char *kind, const char *id, const char *cursor)
{
    g_autoptr(json_t) params = json_pack("{s:{s:s,s:s},s:b,s:i}", "root", "kind", kind,
                                        "id", id, "history", TRUE, "limit", 30);
    if (cursor) json_object_set_new(params, "cursor", json_string(cursor));
    else clear_history(p);
    call(p, METHOD(memory_graph_get), params, params);
}

static void read_head(Page *p, json_t *selected)
{
    if (!p->lineage) return;
    clear_text(p);
    g_autoptr(json_t) params = json_pack("{s:{s:s,s:s},s:i}", "root", "kind", "lineage", "id", p->lineage, "limit", 1);
    call(p, METHOD(memory_graph_get), params, selected);
}

static void open_record(GtkWidget *w, Page *p)
{
    json_t *row = g_object_get_data(G_OBJECT(w), "memory-row");
    const char *id = app_string(json_object_get(row, "reference"), "id");
    if (!id) return;
    gtk_stack_set_visible_child_name(GTK_STACK(p->views), "records");
    adw_navigation_split_view_set_show_content(ADW_NAVIGATION_SPLIT_VIEW(p->record_split), TRUE);
    clear_detail(p);
    read_history(p, "record", id, NULL);
}

static void activate_record(GtkListBox *list G_GNUC_UNUSED, GtkListBoxRow *row, Page *p)
{
    if (memory_page_available(p->controller)) open_record(GTK_WIDGET(row), p);
}

static void version_clicked(GtkButton *w, Page *p)
{
    read_head(p, g_object_get_data(G_OBJECT(w), "version"));
}

static void more_versions(GtkButton *unused G_GNUC_UNUSED, Page *p)
{
    if (p->lineage && p->history_cursor) read_history(p, "lineage", p->lineage, p->history_cursor);
}

static gboolean memory_readable(Page *p)
{
    return allows(p->controller, METHOD(memory_get)) && allows(p->controller, METHOD(memory_graph_get));
}

static void display_history(Page *p, const json_t *payload, const json_t *request)
{
    gboolean more = json_object_get(request, "cursor") != NULL;
    if (!more) {
        GtkWidget *heading = label("Version History");
        gtk_widget_add_css_class(heading, "heading");
        gtk_box_append(GTK_BOX(p->history), heading);
        p->version_rows = boxed_rows(p->history);
        row_button(p->version_rows, "Open Current Version", G_CALLBACK(version_clicked), p);
    }
    json_t *rows = json_object_get(payload, "nodes"), *node;
    size_t i;
    json_array_foreach(rows, i, node) {
        json_t *record = json_object_get(node, "record");
        const char *id = app_string(record, "id"), *lineage = app_string(record, "lineageId");
        if (!id || !lineage || g_strcmp0(id, app_string(json_object_get(record, "reference"), "id"))) continue;
        if (!p->lineage) p->lineage = g_strdup(lineage);
        if (g_strcmp0(p->lineage, lineage) || !g_hash_table_add(p->versions, g_strdup(id))) continue;
        const char *subject = app_string(record, "subject");
        g_autofree char *title = g_strdup_printf("%s (%s)", subject && *subject ? subject : "Version", id);
        GtkWidget *w = row_button(p->version_rows, title, G_CALLBACK(version_clicked), p);
        g_object_set_data_full(G_OBJECT(w), "version", json_incref(record), (GDestroyNotify)json_decref);
    }
    g_free(p->history_cursor);
    p->history_cursor = g_strdup(app_string(payload, "nextCursor"));
    gtk_widget_set_visible(p->more_versions, p->history_cursor != NULL);
    if (!more && json_is_true(json_object_get(payload, "truncated")))
        gtk_box_append(GTK_BOX(p->history), label("Version history is truncated."));
    if (!more && !g_strcmp0(app_string(json_object_get(request, "root"), "kind"), "record")) {
        if (p->lineage) read_head(p, NULL);
        else set_notice(p, "Record unavailable.");
    }
}

static void pin_clicked(GtkButton *w, Page *p)
{
    json_t *params = g_object_get_data(G_OBJECT(w), "pin-request");
    call(p, METHOD(memory_put), params, params);
}

static void set_pin(GtkWidget *w, const char *id, const char *text, gboolean pinned)
{
    gtk_button_set_label(GTK_BUTTON(w), pinned ? "_Unpin" : "_Pin");
    g_object_set_data_full(G_OBJECT(w), "pin-request",
        json_pack("{s:s,s:s,s:b}", "id", id, "text", text, "pinned", !pinned), (GDestroyNotify)json_decref);
}

#include "memory-graph.inc"

static void display_records(Page *p, const json_t *payload, gboolean search)
{
    json_t *rows = json_object_get(payload, search ? "results" : "records");
    if (!json_is_array(rows)) { set_notice(p, "Invalid memory list response."); return; }
    size_t i;
    json_t *row;
    json_array_foreach(rows, i, row) {
        const char *id = app_string(row, search ? "memory_id" : "id");
        if (!id || !*id || g_hash_table_contains(p->seen, id)) continue;
        g_autoptr(json_t) reference = search ? json_pack("{s:s,s:s}", "providerId", "metiq", "id", id) :
            json_incref(json_object_get(row, "reference"));
        if (g_strcmp0(app_string(reference, "id"), id)) continue;
        g_hash_table_add(p->seen, g_strdup(id));
        const char *name = app_string(row, search ? "topic" : "subject");
        if (!name || !*name) name = id;
        GtkWidget *item = adw_action_row_new();
        adw_preferences_row_set_use_markup(ADW_PREFERENCES_ROW(item), FALSE);
        adw_preferences_row_set_title(ADW_PREFERENCES_ROW(item), name);
        gtk_list_box_append(GTK_LIST_BOX(p->results), item);
        g_autoptr(GString) metadata = g_string_new(NULL);
        const char *scope = app_string(row, "scope"), *type = app_string(row, "type");
        if (scope) g_string_append(metadata, scope);
        if (type) g_string_append_printf(metadata, "%s%s", metadata->len ? " · " : "", type);
        size_t j;
        json_t *tag;
        json_array_foreach(json_object_get(row, "tags"), j, tag) {
            if (json_is_string(tag)) g_string_append_printf(metadata, "%s%s", metadata->len ? " · " : "", json_string_value(tag));
        }
        const char *summary = app_string(row, search ? "text" : "summary");
        if (summary && *summary) g_string_append_printf(metadata, "%s%s", metadata->len ? "\n" : "", summary);
        adw_action_row_set_subtitle(ADW_ACTION_ROW(item), metadata->str);
        adw_action_row_set_subtitle_lines(ADW_ACTION_ROW(item), 3);
        gboolean readable = memory_readable(p);
        gtk_list_box_row_set_activatable(GTK_LIST_BOX_ROW(item), readable);
        if (readable) {
            adw_action_row_add_suffix(ADW_ACTION_ROW(item), gtk_image_new_from_icon_name("go-next-symbolic"));
            g_object_set_data_full(G_OBJECT(item), "memory-row",
                json_pack("{s:o,s:s}", "reference", g_steal_pointer(&reference), "name", name), (GDestroyNotify)json_decref);
        }
    }
    g_free(p->cursor);
    p->cursor = search ? NULL : g_strdup(app_string(payload, "nextCursor"));
    gtk_widget_set_visible(p->next, p->cursor && *p->cursor);
    gtk_widget_set_visible(p->empty, !g_hash_table_size(p->seen));
    p->truncated |= json_is_true(json_object_get(payload, "truncated"));
    if (p->truncated) gtk_label_set_text(GTK_LABEL(p->truncation), "Results are truncated. Narrow the filters.");
}

static void load_page(Page *p, json_t *selectors, const char *cursor)
{
    g_autoptr(json_t) params = json_copy(selectors);
    json_object_set_new(params, "order", json_string("recent"));
    json_object_set_new(params, "limit", json_integer(30));
    if (cursor) json_object_set_new(params, "cursor", json_string(cursor));
    else clear_list(p);
    json_incref(selectors);
    g_clear_pointer(&p->selectors, json_decref);
    p->selectors = selectors;
    p->recent = TRUE;
    call(p, METHOD(memory_list), params, params);
}

static void refresh_recent(Page *p)
{
    if (!p->pending || p->busy || !allows(p->controller, METHOD(memory_list))) return;
    p->pending = FALSE;
    g_autoptr(json_t) blank = p->selectors ? NULL : json_object();
    load_page(p, p->selectors ? p->selectors : blank, NULL);
}

void memory_page_invalidate(GtkWidget *root)
{
    Page *p = g_object_get_data(G_OBJECT(root), "memory-page");
    if (!p->controller) return;
    p->revision++;
    if (p->graph_query) {
        reset_graph(p);
        p->graph_pending = TRUE;
        graph_refresh(p);
    }
    if (!p->recent || !allows(p->controller, METHOD(memory_list))) return;
    p->pending = TRUE;
    g_clear_pointer(&p->cursor, g_free);
    gtk_widget_set_visible(p->next, FALSE);
    refresh_recent(p);
}

static void browse_clicked(GtkButton *unused G_GNUC_UNUSED, Page *p)
{
    guint scope = gtk_drop_down_get_selected(GTK_DROP_DOWN(p->scope)), type = gtk_drop_down_get_selected(GTK_DROP_DOWN(p->type));
    g_autofree char *tag = input(p->tag);
    g_autoptr(json_t) params = json_pack("{s:i}", "limit", 30);
    if (scope > 0 && scope < G_N_ELEMENTS(scopes) - 1) json_object_set_new(params, "scopes", json_pack("[s]", scopes[scope]));
    if (type > 0 && type < G_N_ELEMENTS(types) - 1) json_object_set_new(params, "types", json_pack("[s]", types[type]));
    if (*tag) json_object_set_new(params, "tags", json_pack("[s]", tag));
    load_page(p, params, NULL);
}

static void next_clicked(GtkButton *unused G_GNUC_UNUSED, Page *p)
{
    if (p->cursor && p->selectors) load_page(p, p->selectors, p->cursor);
}

static void search_clicked(GtkButton *unused G_GNUC_UNUSED, Page *p)
{
    g_autofree char *query = input(p->query);
    if (!*query) { set_notice(p, "Enter a search query."); return; }
    clear_results(p); p->recent = p->pending = FALSE;
    g_autoptr(json_t) params = json_pack("{s:s,s:i}", "query", query, "limit", 30);
    call(p, METHOD(memory_search), params, NULL);
}

static void refresh_status(GtkButton *unused G_GNUC_UNUSED, Page *p)
{
    g_autoptr(json_t) params = json_object();
    call(p, METHOD(memory_status), params, NULL);
}

static void load_sessions(GtkButton *unused G_GNUC_UNUSED, Page *p)
{
    clear_sessions(p);
    g_autoptr(json_t) params = json_pack("{s:i}", "limit", 100);
    call(p, METHOD(sessions_list), params, NULL);
}

static json_t *session_params(const json_t *row)
{
    const char *agent = app_string(row, "agentId"), *key = app_string(row, "key"), *id = app_string(row, "sessionId");
    if (!agent || !*agent || !key || !*key || !id || !*id) return NULL;
    return json_pack("{s:s,s:s,s:s}", "agentId", agent, "sessionKey", key, "sessionId", id);
}

static void display_sessions(Page *p, const json_t *payload)
{
    json_t *rows = json_object_get(payload, "sessions");
    if (!json_is_array(rows)) { set_notice(p, "Invalid session list response."); return; }
    p->targets = json_array();
    g_autoptr(GtkStringList) names = gtk_string_list_new(NULL);
    gtk_string_list_append(names, "Select a Session");
    json_array_append_new(p->targets, json_null());
    size_t i;
    json_t *row;
    json_array_foreach(rows, i, row) {
        g_autoptr(json_t) params = session_params(row);
        if (!params) continue;
        const char *key = app_string(row, "key"), *name = app_string(row, "displayName");
        g_autofree char *title = g_strdup_printf("%s (%s, %s)", name ? name : key, key, app_string(row, "sessionId"));
        gtk_string_list_append(names, title);
        json_array_append(p->targets, row);
    }
    gtk_drop_down_set_model(GTK_DROP_DOWN(p->sessions), G_LIST_MODEL(names));
    gtk_drop_down_set_selected(GTK_DROP_DOWN(p->sessions), 0);
    if (json_array_size(p->targets) == 1) set_notice(p, "No addressable sessions found.");
}

static void confirm_response(AdwAlertDialog *dialog, const char *response, gpointer data)
{
    Request *r = data;
    g_autoptr(GtkWidget) root = g_weak_ref_get(&r->root);
    Page *p = root ? g_object_get_data(G_OBJECT(root), "memory-page") : NULL;
    if (!p || p->confirmation != ADW_DIALOG(dialog)) return;
    p->confirmation = NULL;
    if (r->epoch != p->epoch || g_strcmp0(response, "forget") || r->target != p->opened) return;
    g_autoptr(json_t) params = json_pack("{s:s}", "id", app_string(r->target, "id"));
    const char *agent = app_string(r->target, "agentId");
    if (agent) json_object_set_new(params, "agentId", json_string(agent));
    const char *revision = app_string(r->target, "revision");
    if (revision) json_object_set_new(params, "expectedRevision", json_string(revision));
    call(p, METHOD(memory_record_forget), params, r->target);
}

static void confirmation_free(gpointer data, GClosure *unused G_GNUC_UNUSED) { request_free(data); }

static void forget_clicked(GtkButton *unused G_GNUC_UNUSED, Page *p)
{
    if (!p->opened || p->confirmation || !allows(p->controller, METHOD(memory_record_forget))) return;
    g_autofree char *body = g_strdup_printf(
        "Forget the record %s (%s)? Forgetting the current version removes the entire lineage. This cannot be undone.",
        app_string(p->opened, "name"), app_string(p->opened, "id"));
    AdwAlertDialog *dialog = ADW_ALERT_DIALOG(adw_alert_dialog_new("Forget Memory Record?", body));
    p->confirmation = ADW_DIALOG(dialog);
    adw_alert_dialog_add_responses(dialog, "cancel", "Cancel", "forget", "Forget Record", NULL);
    adw_alert_dialog_set_default_response(dialog, "cancel");
    adw_alert_dialog_set_close_response(dialog, "cancel");
    adw_alert_dialog_set_response_appearance(dialog, "forget", ADW_RESPONSE_DESTRUCTIVE);
    g_signal_connect_data(dialog, "response", G_CALLBACK(confirm_response), request_new(p, METHOD(memory_record_forget), p->opened), confirmation_free, 0);
    adw_dialog_present(p->confirmation, p->root);
}

static void intent_clicked(GtkButton *w, Page *p)
{
    g_autoptr(json_t) params = session_params(selected_session(p));
    g_autofree char *id = input(p->intent), *trigger = input(p->trigger), *reminder = input(p->reminder);
    gboolean arm = GTK_WIDGET(w) == p->arm;
    if (!params || !*id || (arm && (!*trigger || !*reminder))) { set_notice(p, "Select a session and fill in the intent fields."); return; }
    json_object_set_new(params, "id", json_string(id));
    if (arm) {
        json_object_set_new(params, "trigger", json_string(trigger));
        json_object_set_new(params, "reminder", json_string(reminder));
    }
    call(p, arm ? METHOD(memory_intents_arm) : METHOD(memory_intents_cancel), params, json_object_get(params, "id"));
}

static void handle_reply(SurfaceStatus status, const json_t *payload, gpointer data)
{
    g_autoptr(Request) r = data;
    g_autoptr(GtkWidget) root = g_weak_ref_get(&r->root);
    Page *p = root ? g_object_get_data(G_OBJECT(root), "memory-page") : NULL;
    if (!p || p->epoch != r->epoch) return;
    p->busy = FALSE;
    working(p, FALSE);
    gtk_widget_set_sensitive(p->root, TRUE);
    if ((!strcmp(r->method, METHOD(memory_graph_get)) && p->graph_query && r->target &&
         json_object_get(r->target, "limit") && !json_is_true(json_object_get(r->target, "history"))) ||
        !strcmp(r->method, METHOD(memory_graph_link_evidence)) ||
        !strcmp(r->method, METHOD(memory_link_put)) || !strcmp(r->method, METHOD(memory_link_remove))) {
        graph_reply(p, r, status, payload);
        return;
    }
    if (status == SURFACE_CURSOR_STALE && !strcmp(r->method, METHOD(memory_list)) && json_object_get(r->target, "cursor")) {
        p->pending = TRUE;
        return;
    }
    if (status == SURFACE_CURSOR_STALE && !strcmp(r->method, METHOD(memory_graph_get)) &&
        json_is_true(json_object_get(r->target, "history")) && json_object_get(r->target, "cursor")) {
        json_t *root_ref = json_object_get(r->target, "root");
        read_history(p, app_string(root_ref, "kind"), app_string(root_ref, "id"), NULL);
        return;
    }
    if (status != SURFACE_OK) {
        set_notice(p, status == SURFACE_DENIED ? "The daemon denied access." : "The daemon did not confirm the request.");
        return;
    }
    set_notice(p, "");
    if (!strcmp(r->method, METHOD(memory_list)) || !strcmp(r->method, METHOD(memory_search))) {
        if (strcmp(r->method, METHOD(memory_list)) || p->revision == r->revision)
            display_records(p, payload, !strcmp(r->method, METHOD(memory_search)));
    } else if (!strcmp(r->method, METHOD(memory_graph_get))) {
        if (json_is_true(json_object_get(r->target, "history"))) {
            display_history(p, payload, r->target);
            return;
        }
        json_t *nodes = json_object_get(payload, "nodes"), *node;
        json_t *head = NULL;
        size_t i;
        json_array_foreach(nodes, i, node) {
            if (!g_strcmp0(app_string(node, "kind"), "lineage") && !g_strcmp0(app_string(node, "id"), p->lineage)) {
                head = json_object_get(node, "record"); break;
            }
        }
        gboolean historical = r->target && (!head || g_strcmp0(app_string(r->target, "id"), app_string(head, "id")));
        json_t *row = historical ? r->target : head;
        json_t *reference = json_object_get(row, "reference");
        if (!reference || !app_string(reference, "id")) { set_notice(p, "Current record unavailable."); return; }
        g_autoptr(json_t) params = json_pack("{s:O}", "reference", reference);
        if (historical) json_object_set_new(params, "history", json_true());
        g_autoptr(json_t) target = json_copy(row);
        json_object_set_new(target, "historical", json_boolean(historical));
        call(p, METHOD(memory_get), params, target);
    } else if (!strcmp(r->method, METHOD(memory_get))) {
        const char *id = app_string(json_object_get(r->target, "reference"), "id"), *text = app_string(payload, "text");
        json_t *reference = json_object_get(payload, "reference");
        if (g_strcmp0(app_string(payload, "status"), "ok") ||
            g_strcmp0(id, app_string(reference, "id")) || !text) {
            set_notice(p, "The current record is unavailable. Browse or search again."); return;
        }
        const char *name = app_string(r->target, "subject");
        if (!name || !*name) name = id;
        gboolean historical = json_is_true(json_object_get(r->target, "historical"));
        p->opened = json_pack("{s:s,s:s}", "id", id, "name", name);
        gtk_widget_set_visible(p->empty_detail, FALSE);
        const char *agent = app_string(payload, "agentId");
        if (agent) json_object_set_new(p->opened, "agentId", json_string(agent));
        const char *revision = app_string(reference, "revision");
        if (revision) json_object_set_new(p->opened, "revision", json_string(revision));
        GtkWidget *title = label(name);
        gtk_widget_add_css_class(title, "title-2");
        gtk_box_append(GTK_BOX(p->detail), title);
        GtkWidget *version_label = label(historical ? "Historical Version" : "Current Record");
        gtk_widget_add_css_class(version_label, "dim-label");
        gtk_box_append(GTK_BOX(p->detail), version_label);
        gtk_box_append(GTK_BOX(p->detail), label(text));
        p->detail_actions = toolbar(p->detail);
        if (allows(p->controller, METHOD(memory_record_forget)))
            button(p->detail_actions, "_Forget Record…", G_CALLBACK(forget_clicked), p);
        if (json_is_true(json_object_get(payload, "truncated")) || json_object_get(payload, "nextFrom"))
            gtk_box_append(GTK_BOX(p->detail), label("Text is truncated; editing is unavailable."));
        else if (!historical && allows(p->controller, METHOD(memory_put))) {
            json_t *pinned = json_object_get(r->target, "pinned");
            if (json_is_boolean(pinned)) {
                GtkWidget *w = button(p->detail_actions, "_Pin", G_CALLBACK(pin_clicked), p);
                g_object_set_data(G_OBJECT(w), "memory-pin", GINT_TO_POINTER(1));
                set_pin(w, id, text, json_is_true(pinned));
            }
            GtkWidget *edit_button = button(p->detail_actions, "_Edit Text", G_CALLBACK(edit_clicked), p);
            g_object_set_data_full(G_OBJECT(edit_button), "record", json_incref((json_t *)payload), (GDestroyNotify)json_decref);
        }
    } else if (!strcmp(r->method, METHOD(memory_status))) {
        const char *state = app_string(payload, "status"), *authority = app_string(payload, "authority");
        g_autofree char *health = g_strdup_printf("Memory status: %s%s%s", state ? state : "unknown", authority ? " · " : "", authority ? authority : "");
        gtk_label_set_text(GTK_LABEL(p->health), health);
    } else if (!strcmp(r->method, METHOD(memory_put))) {
        if (r->target) {
            json_t *record = json_object_get(payload, "record");
            json_t *pinned = json_object_get(r->target, "pinned");
            const char *id = app_string(r->target, "id"), *text = app_string(r->target, "text");
            if (!g_strcmp0(app_string(record, "id"), id) && json_object_get(record, "pinned") == pinned &&
                !json_object_get(payload, "previousId")) {
                if (p->detail_actions) {
                    for (GtkWidget *w = gtk_widget_get_first_child(p->detail_actions); w; w = gtk_widget_get_next_sibling(w))
                        if (g_object_get_data(G_OBJECT(w), "memory-pin")) set_pin(w, id, text, json_is_true(pinned));
                }
            } else set_notice(p, "Pin change was not confirmed. Reopen the record before trying again.");
        } else if (app_string(json_object_get(payload, "record"), "id")) {
            clear_results(p);
            set_notice(p, "Memory saved. Browse or search to see the current record.");
        } else set_notice(p, "Save was not confirmed. Check the record before trying again.");
    } else if (!strcmp(r->method, METHOD(sessions_list))) {
        display_sessions(p, payload);
    } else if (!strcmp(r->method, METHOD(memory_record_forget))) {
        json_t *forgot = json_object_get(payload, "lineageForgotten");
        if (!g_strcmp0(app_string(payload, "id"), app_string(r->target, "id")) && json_is_boolean(forgot)) {
            clear_results(p);
            set_notice(p, json_is_true(forgot) ? "Memory lineage forgotten." : "Memory version forgotten.");
        } else set_notice(p, "Forget was not confirmed. Check the record before trying again.");
    } else {
        const char *id = app_string(payload, "id"), *state = app_string(payload, "status");
        if (id && state && !g_strcmp0(json_string_value(r->target), id)) {
            g_autofree char *message = g_strdup_printf("Standing intent %s: %s", id, state);
            reset_entry(p->trigger); reset_entry(p->reminder);
            set_notice(p, message);
        } else set_notice(p, "The daemon did not confirm the intent change.");
    }
}

static void reply(SurfaceStatus status, const json_t *payload, gpointer data)
{
    Request *r = data;
    g_autoptr(GtkWidget) root = g_weak_ref_get(&r->root);
    handle_reply(status, payload, data);
    Page *p = root ? g_object_get_data(G_OBJECT(root), "memory-page") : NULL;
    if (p) { refresh_recent(p); graph_refresh(p); }
}

static void page_free(gpointer data)
{
    Page *p = data;
    if (p->reads) g_cancellable_cancel(p->reads);
    g_clear_object(&p->reads);
    json_decref(p->opened);
    json_decref(p->targets);
    json_decref(p->selectors);
    g_free(p->cursor);
    g_free(p->expected);
    g_free(p->lineage); g_free(p->history_cursor);
    g_free(p->graph_cursor); g_free(p->evidence_cursor);
    json_decref(p->graph_query); json_decref(p->graph_nodes); json_decref(p->graph_edges); json_decref(p->evidence_edge);
    g_hash_table_unref(p->graph_index); g_hash_table_unref(p->edge_ids);
    g_hash_table_unref(p->seen); g_hash_table_unref(p->versions);
    g_free(p);
}

GtkWidget *memory_page(void)
{
    Page *p = g_new0(Page, 1);
    p->graph_nodes = json_array(); p->graph_edges = json_array();
    p->graph_index = g_hash_table_new_full(g_str_hash, g_str_equal, g_free, NULL);
    p->edge_ids = g_hash_table_new_full(g_str_hash, g_str_equal, g_free, NULL);
    p->seen = g_hash_table_new_full(g_str_hash, g_str_equal, g_free, NULL);
    p->versions = g_hash_table_new_full(g_str_hash, g_str_equal, g_free, NULL);
    p->root = gtk_box_new(GTK_ORIENTATION_VERTICAL, 12);
    g_object_set_data_full(G_OBJECT(p->root), "memory-page", p, page_free);
    GtkWidget *feedback = toolbar(p->root);
    p->spinner = gtk_spinner_new();
    gtk_accessible_update_property(GTK_ACCESSIBLE(p->spinner), GTK_ACCESSIBLE_PROPERTY_LABEL, "Loading memory", -1);
    gtk_box_append(GTK_BOX(feedback), p->spinner);
    working(p, FALSE);
    p->notice = label(NULL);
    gtk_box_append(GTK_BOX(feedback), p->notice);
    set_notice(p, "");
    p->views = gtk_stack_new();
    gtk_stack_set_hhomogeneous(GTK_STACK(p->views), FALSE);
    GtkWidget *switcher = gtk_stack_switcher_new();
    gtk_widget_set_halign(switcher, GTK_ALIGN_CENTER);
    gtk_stack_switcher_set_stack(GTK_STACK_SWITCHER(switcher), GTK_STACK(p->views));
    GtkWidget *header = adw_header_bar_new();
    adw_header_bar_set_show_start_title_buttons(ADW_HEADER_BAR(header), FALSE);
    adw_header_bar_set_show_end_title_buttons(ADW_HEADER_BAR(header), FALSE);
    adw_header_bar_set_title_widget(ADW_HEADER_BAR(header), switcher);
    gtk_box_append(GTK_BOX(p->root), header);
    gtk_box_append(GTK_BOX(p->root), p->views);
    gtk_widget_set_vexpand(p->views, TRUE);
    p->record_split = adw_navigation_split_view_new();
    adw_navigation_split_view_set_min_sidebar_width(ADW_NAVIGATION_SPLIT_VIEW(p->record_split), 240);
    GtkWidget *master = gtk_box_new(GTK_ORIENTATION_VERTICAL, 8), *inspector = gtk_box_new(GTK_ORIENTATION_VERTICAL, 12);
    gtk_widget_set_margin_end(master, 10);
    gtk_widget_set_margin_start(inspector, 12);
    adw_navigation_split_view_set_sidebar(ADW_NAVIGATION_SPLIT_VIEW(p->record_split), adw_navigation_page_new(master, "Records"));
    adw_navigation_split_view_set_content(ADW_NAVIGATION_SPLIT_VIEW(p->record_split), adw_navigation_page_new(scroller(inspector, GTK_POLICY_NEVER), "Record Details"));
    gtk_stack_add_titled(GTK_STACK(p->views), p->record_split, "records", "Records");
    p->status_box = box(inspector);
    p->health = label(NULL);
    gtk_box_append(GTK_BOX(p->status_box), p->health);
    button(p->status_box, "Refresh _Status", G_CALLBACK(refresh_status), p);
    p->search = toolbar(master);
    p->query = gtk_search_entry_new();
    gtk_search_entry_set_placeholder_text(GTK_SEARCH_ENTRY(p->query), "Search memories");
    gtk_accessible_update_property(GTK_ACCESSIBLE(p->query), GTK_ACCESSIBLE_PROPERTY_LABEL, "Search memories", -1);
    gtk_widget_set_hexpand(p->query, TRUE);
    gtk_box_append(GTK_BOX(p->search), p->query);
    g_signal_connect(p->query, "activate", G_CALLBACK(search_clicked), p);
    button(p->search, "_Search", G_CALLBACK(search_clicked), p);
    p->browse = box(master);
    GtkWidget *filters = gtk_expander_new("Browse Filters");
    gtk_box_append(GTK_BOX(p->browse), filters);
    GtkWidget *options = gtk_box_new(GTK_ORIENTATION_VERTICAL, 6);
    gtk_expander_set_child(GTK_EXPANDER(filters), options);
    p->scope = gtk_drop_down_new_from_strings(scopes);
    p->type = gtk_drop_down_new_from_strings(types);
    named(options, p->scope, "Sco_pe");
    named(options, p->type, "_Type");
    p->tag = entry(options, "Ta_g");
    button(options, "_Browse", G_CALLBACK(browse_clicked), p);
    p->next = button(p->browse, "_Next Page", G_CALLBACK(next_clicked), p);
    p->truncation = label("");
    gtk_box_append(GTK_BOX(master), p->truncation);
    GtkWidget *results = gtk_box_new(GTK_ORIENTATION_VERTICAL, 0);
    p->empty = placeholder("No Memories", "folder-symbolic", "Browse recent records or try a different search.");
    gtk_box_append(GTK_BOX(results), p->empty);
    p->results = gtk_list_box_new();
    gtk_widget_add_css_class(p->results, "boxed-list");
    g_signal_connect(p->results, "row-activated", G_CALLBACK(activate_record), p);
    gtk_box_append(GTK_BOX(results), p->results);
    gtk_box_append(GTK_BOX(master), scroller(results, GTK_POLICY_NEVER));
    p->empty_detail = placeholder("No Record Selected", "text-x-generic-symbolic", "Choose a memory to read its text and version history.");
    gtk_box_append(GTK_BOX(inspector), p->empty_detail);
    p->detail = box(inspector);
    p->history = box(inspector);
    p->more_versions = button(inspector, "More _Versions", G_CALLBACK(more_versions), p);
    graph_widgets(p);
    p->add = gtk_button_new_from_icon_name("list-add-symbolic");
    gtk_widget_set_tooltip_text(p->add, "Add memory");
    gtk_accessible_update_property(GTK_ACCESSIBLE(p->add), GTK_ACCESSIBLE_PROPERTY_LABEL, "Add memory", -1);
    g_signal_connect(p->add, "clicked", G_CALLBACK(add_clicked), p);
    adw_header_bar_pack_start(ADW_HEADER_BAR(header), p->add);
    p->editor = box(inspector);
    p->subject = entry(box(p->editor), "S_ubject");
    p->draft = gtk_text_view_new();
    gtk_text_view_set_wrap_mode(GTK_TEXT_VIEW(p->draft), GTK_WRAP_WORD_CHAR);
    gtk_text_view_set_accepts_tab(GTK_TEXT_VIEW(p->draft), FALSE);
    gtk_widget_set_size_request(p->draft, -1, 100);
    named(p->editor, p->draft, "Memory te_xt");
    button(p->editor, "Sa_ve Memory", G_CALLBACK(save_clicked), p);
    button(p->editor, "Cancel _Editing", G_CALLBACK(cancel_edit), p);
    p->session_expander = gtk_expander_new("Session Memory");
    gtk_box_append(GTK_BOX(inspector), p->session_expander);
    p->session_box = gtk_box_new(GTK_ORIENTATION_VERTICAL, 8);
    gtk_expander_set_child(GTK_EXPANDER(p->session_expander), p->session_box);
    button(p->session_box, "_Load Sessions", G_CALLBACK(load_sessions), p);
    p->sessions = gtk_drop_down_new(NULL, NULL);
    named(p->session_box, p->sessions, "Sess_ion");
    p->intents = box(p->session_box);
    gtk_box_append(GTK_BOX(p->intents), label("Standing intents for your Nostr DM session"));
    p->intent = entry(p->intents, "Intent I_D");
    p->trigger = entry(box(p->intents), "Tri_gger");
    p->reminder = entry(box(p->intents), "Re_minder");
    p->arm = button(p->intents, "A_rm Intent", G_CALLBACK(intent_clicked), p);
    p->cancel = button(p->intents, "_Cancel Intent", G_CALLBACK(intent_clicked), p);
    return p->root;
}

void memory_page_bind(GtkWidget *root, AppController *controller, gboolean active)
{
    Page *p = g_object_get_data(G_OBJECT(root), "memory-page");
    if (!active || !memory_page_available(controller)) controller = NULL;
    AppFence fence = controller ? app_controller_fence(controller) : (AppFence){0};
    if (p->controller == controller && p->fence.owner == fence.owner && p->fence.generation == fence.generation && p->epoch) return;
    p->controller = controller; p->fence = fence; p->epoch++; p->busy = FALSE;
    if (p->confirmation) {
        AdwDialog *dialog = p->confirmation;
        p->confirmation = NULL;
        adw_dialog_force_close(dialog);
    }
    if (p->reads) g_cancellable_cancel(p->reads);
    g_clear_object(&p->reads);
    clear_results(p); clear_sessions(p);
    reset_graph(p); g_clear_pointer(&p->graph_query, json_decref);
    p->graph_pending = FALSE;
    gtk_drop_down_set_selected(GTK_DROP_DOWN(p->graph_type), 0);
    gtk_drop_down_set_selected(GTK_DROP_DOWN(p->graph_scope), 0);
    reset_entry(p->graph_tag);
    reset_entry(p->query); reset_entry(p->tag); reset_entry(p->intent); reset_entry(p->trigger); reset_entry(p->reminder);
    gtk_drop_down_set_selected(GTK_DROP_DOWN(p->scope), 0);
    gtk_drop_down_set_selected(GTK_DROP_DOWN(p->type), 0);
    gtk_widget_set_sensitive(root, TRUE);
    set_notice(p, "");
    gtk_label_set_text(GTK_LABEL(p->health), "");
    gboolean status = allows(controller, METHOD(memory_status)),
        arm = allows(controller, METHOD(memory_intents_arm)), cancel = allows(controller, METHOD(memory_intents_cancel));
    gtk_widget_set_visible(p->status_box, status);
    gtk_widget_set_visible(p->graph_box, allows(controller, METHOD(memory_graph_get)));
    gtk_widget_set_visible(p->browse, allows(controller, METHOD(memory_list)));
    gtk_widget_set_visible(p->search, allows(controller, METHOD(memory_search)));
    gtk_widget_set_visible(p->add, allows(controller, METHOD(memory_put)));
    gtk_widget_set_visible(p->session_expander, allows(controller, METHOD(sessions_list)) && (arm || cancel));
    working(p, FALSE);
    gtk_stack_set_visible_child_name(GTK_STACK(p->views), "records");
    gtk_widget_set_visible(p->intents, arm || cancel);
    gtk_widget_set_visible(gtk_widget_get_parent(p->trigger), arm);
    gtk_widget_set_visible(gtk_widget_get_parent(p->reminder), arm);
    gtk_widget_set_visible(p->arm, arm);
    gtk_widget_set_visible(p->cancel, cancel);
    if (controller) p->reads = g_cancellable_new();
    p->recent = p->pending = allows(controller, METHOD(memory_list));
    if (status) refresh_status(NULL, p);
    refresh_recent(p);
}
