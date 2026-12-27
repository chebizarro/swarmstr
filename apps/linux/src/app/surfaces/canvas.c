#include "canvas.h"
#include "webview-host.h"

#define READ METIQ_DESKTOP_FEATURE_canvas_read

typedef struct {
    GtkWidget *root, *list, *document;
    AppController *controller;
    AppFence fence;
    char *selected;
    guint64 epoch;
    gboolean pending, dirty;
} Library;

typedef struct { GWeakRef widget; guint64 epoch; char *id; } Read;

static Read *read_new(GtkWidget *widget, guint64 epoch, const char *id)
{
    Read *read = g_new0(Read, 1);
    g_weak_ref_init(&read->widget, widget);
    read->epoch = epoch;
    read->id = g_strdup(id);
    return read;
}

static void read_free(Read *read)
{
    g_weak_ref_clear(&read->widget);
    g_free(read->id);
    g_free(read);
}
G_DEFINE_AUTOPTR_CLEANUP_FUNC(Read, read_free)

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

gboolean canvas_html_mime(const char *mime)
{
    return mime && (!g_ascii_strcasecmp(mime, "text/html") || !g_ascii_strncasecmp(mime, "text/html;", 10));
}

GtkWidget *canvas_static_html(const char *html)
{
    GtkWidget *view = metiq_web_component_new_static(html);
    if (!view) return label("HTML preview is unavailable.");
    gtk_widget_set_size_request(view, -1, 240);
    gtk_accessible_update_property(GTK_ACCESSIBLE(view), GTK_ACCESSIBLE_PROPERTY_LABEL, "HTML preview", -1);
    return view;
}

typedef struct {
    GWeakRef root;
    AppController *controller;
    AppFence fence;
    char *ticket;
} Board;

typedef struct { MetiqWebFinish finish; gpointer data; json_t *id; } BoardReply;

static void board_free(gpointer data)
{
    Board *board = data;
    g_weak_ref_clear(&board->root);
    g_free(board->ticket);
    g_free(board);
}

static int board_authorize(const char *feature, void *data)
{
    Board *board = data;
    g_autoptr(GtkWidget) root = g_weak_ref_get(&board->root);
    if (!root || !gtk_widget_get_mapped(root)) return FALSE;
    AppFence fence = app_controller_fence(board->controller);
    return fence.owner == board->fence.owner && fence.generation == board->fence.generation &&
        app_surface_gate(board->controller, app_surface_feature(feature)) == SURFACE_OK;
}

static void board_response(SurfaceStatus status, const json_t *payload, gpointer data)
{
    BoardReply *reply = data;
    json_t *response = json_pack("{s:s,s:s,s:o,s:b}", "source", "metiq-board-host", "type", "response",
        "id", reply->id, "ok", status == SURFACE_OK);
    if (status == SURFACE_OK) json_object_set(response, "result", (json_t *)payload);
    else json_object_set_new(response, "error", json_string("Request failed"));
    reply->finish(response, reply->data);
    g_free(reply);
}

static void board_dispatch(MetiqWebVerb verb, const json_t *id, const json_t *params, void *data,
    MetiqWebFinish finish, void *finish_data)
{
    const char *method = NULL;
    switch (verb) {
    case METIQ_WEB_BOARD_AUTHORIZE: method = METIQ_DESKTOP_METHOD_board_prompt_authorize; break;
    case METIQ_WEB_BOARD_READ: method = METIQ_DESKTOP_METHOD_board_data_read; break;
    case METIQ_WEB_BOARD_ACTION: method = METIQ_DESKTOP_METHOD_board_action; break;
    case METIQ_WEB_BOARD_EVENT: method = METIQ_DESKTOP_METHOD_board_event; break;
    default: break;
    }
    Board *board = data;
    const char *feature = METIQ_DESKTOP_FEATURE_board_frame;
    if (!method || !board_authorize(feature, board)) { finish(NULL, finish_data); return; }
    json_auto_t *args = json_copy((json_t *)params);
    json_object_set_new(args, "ticket", json_string(board->ticket));
    BoardReply *reply = g_new0(BoardReply, 1);
    *reply = (BoardReply){finish, finish_data, json_incref((json_t *)id)};
    app_surface_call(board->controller, app_surface_feature(feature), method, args, board_response, reply);
}

static void board_ready(GtkWidget *widget, void *data)
{
    g_autoptr(Read) read = data;
    g_autoptr(GtkWidget) root = g_weak_ref_get(&read->widget);
    if (!root) { if (widget) g_object_unref(g_object_ref_sink(widget)); return; }
    clear(root);
    if (widget) gtk_widget_set_size_request(widget, -1, 240);
    gtk_box_append(GTK_BOX(root), widget ? widget : label("HTML widget is unavailable."));
}

GtkWidget *canvas_board_html(AppController *controller, const json_t *widget)
{
    const char *path = app_string(widget, "frameUrl"), *ticket = app_string(widget, "viewTicket");
    const char *endpoint = app_controller_endpoint(controller);
    if (!path || !ticket || !*ticket || !endpoint || !g_str_has_prefix(path, "/__metiq__/board/"))
        return label("HTML widget is unavailable.");
    g_autoptr(GUri) base = g_uri_parse(endpoint, G_URI_FLAGS_ENCODED, NULL);
    g_autofree char *query = g_strconcat("bt=", ticket, NULL);
    const char *scheme = base ? g_uri_get_scheme(base) : NULL;
    const char *http = !g_strcmp0(scheme, "ws") || !g_strcmp0(scheme, "http") ? "http" :
        !g_strcmp0(scheme, "wss") || !g_strcmp0(scheme, "https") ? "https" : NULL;
    const char *separator = strchr(path, '?');
    if (!http || !g_uri_get_host(base) || g_uri_get_userinfo(base) || !separator || strcmp(separator + 1, query))
        return label("HTML widget is unavailable.");
    g_autofree char *frame_path = g_strndup(path, separator - path);
    g_autofree char *frame = g_uri_join(G_URI_FLAGS_ENCODED, http, NULL, g_uri_get_host(base), g_uri_get_port(base),
                                         frame_path, query, NULL);
    g_autoptr(GPtrArray) origins = g_ptr_array_new();
    if (!g_strcmp0(app_string(widget, "grantState"), "granted")) {
        const json_t *array = json_object_get(json_object_get(widget, "declared"), "netOrigins");
        size_t i;
        json_t *origin;
        json_array_foreach(array, i, origin) if (json_is_string(origin)) g_ptr_array_add(origins, (gpointer)json_string_value(origin));
    }
    g_ptr_array_add(origins, NULL);
    GtkWidget *root = gtk_box_new(GTK_ORIENTATION_VERTICAL, 6);
    gtk_box_append(GTK_BOX(root), label("Loading widget…"));
    Board *board = g_new0(Board, 1);
    g_weak_ref_init(&board->root, root);
    board->controller = controller;
    board->fence = app_controller_fence(controller);
    board->ticket = g_strdup(ticket);
    metiq_web_component_new_board(frame, (const char *const *)origins->pdata, board_authorize, board_dispatch,
        board, board_free, board_ready, read_new(root, 0, NULL));
    return root;
}

static GtkWidget *document_text(const char *type, const char *source)
{
    if (!g_strcmp0(type, "html")) return canvas_static_html(source);
    if (!g_strcmp0(type, "json")) {
        json_auto_t *value = json_loads(source, JSON_DECODE_ANY, NULL);
        g_autofree char *pretty = value ? json_dumps(value, JSON_ENCODE_ANY | JSON_INDENT(2) | JSON_SORT_KEYS) : NULL;
        GtkWidget *text = label(pretty ? pretty : source);
        gtk_widget_add_css_class(text, "monospace");
        return text;
    }
    if (g_strcmp0(type, "markdown")) return label("Unsupported canvas format.");
    GtkWidget *view = gtk_text_view_new();
    gtk_text_view_set_editable(GTK_TEXT_VIEW(view), FALSE);
    gtk_text_view_set_wrap_mode(GTK_TEXT_VIEW(view), GTK_WRAP_WORD_CHAR);
    GtkTextBuffer *buffer = gtk_text_view_get_buffer(GTK_TEXT_VIEW(view));
    GtkTextTag *heading = gtk_text_buffer_create_tag(buffer, NULL, "weight", PANGO_WEIGHT_BOLD, "scale", 1.2, NULL);
    g_auto(GStrv) lines = g_strsplit(source, "\n", -1);
    GtkTextIter end;
    gtk_text_buffer_get_end_iter(buffer, &end);
    for (gsize i = 0; lines[i]; i++) {
        const char *line = lines[i], *prefix = line;
        while (*line == '#') line++;
        if (line > prefix && line - prefix <= 6 && *line == ' ')
            gtk_text_buffer_insert_with_tags(buffer, &end, line + 1, -1, heading, NULL);
        else gtk_text_buffer_insert(buffer, &end, prefix, -1);
        if (lines[i + 1]) gtk_text_buffer_insert(buffer, &end, "\n", 1);
    }
    return view;
}

static void document_ready(SurfaceStatus status, const json_t *payload, gpointer data)
{
    g_autoptr(Read) read = data;
    g_autoptr(GtkWidget) box = g_weak_ref_get(&read->widget);
    if (!box || status == SURFACE_STALE) return;
    const json_t *doc = json_object_get(payload, "canvas");
    const char *source = app_string(doc, "data");
    clear(box);
    gtk_box_append(GTK_BOX(box), status == SURFACE_OK && source && !g_strcmp0(read->id, app_string(doc, "id")) ?
        document_text(app_string(doc, "content_type"), source) : label("Canvas is unavailable."));
}

GtkWidget *canvas_document_new(AppController *controller, const char *id)
{
    GtkWidget *box = gtk_box_new(GTK_ORIENTATION_VERTICAL, 6);
    gtk_box_append(GTK_BOX(box), label("Loading canvas…"));
    json_auto_t *params = json_pack("{s:s}", "id", id);
    app_surface_call(controller, app_surface_feature(READ), METIQ_DESKTOP_METHOD_canvas_get, params,
                     document_ready, read_new(box, 0, id));
    return box;
}

static void refresh(Library *page);

static void open_canvas(GtkButton *button, gpointer data)
{
    Library *page = data;
    g_free(page->selected);
    page->selected = g_strdup(g_object_get_data(G_OBJECT(button), "metiq-canvas-id"));
    clear(page->document);
    gtk_box_append(GTK_BOX(page->document), canvas_document_new(page->controller, page->selected));
}

static void inventory_ready(SurfaceStatus status, const json_t *payload, gpointer data)
{
    g_autoptr(Read) read = data;
    g_autoptr(GtkWidget) root = g_weak_ref_get(&read->widget);
    if (!root) return;
    Library *page = g_object_get_data(G_OBJECT(root), "metiq-canvas-library");
    if (page->epoch != read->epoch) return;
    page->pending = FALSE;
    if (page->dirty) { refresh(page); return; }
    if (status == SURFACE_STALE) return;
    clear(page->list);
    clear(page->document);
    const json_t *rows = json_object_get(payload, "canvases");
    if (status != SURFACE_OK || !json_is_array(rows)) {
        gtk_box_append(GTK_BOX(page->list), label("Canvases are unavailable."));
        return;
    }
    if (!json_array_size(rows)) gtk_box_append(GTK_BOX(page->list), label("No canvases found."));
    gboolean exists = FALSE;
    size_t i;
    json_t *row;
    json_array_foreach(rows, i, row) {
        const char *id = app_string(row, "id");
        if (!id || !*id) continue;
        GtkWidget *button = gtk_button_new_with_label(id);
        g_object_set_data_full(G_OBJECT(button), "metiq-canvas-id", g_strdup(id), g_free);
        g_signal_connect(button, "clicked", G_CALLBACK(open_canvas), page);
        gtk_box_append(GTK_BOX(page->list), button);
        exists |= !g_strcmp0(page->selected, id);
    }
    if (exists) gtk_box_append(GTK_BOX(page->document), canvas_document_new(page->controller, page->selected));
    else g_clear_pointer(&page->selected, g_free);
}

static void refresh(Library *page)
{
    if (page->pending) { page->dirty = TRUE; return; }
    page->dirty = FALSE;
    page->pending = TRUE;
    json_auto_t *params = json_object();
    app_surface_call(page->controller, app_surface_feature(READ), METIQ_DESKTOP_METHOD_canvas_list, params,
                     inventory_ready, read_new(page->root, page->epoch, NULL));
}

static void refresh_clicked(GtkButton *button G_GNUC_UNUSED, gpointer data) { refresh(data); }

static void library_free(gpointer data)
{
    Library *page = data;
    g_free(page->selected);
    g_free(page);
}

GtkWidget *canvas_library_new(void)
{
    Library *page = g_new0(Library, 1);
    page->root = gtk_box_new(GTK_ORIENTATION_VERTICAL, 6);
    GtkWidget *heading = label("Canvases");
    gtk_widget_add_css_class(heading, "heading");
    GtkWidget *button = gtk_button_new_with_label("Refresh Canvases");
    gtk_widget_set_halign(button, GTK_ALIGN_START);
    g_signal_connect(button, "clicked", G_CALLBACK(refresh_clicked), page);
    page->list = gtk_box_new(GTK_ORIENTATION_VERTICAL, 4);
    page->document = gtk_box_new(GTK_ORIENTATION_VERTICAL, 4);
    gtk_box_append(GTK_BOX(page->root), heading);
    gtk_box_append(GTK_BOX(page->root), button);
    gtk_box_append(GTK_BOX(page->root), page->list);
    gtk_box_append(GTK_BOX(page->root), page->document);
    g_object_set_data_full(G_OBJECT(page->root), "metiq-canvas-library", page, library_free);
    return page->root;
}

void canvas_library_bind(GtkWidget *root, AppController *controller, AppChange change)
{
    Library *page = g_object_get_data(G_OBJECT(root), "metiq-canvas-library");
    AppFence fence = controller ? app_controller_fence(controller) : (AppFence){0};
    if (controller != page->controller || fence.owner != page->fence.owner || fence.generation != page->fence.generation) {
        page->controller = controller;
        page->fence = fence;
        page->epoch++;
        page->pending = page->dirty = FALSE;
        g_clear_pointer(&page->selected, g_free);
        clear(page->list);
        clear(page->document);
        refresh(page);
    } else if (change == APP_CANVAS_CHANGED || change == APP_STATE) refresh(page);
}
