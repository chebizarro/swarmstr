#include "workspace.h"
#include <vte/vte.h>
#include <string.h>

#define DATA_EVENT "terminal.data"
#define EXIT_EVENT "terminal.exit"
#define TAB_LIMIT 12
#define UPLOAD_OVERHEAD 4096

typedef struct {
    GtkWidget *root, *open, *status, *identity, *notebook, *agents;
    MetiqClient *client;
    MetiqSubscription *subscription;
    GCancellable *cancel;
    GtkStringList *agent_names;
    char *endpoint, *user;
    gboolean remote, confirmed, ready;
    gboolean opening, restoring;
    GQueue early;
    json_t *listed;
    guint restore_page;
} Workspace;

typedef struct {
    Workspace *page;
    GtkWidget *box, *status, *close;
    VteTerminal *view;
    char *id, *cwd;
    guint64 end;
    gboolean attached, ended, writing, gap;
    guint cols, rows, sent_cols, sent_rows;
    GQueue input;
    gsize input_len;
} Tab;

typedef struct { VteTerminal parent; } TerminalGrid;
typedef struct { VteTerminalClass parent; } TerminalGridClass;
G_DEFINE_TYPE(TerminalGrid, terminal_grid, VTE_TYPE_TERMINAL)

static void write_next(Tab *);
static void drain(MetiqSubscription *, Workspace *);
static void dial(Workspace *);
static void reattach(Workspace *);
static void stop(Workspace *);

static void size_allocate(GtkWidget *widget, int width, int height, int baseline)
{
    GTK_WIDGET_CLASS(terminal_grid_parent_class)->size_allocate(widget, width, height, baseline);
    Tab *tab = g_object_get_data(G_OBJECT(widget), "tab");
    if (!tab) return;
    tab->cols = CLAMP(vte_terminal_get_column_count(tab->view), 1, 2000);
    tab->rows = CLAMP(vte_terminal_get_row_count(tab->view), 1, 2000);
    write_next(tab);
}

static void terminal_grid_class_init(TerminalGridClass *klass)
{
    GTK_WIDGET_CLASS(klass)->size_allocate = size_allocate;
}
static void terminal_grid_init(TerminalGrid *self G_GNUC_UNUSED) {}

gboolean terminal_replay_feed(guint64 *end, guint64 offset, const guint8 *bytes, gsize size,
    TerminalRender render, gpointer data, gboolean *gap)
{
    static const guint8 marker[] = "\030\033[0m\r\n[Terminal output skipped]\r\n";
    if (offset < size) return FALSE;
    if (offset <= *end) return TRUE;
    guint64 start = offset - size;
    gsize skip = start < *end ? *end - start : 0;
    if (start > *end) {
        *gap = TRUE;
        render(marker, sizeof(marker) - 1, data);
    }
    if (size > skip) render(bytes + skip, size - skip, data);
    *end = offset;
    return TRUE;
}

static GtkWidget *label(const char *text)
{
    GtkWidget *out = gtk_label_new(text);
    gtk_label_set_xalign(GTK_LABEL(out), 0);
    gtk_label_set_wrap(GTK_LABEL(out), TRUE);
    return out;
}
static void status(Workspace *w, const char *message) { gtk_label_set_text(GTK_LABEL(w->status), message); }

static Tab *tab_at(Workspace *w, int index)
{
    GtkWidget *page = gtk_notebook_get_nth_page(GTK_NOTEBOOK(w->notebook), index);
    return page ? g_object_get_data(G_OBJECT(page), "terminal-tab") : NULL;
}
static Tab *find_tab(Workspace *w, const char *id)
{
    for (int i = 0; i < gtk_notebook_get_n_pages(GTK_NOTEBOOK(w->notebook)); i++) {
        Tab *tab = tab_at(w, i);
        if (!g_strcmp0(tab->id, id)) return tab;
    }
    return NULL;
}
static void clear_input(Tab *tab)
{
    g_queue_clear_full(&tab->input, (GDestroyNotify)g_bytes_unref);
    tab->input_len = 0;
}
static void tab_free(gpointer value)
{
    Tab *tab = value;
    clear_input(tab);
    g_free(tab->id);
    g_free(tab->cwd);
    g_free(tab);
}
static void attached(Tab *tab, gboolean value)
{
    tab->attached = value;
    vte_terminal_set_input_enabled(tab->view, value);
    gtk_widget_set_sensitive(tab->close, value || tab->ended);
    if (!value) {
        clear_input(tab);
        tab->writing = FALSE;
        tab->sent_cols = tab->sent_rows = 0;
    }
    gtk_label_set_text(GTK_LABEL(tab->status), tab->ended ? "Session ended" :
        tab->gap ? "Some terminal output was skipped." : value ? "" : "Terminal disconnected");
}
static void ready(Workspace *w, gboolean value)
{
    w->ready = value;
    gtk_widget_set_sensitive(w->open, value && !w->opening &&
        gtk_notebook_get_n_pages(GTK_NOTEBOOK(w->notebook)) < TAB_LIMIT);
}
static void identity(Workspace *w)
{
    g_autofree char *text = g_strdup_printf("Host: %s · User: %s",
        w->endpoint ? w->endpoint : "Not connected", w->user ? w->user : "Daemon account (name unavailable)");
    gtk_label_set_text(GTK_LABEL(w->identity), text);
}

typedef struct {
    GtkWidget *root;
    guint64 generation;
    char *id;
    guint cols, rows;
} Request;

static Request *request(Workspace *w, Tab *tab)
{
    Request *r = g_new0(Request, 1);
    r->root = g_object_ref(w->root);
    r->generation = metiq_client_generation(w->client);
    r->id = tab ? g_strdup(tab->id) : NULL;
    return r;
}
static void request_free(Request *r)
{
    g_object_unref(r->root);
    g_free(r->id);
    g_free(r);
}
G_DEFINE_AUTOPTR_CLEANUP_FUNC(Request, request_free)

static Workspace *current(Request *r, MetiqClient *client)
{
    Workspace *w = g_object_get_data(G_OBJECT(r->root), "terminal-workspace");
    return w->client == client && metiq_client_is_current(client, r->generation) ? w : NULL;
}

static json_t *result(const json_t *envelope)
{
    return json_is_true(json_object_get(envelope, "ok")) ? json_object_get(envelope, "payload") : NULL;
}

static void rpc(Workspace *w, const char *method, json_t *params, GAsyncReadyCallback done, Request *r)
{
    metiq_client_call_async(w->client, r->generation, method, params, w->cancel, done, r);
}

static void write_done(GObject *source, GAsyncResult *reply, gpointer data)
{
    g_autoptr(Request) r = data;
    MetiqClient *client = METIQ_CLIENT(source);
    g_autoptr(json_t) envelope = metiq_client_call_finish(client, reply, NULL);
    Workspace *w = current(r, client);
    Tab *tab = w ? find_tab(w, r->id) : NULL;
    if (!tab) return;
    tab->writing = FALSE;
    if (!json_is_true(json_object_get(result(envelope), "ok"))) {
        clear_input(tab);
        status(w, "The daemon did not confirm terminal input or resize.");
        return;
    }
    if (r->cols) { tab->sent_cols = r->cols; tab->sent_rows = r->rows; }
    write_next(tab);
}

static void write_next(Tab *tab)
{
    Workspace *w = tab->page;
    if (!tab->attached || tab->writing || !w->client) return;
    if (tab->cols && (tab->cols != tab->sent_cols || tab->rows != tab->sent_rows)) {
        Request *r = request(w, tab);
        r->cols = tab->cols; r->rows = tab->rows;
        g_autoptr(json_t) params = json_pack("{s:s,s:i,s:i}", "session_id", tab->id, "cols", r->cols, "rows", r->rows);
        tab->writing = TRUE;
        rpc(w, "terminal.resize", params, write_done, r);
    } else if (!g_queue_is_empty(&tab->input)) {
        g_autoptr(GBytes) input = g_queue_pop_head(&tab->input);
        gsize len;
        const char *bytes = g_bytes_get_data(input, &len);
        tab->input_len -= len;
        g_autoptr(json_t) params = json_pack("{s:s,s:o}", "session_id", tab->id,
            "data", json_stringn(bytes, len));
        if (!params) { status(w, "Terminal input is not UTF-8."); return; }
        tab->writing = TRUE;
        rpc(w, "terminal.input", params, write_done, request(w, tab));
    }
}

static void input(VteTerminal *term G_GNUC_UNUSED, const char *bytes, guint size, Tab *tab)
{
    if (!tab->attached || !size) return;
    if (size > 64 * 1024 - tab->input_len) {
        status(tab->page, "Terminal input is not valid UTF-8 or exceeds the input limit.");
        return;
    }
    g_queue_push_tail(&tab->input, g_bytes_new(bytes, size));
    tab->input_len += size;
    write_next(tab);
}

static void render(const guint8 *bytes, gsize size, gpointer data)
{
    vte_terminal_feed(VTE_TERMINAL(data), (const char *)bytes, size);
}

static gboolean output(Tab *tab, const json_t *payload, const char *key)
{
    const char *base64 = app_string(payload, key);
    json_t *pos = json_object_get(payload, "offset");
    if (!base64 || !json_is_integer(pos) || json_integer_value(pos) < 0) return FALSE;
    gsize size;
    g_autofree guint8 *bytes = g_base64_decode(base64, &size);
    g_autofree char *canonical = g_base64_encode(bytes, size);
    if (g_strcmp0(canonical, base64)) return FALSE;
    // VTE may generate a response while consuming output. Commit enqueues it.
    gboolean had_gap = tab->gap;
    if (!terminal_replay_feed(&tab->end, json_integer_value(pos), bytes, size, render, tab->view, &tab->gap))
        return FALSE;
    if (!had_gap && tab->gap) gtk_label_set_text(GTK_LABEL(tab->status), "Some terminal output was skipped.");
    return TRUE;
}

static gboolean event(Workspace *w, json_t *event)
{
    const json_t *payload = json_object_get(event, "payload");
    const char *id = app_string(payload, "sessionId"), *kind = app_string(event, "event");
    if (!id || !kind) return FALSE;
    Tab *tab = find_tab(w, id);
    if (!tab) {
        if (w->opening) {
            if (w->early.length >= 32) return FALSE;
            g_queue_push_tail(&w->early, json_incref(event));
        }
        return TRUE;
    }
    if (!g_strcmp0(kind, EXIT_EVENT)) {
        tab->ended = TRUE;
        attached(tab, FALSE);
    } else if (!tab->ended && !output(tab, payload, "dataBase64")) return FALSE;
    return TRUE;
}

static void drain(MetiqSubscription *sub, Workspace *w)
{
    if (sub != w->subscription || w->restoring) return;
    json_t *item;
    while ((item = metiq_subscription_pop(sub))) {
        gboolean ok = event(w, item);
        json_decref(item);
        if (!ok) {
            // Reconnect with an offset-based replay rather than render invalid output.
            g_clear_object(&w->subscription);
            for (int i = 0; i < gtk_notebook_get_n_pages(GTK_NOTEBOOK(w->notebook)); i++)
                attached(tab_at(w, i), FALSE);
            ready(w, FALSE);
            status(w, "Invalid terminal stream. Reconnect the profile to continue.");
            metiq_client_close(w->client);
            return;
        }
    }
}

static void close_done(GObject *source, GAsyncResult *reply, gpointer data)
{
    g_autoptr(Request) r = data;
    g_autoptr(json_t) envelope = metiq_client_call_finish(METIQ_CLIENT(source), reply, NULL);
    Workspace *w = current(r, METIQ_CLIENT(source));
    Tab *tab = w ? find_tab(w, r->id) : NULL;
    if (!tab) return;
    if (json_is_true(json_object_get(result(envelope), "ok"))) {
        gtk_notebook_remove_page(GTK_NOTEBOOK(w->notebook),
            gtk_notebook_page_num(GTK_NOTEBOOK(w->notebook), tab->box));
        ready(w, w->ready);
    } else {
        gtk_widget_set_sensitive(tab->close, tab->attached || tab->ended);
        status(w, "Close was not confirmed.");
    }
}

static void close_clicked(GtkButton *button, Tab *tab)
{
    Workspace *w = tab->page;
    if (tab->ended) {
        gtk_notebook_remove_page(GTK_NOTEBOOK(w->notebook), gtk_notebook_page_num(GTK_NOTEBOOK(w->notebook), tab->box));
        ready(w, w->ready);
    } else if (tab->attached) {
        gtk_widget_set_sensitive(GTK_WIDGET(button), FALSE);
        g_autoptr(json_t) params = json_pack("{s:s}", "session_id", tab->id);
        rpc(w, "terminal.close", params, close_done, request(w, tab));
    }
}

typedef struct { Request *r; MetiqClient *client; GFile *file; } Upload;
static void upload_free(gpointer data)
{
    Upload *u = data;
    request_free(u->r);
    g_object_unref(u->file);
    g_object_unref(u->client);
    g_free(u);
}
static void upload_done(GObject *source, GAsyncResult *reply, gpointer data)
{
    g_autoptr(Request) r = data;
    g_autoptr(json_t) envelope = metiq_client_call_finish(METIQ_CLIENT(source), reply, NULL);
    Workspace *w = current(r, METIQ_CLIENT(source));
    if (!w) return;
    const char *path = app_string(result(envelope), "path");
    g_autofree char *notice = path ? g_strdup_printf("Uploaded to %s", path) : NULL;
    status(w, notice ? notice : "Upload was not confirmed.");
}

static void upload_confirmed(AdwAlertDialog *dialog G_GNUC_UNUSED, const char *response, Upload *u)
{
    Workspace *w = current(u->r, u->client);
    Tab *tab = w ? find_tab(w, u->r->id) : NULL;
    if (g_strcmp0(response, "upload") || !tab || !tab->attached) return;
    const json_t *hello = metiq_client_hello(w->client);
    json_int_t limit = json_integer_value(json_object_get(json_object_get(hello, "policy"), "maxPayload"));
    limit = limit > 0 ? MIN(limit, 1 << 20) : 1 << 20;
    if (limit <= UPLOAD_OVERHEAD) { status(w, "The daemon's message limit is too small for uploads."); return; }
    gsize cap = (limit - UPLOAD_OVERHEAD) / 4 * 3;
    g_autoptr(GFileInfo) info = g_file_query_info(u->file, "standard::type,standard::size",
        G_FILE_QUERY_INFO_NOFOLLOW_SYMLINKS, w->cancel, NULL);
    if (!info || g_file_info_get_file_type(info) != G_FILE_TYPE_REGULAR || g_file_info_get_size(info) > (goffset)cap) {
        g_autofree char *notice = g_strdup_printf("Select a regular file no larger than %zu bytes.", cap);
        status(w, notice);
        return;
    }
    g_autoptr(GFileInputStream) file = g_file_read(u->file, w->cancel, NULL);
    g_autofree guint8 *bytes = g_malloc(cap + 1);
    gsize size;
    if (!file || !g_input_stream_read_all(G_INPUT_STREAM(file), bytes, cap + 1, &size, w->cancel, NULL) || size > cap) {
        status(w, "The file could not be read or exceeds the upload limit.");
        return;
    }
    g_autofree char *base64 = g_base64_encode(bytes, size);
    g_autofree char *name = g_file_get_basename(u->file);
    g_autoptr(json_t) params = json_pack("{s:s,s:s,s:s}", "session_id", tab->id, "name", name, "contentBase64", base64);
    if (!params) { status(w, "The filename is not valid UTF-8."); return; }
    rpc(w, "terminal.upload", params, upload_done, request(w, tab));
}

static gboolean drop(GtkDropTarget *target G_GNUC_UNUSED, const GValue *value, double x G_GNUC_UNUSED,
                     double y G_GNUC_UNUSED, Tab *tab)
{
    Workspace *w = tab->page;
    GFile *file = g_value_get_object(value);
    if (!tab->attached || !file || !g_file_is_native(file)) return FALSE;
    g_autofree char *name = g_file_get_basename(file);
    g_autofree char *body = g_strdup_printf("%s → %s:%s", name, w->endpoint, tab->cwd);
    AdwDialog *dialog = adw_alert_dialog_new("Upload to Remote Workspace?", body);
    Upload *u = g_new0(Upload, 1);
    u->r = request(w, tab);
    u->client = g_object_ref(w->client);
    u->file = g_object_ref(file);
    g_object_set_data_full(G_OBJECT(dialog), "upload", u, upload_free);
    g_signal_connect(dialog, "response", G_CALLBACK(upload_confirmed), u);
    adw_alert_dialog_add_responses(ADW_ALERT_DIALOG(dialog), "cancel", "_Cancel", "upload", "_Upload", NULL);
    adw_alert_dialog_set_close_response(ADW_ALERT_DIALOG(dialog), "cancel");
    adw_dialog_present(dialog, w->root);
    return TRUE;
}

static Tab *add_tab(Workspace *w, const char *id, const char *cwd)
{
    Tab *t = g_new0(Tab, 1);
    t->page = w;
    t->id = g_strdup(id);
    t->cwd = g_strdup(cwd);
    t->box = gtk_box_new(GTK_ORIENTATION_VERTICAL, 6);
    g_object_set_data_full(G_OBJECT(t->box), "terminal-tab", t, tab_free);
    GtkWidget *bar = gtk_box_new(GTK_ORIENTATION_HORIZONTAL, 6);
    gtk_box_append(GTK_BOX(bar), label(cwd));
    t->close = gtk_button_new_with_label("Close session");
    g_signal_connect(t->close, "clicked", G_CALLBACK(close_clicked), t);
    gtk_box_append(GTK_BOX(bar), t->close);
    gtk_box_append(GTK_BOX(t->box), bar);
    t->status = label("");
    gtk_box_append(GTK_BOX(t->box), t->status);
    t->view = g_object_new(terminal_grid_get_type(), NULL);
    g_object_set_data(G_OBJECT(t->view), "tab", t);
    vte_terminal_set_allow_hyperlink(t->view, FALSE);
    vte_terminal_set_audible_bell(t->view, FALSE);
    gtk_accessible_update_property(GTK_ACCESSIBLE(t->view), GTK_ACCESSIBLE_PROPERTY_LABEL, "Remote terminal", -1);
    GtkWidget *scroll = gtk_scrolled_window_new();
    gtk_widget_set_vexpand(scroll, TRUE);
    gtk_widget_set_size_request(scroll, -1, 240);
    gtk_scrolled_window_set_child(GTK_SCROLLED_WINDOW(scroll), GTK_WIDGET(t->view));
    gtk_box_append(GTK_BOX(t->box), scroll);
    g_signal_connect(t->view, "commit", G_CALLBACK(input), t);
    GtkDropTarget *target = gtk_drop_target_new(G_TYPE_FILE, GDK_ACTION_COPY);
    g_signal_connect(target, "drop", G_CALLBACK(drop), t);
    gtk_widget_add_controller(GTK_WIDGET(t->view), GTK_EVENT_CONTROLLER(target));
    g_autofree char *title = g_path_get_basename(cwd);
    int index = gtk_notebook_append_page(GTK_NOTEBOOK(w->notebook), t->box, gtk_label_new(title));
    gtk_notebook_set_current_page(GTK_NOTEBOOK(w->notebook), index);
    attached(t, TRUE);
    gtk_widget_grab_focus(GTK_WIDGET(t->view));
    return t;
}

static void open_done(GObject *source, GAsyncResult *reply, gpointer data)
{
    g_autoptr(Request) r = data;
    MetiqClient *client = METIQ_CLIENT(source);
    g_autoptr(json_t) envelope = metiq_client_call_finish(client, reply, NULL);
    Workspace *w = current(r, client);
    if (!w) return;
    const char *id = app_string(result(envelope), "sessionId"), *cwd = app_string(result(envelope), "cwd");
    w->opening = FALSE;
    if (id && *id && cwd && !find_tab(w, id)) {
        add_tab(w, id, cwd);
        gboolean valid = TRUE;
        json_t *item;
        while ((item = g_queue_pop_head(&w->early))) {
            valid &= event(w, item);
            json_decref(item);
        }
        status(w, valid ? "" : "Invalid terminal output.");
    } else {
        g_queue_clear_full(&w->early, (GDestroyNotify)json_decref);
        status(w, "Open was not confirmed.");
    }
    ready(w, w->ready);
}

static void open_terminal(Workspace *w)
{
    if (!w->ready || w->opening || (w->remote && !w->confirmed)) return;
    guint selected = gtk_drop_down_get_selected(GTK_DROP_DOWN(w->agents));
    const char *agent = selected ? gtk_string_list_get_string(w->agent_names, selected) : "";
    if (!agent) return;
    w->opening = TRUE;
    ready(w, TRUE);
    g_autoptr(json_t) params = json_pack("{s:i,s:i,s:s,s:b,s:s}", "cols", 80, "rows", 25,
        "encoding", "base64", "detachOnDisconnect", TRUE, "agent_id", agent);
    rpc(w, "terminal.open", params, open_done, request(w, NULL));
}

static void open_confirmed(AdwAlertDialog *dialog, const char *response, Request *r)
{
    MetiqClient *client = g_object_get_data(G_OBJECT(dialog), "client");
    Workspace *w = current(r, client);
    if (w && !g_strcmp0(response, "open")) {
        w->confirmed = TRUE;
        open_terminal(w);
    }
}
static void open_clicked(GtkButton *button G_GNUC_UNUSED, Workspace *w)
{
    if (!w->ready) return;
    if (!w->remote || w->confirmed) { open_terminal(w); return; }
    g_autofree char *body = g_strdup_printf("Commands run as %s on %s.", w->user ? w->user : "the daemon account", w->endpoint);
    AdwDialog *dialog = adw_alert_dialog_new("Open an Unconfined Remote Shell?", body);
    Request *r = request(w, NULL);
    g_object_set_data_full(G_OBJECT(dialog), "request", r, (GDestroyNotify)request_free);
    g_object_set_data_full(G_OBJECT(dialog), "client", g_object_ref(w->client), g_object_unref);
    adw_alert_dialog_add_responses(ADW_ALERT_DIALOG(dialog), "cancel", "_Cancel", "open", "_Open Terminal", NULL);
    adw_alert_dialog_set_close_response(ADW_ALERT_DIALOG(dialog), "cancel");
    g_signal_connect(dialog, "response", G_CALLBACK(open_confirmed), r);
    adw_dialog_present(dialog, w->root);
}

static void attach_done(GObject *source, GAsyncResult *reply, gpointer data)
{
    g_autoptr(Request) r = data;
    g_autoptr(json_t) envelope = metiq_client_call_finish(METIQ_CLIENT(source), reply, NULL);
    Workspace *w = current(r, METIQ_CLIENT(source));
    if (!w) return;
    Tab *tab = find_tab(w, r->id);
    if (tab) {
        const json_t *payload = result(envelope);
        if (!g_strcmp0(app_string(payload, "sessionId"), tab->id) && output(tab, payload, "bufferBase64")) {
            attached(tab, TRUE);
            write_next(tab);
        } else {
            tab->ended = TRUE;
            attached(tab, FALSE);
        }
    }
    reattach(w);
}

static void reattach(Workspace *w)
{
    while (w->restore_page < (guint)gtk_notebook_get_n_pages(GTK_NOTEBOOK(w->notebook))) {
        Tab *tab = tab_at(w, w->restore_page++);
        if (tab->ended) continue;
        gboolean found = FALSE;
        size_t index; json_t *item;
        json_array_foreach(w->listed, index, item)
            if (!g_strcmp0(app_string(item, "sessionId"), tab->id)) { found = TRUE; break; }
        if (!found) { tab->ended = TRUE; attached(tab, FALSE); continue; }
        g_autoptr(json_t) params = json_pack("{s:s,s:s}", "session_id", tab->id, "encoding", "base64");
        rpc(w, "terminal.attach", params, attach_done, request(w, tab));
        return;
    }
    g_clear_pointer(&w->listed, json_decref);
    w->restoring = FALSE;
    ready(w, TRUE);
    status(w, "");
    drain(w->subscription, w);
}

static void subscribed(GObject *source, GAsyncResult *reply, gpointer data)
{
    g_autoptr(Request) r = data;
    g_autoptr(MetiqSubscription) sub = metiq_client_subscribe_finish(METIQ_CLIENT(source), reply, NULL);
    Workspace *w = current(r, METIQ_CLIENT(source));
    if (!w) return;
    if (!sub) { status(w, "Terminal subscription was not accepted."); return; }
    w->subscription = g_steal_pointer(&sub);
    g_signal_connect(w->subscription, "available", G_CALLBACK(drain), w);
    w->restore_page = 0;
    w->restoring = TRUE;
    reattach(w);
}

static void listed(GObject *source, GAsyncResult *reply, gpointer data)
{
    g_autoptr(Request) r = data;
    g_autoptr(json_t) envelope = metiq_client_call_finish(METIQ_CLIENT(source), reply, NULL);
    Workspace *w = current(r, METIQ_CLIENT(source));
    if (!w) return;
    const json_t *payload = result(envelope);
    if (!app_contains(json_object_get(payload, "encodings"), "base64") ||
        !json_is_array(json_object_get(payload, "sessions"))) {
        status(w, "Terminal unavailable: this daemon did not advertise the base64 stream.");
        return;
    }
    g_free(w->user);
    w->user = g_strdup(app_string(payload, "user"));
    identity(w);
    g_clear_pointer(&w->listed, json_decref);
    w->listed = json_incref(json_object_get(payload, "sessions"));
    const char *events[] = {DATA_EVENT, EXIT_EVENT, NULL};
    metiq_client_subscribe_async(w->client, r->generation, events, 32, w->cancel, subscribed, request(w, NULL));
}

static void agents_ready(GObject *source, GAsyncResult *reply, gpointer data)
{
    g_autoptr(Request) r = data;
    g_autoptr(json_t) envelope = metiq_client_call_finish(METIQ_CLIENT(source), reply, NULL);
    Workspace *w = current(r, METIQ_CLIENT(source));
    const json_t *payload = result(envelope);
    if (w && payload) {
        gtk_string_list_splice(w->agent_names, 1, g_list_model_get_n_items(G_LIST_MODEL(w->agent_names)) - 1, NULL);
        size_t index; json_t *item;
        json_array_foreach(json_object_get(payload, "agents"), index, item) {
            const char *id = app_string(item, "id");
            if (id && *id) gtk_string_list_append(w->agent_names, id);
        }
    }
}

static void opened(GObject *source, GAsyncResult *reply, gpointer data)
{
    GtkWidget *root = data;
    Workspace *w = g_object_get_data(G_OBJECT(root), "terminal-workspace");
    g_autoptr(GError) error = NULL;
    MetiqClient *client = METIQ_CLIENT(source);
    gboolean ok = metiq_client_open_finish(client, reply, &error);
    if (w->client == client) {
        if (ok) {
            SurfaceStatus gate = app_surface_hello_gate(metiq_client_hello(client),
                app_surface_feature(METIQ_DESKTOP_FEATURE_terminal_native));
            if (gate == SURFACE_DENIED)
                status(w, "Terminal is unavailable without the administrator grant.");
            else if (gate != SURFACE_OK)
                status(w, "Terminal is unavailable on this daemon build.");
            else {
                g_autoptr(json_t) params = json_object();
                rpc(w, "agents.list", params, agents_ready, request(w, NULL));
                rpc(w, "terminal.list", params, listed, request(w, NULL));
            }
        } else if (!g_error_matches(error, METIQ_ERROR, METIQ_ERROR_TRANSPORT))
            status(w, "The dedicated terminal connection could not be opened.");
    }
    g_object_unref(root);
}

static void dial(Workspace *w)
{
    status(w, "Connecting terminal…");
    metiq_client_open_async(w->client, NULL, w->cancel, opened, g_object_ref(w->root));
}

static void closed(MetiqClient *client, guint64 generation, GError *error, Workspace *w)
{
    if (w->client != client || metiq_client_generation(client) != generation) return;
    g_clear_object(&w->subscription);
    g_clear_pointer(&w->listed, json_decref);
    g_queue_clear_full(&w->early, (GDestroyNotify)json_decref);
    w->opening = w->restoring = FALSE;
    ready(w, FALSE);
    for (int i = 0; i < gtk_notebook_get_n_pages(GTK_NOTEBOOK(w->notebook)); i++)
        attached(tab_at(w, i), FALSE);
    if (g_error_matches(error, METIQ_ERROR, METIQ_ERROR_TRANSPORT) ||
        g_error_matches(error, METIQ_ERROR, METIQ_ERROR_OVERFLOW))
        dial(w); /* MetiqClient owns the exponential reconnect backoff. */
    else status(w, "The terminal connection ended.");
}

static void stop(Workspace *w)
{
    if (w->client) g_signal_handlers_disconnect_by_data(w->client, w);
    if (w->cancel) g_cancellable_cancel(w->cancel);
    if (w->subscription) g_signal_handlers_disconnect_by_data(w->subscription, w);
    g_clear_object(&w->subscription);
    if (w->client) metiq_client_close(w->client);
    g_clear_object(&w->client);
    g_clear_object(&w->cancel);
    g_clear_pointer(&w->listed, json_decref);
    g_clear_pointer(&w->endpoint, g_free);
    g_clear_pointer(&w->user, g_free);
    g_queue_clear_full(&w->early, (GDestroyNotify)json_decref);
    w->confirmed = w->opening = w->restoring = FALSE;
}

static void free_workspace(gpointer data)
{
    Workspace *w = data;
    stop(w);
    g_object_unref(w->agent_names);
    g_free(w);
}

void terminal_workspace_stop(GtkWidget *root)
{
    if (!root) return;
    Workspace *w = g_object_get_data(G_OBJECT(root), "terminal-workspace");
    stop(w);
    gtk_string_list_splice(w->agent_names, 1, g_list_model_get_n_items(G_LIST_MODEL(w->agent_names)) - 1, NULL);
    while (gtk_notebook_get_n_pages(GTK_NOTEBOOK(w->notebook))) gtk_notebook_remove_page(GTK_NOTEBOOK(w->notebook), 0);
    ready(w, FALSE);
    identity(w);
    status(w, "Connect to a daemon to use the terminal.");
}

void terminal_workspace_bind(GtkWidget *root, const json_t *profile, MetiqVault *vault, AppController *controller)
{
    if (!root || !profile || !vault || !controller || app_controller_state(controller) != APP_READY) return;
    Workspace *w = g_object_get_data(G_OBJECT(root), "terminal-workspace");
    if (w->client) return; /* Caller resets on explicit profile changes/disconnect. */
    const char *endpoint = app_string(profile, "endpoint");
    g_autofree char *slot = app_profile_slot(profile);
    MetiqClientOptions opts = {.endpoint = endpoint, .profile = slot,
        .client_id = "metiq-gtk", .version = "0.1.0", .platform = "linux", .mode = "ui",
        .device_family = "desktop", .require_device_token = TRUE };
    w->endpoint = g_strdup(endpoint);
    g_autoptr(GUri) uri = g_uri_parse(endpoint, G_URI_FLAGS_NONE, NULL);
    g_autoptr(GInetAddress) address = uri ? g_inet_address_new_from_string(g_uri_get_host(uri)) : NULL;
    w->remote = !address || !g_inet_address_get_is_loopback(address);
    identity(w);
    w->client = metiq_client_new(&opts, vault, NULL);
    if (!w->client) { g_clear_pointer(&w->endpoint, g_free); status(w, "Terminal connection unavailable."); return; }
    w->cancel = g_cancellable_new();
    g_signal_connect(w->client, "closed", G_CALLBACK(closed), w);
    dial(w);

}

GtkWidget *terminal_workspace_new(void)
{
    Workspace *w = g_new0(Workspace, 1);
    w->root = gtk_box_new(GTK_ORIENTATION_VERTICAL, 8);
    gtk_widget_set_margin_start(w->root, 12);
    gtk_widget_set_margin_end(w->root, 12);
    gtk_widget_set_margin_top(w->root, 12);
    gtk_widget_set_margin_bottom(w->root, 12);
    w->identity = label("");
    w->status = label("Connect to a daemon to use the terminal.");
    GtkWidget *bar = gtk_box_new(GTK_ORIENTATION_HORIZONTAL, 6);
    w->agent_names = gtk_string_list_new((const char *[]){"Default", NULL});
    w->agents = gtk_drop_down_new(G_LIST_MODEL(g_object_ref(w->agent_names)), NULL);
    gtk_accessible_update_property(GTK_ACCESSIBLE(w->agents), GTK_ACCESSIBLE_PROPERTY_LABEL, "Agent workspace", -1);
    w->open = gtk_button_new_with_mnemonic("_Open Terminal");
    g_signal_connect(w->open, "clicked", G_CALLBACK(open_clicked), w);
    gtk_box_append(GTK_BOX(bar), label("Agent workspace"));
    gtk_box_append(GTK_BOX(bar), w->agents);
    gtk_box_append(GTK_BOX(bar), w->open);
    w->notebook = gtk_notebook_new();
    gtk_widget_set_vexpand(w->notebook, TRUE);
    gtk_box_append(GTK_BOX(w->root), w->identity);
    gtk_box_append(GTK_BOX(w->root), bar);
    gtk_box_append(GTK_BOX(w->root), w->status);
    gtk_box_append(GTK_BOX(w->root), w->notebook);
    g_object_set_data_full(G_OBJECT(w->root), "terminal-workspace", w, free_workspace);
    ready(w, FALSE);
    identity(w);
    return w->root;
}
