#include "capabilities.h"
#include "../webview-host.h"

#define READ METIQ_DESKTOP_FEATURE_mcp_app_read
#define INTERACT METIQ_DESKTOP_FEATURE_mcp_app_interactive

typedef struct {
    grefcount refs;
    GWeakRef root;
    AppController *controller;
    AppFence fence;
    GCancellable *cancel;
    json_t *ref, *payload;
    json_int_t expires;
    guint expiry_source, phase;
} View;

typedef struct {
    GtkBox *rows, *content;
    GtkLabel *status;
    AppController *controller;
    View *current;
    json_t *rows_snapshot;
} Apps;

static View *view_ref(View *v) { g_ref_count_inc(&v->refs); return v; }
static void view_unref(gpointer data)
{
    View *v = data;
    if (!g_ref_count_dec(&v->refs)) return;
    g_weak_ref_clear(&v->root);
    g_object_unref(v->cancel);
    json_decref(v->ref);
    json_decref(v->payload);
    g_free(v);
}

static void unref_json(gpointer data) { json_decref(data); }
static Apps *apps(GtkWidget *root) { return g_object_get_data(G_OBJECT(root), "mcp-apps"); }
static void clear(GtkBox *box)
{
    GtkWidget *child;
    while ((child = gtk_widget_get_first_child(GTK_WIDGET(box)))) gtk_box_remove(box, child);
}
static json_int_t now_ms(void) { return g_get_real_time() / 1000; }
static gboolean allowed(View *v, const char *feature)
{
    if (g_cancellable_is_cancelled(v->cancel) || now_ms() >= v->expires) return FALSE;
    g_autoptr(GtkWidget) root = g_weak_ref_get(&v->root);
    if (!root || apps(root)->current != v || apps(root)->controller != v->controller) return FALSE;
    AppFence f = app_controller_fence(v->controller);
    return f.owner == v->fence.owner && f.generation == v->fence.generation &&
        app_controller_state(v->controller) == APP_READY &&
        app_surface_gate(v->controller, app_surface_feature(feature)) == SURFACE_OK;
}
static void stop(Apps *a)
{
    View *v = g_steal_pointer(&a->current);
    if (!v) return;
    g_cancellable_cancel(v->cancel);
    if (v->expiry_source) g_source_remove(v->expiry_source);
    view_unref(v);
}
static void dismiss(Apps *a, const char *status)
{
    stop(a);
    clear(a->content);
    gtk_label_set_text(a->status, status);
}
static void free_apps(gpointer data)
{
    Apps *a = data;
    stop(a);
    json_decref(a->rows_snapshot);
    g_free(a);
}
static void close_clicked(GtkButton *button G_GNUC_UNUSED, gpointer data) { dismiss(data, ""); }
static gboolean expired(gpointer data)
{
    View *v = data;
    v->expiry_source = 0;
    g_autoptr(GtkWidget) root = g_weak_ref_get(&v->root);
    if (root && apps(root)->current == v) dismiss(apps(root), "The MCP app view expired.");
    return G_SOURCE_REMOVE;
}
static void schedule_expiry(View *v)
{
    if (v->expiry_source) g_source_remove(v->expiry_source);
    v->expiry_source = g_timeout_add_full(G_PRIORITY_DEFAULT, (guint)CLAMP(v->expires - now_ms(), 1, G_MAXUINT),
        expired, view_ref(v), view_unref);
}

static int authorize(const char *feature G_GNUC_UNUSED, void *data) { return allowed(data, READ); }
static json_t *error_reply(const json_t *id, const char *error)
{
    return id ? json_pack("{s:s,s:O,s:{s:i,s:s}}", "jsonrpc", "2.0", "id", id,
        "error", "code", -32000, "message", error) : NULL;
}
static json_t *result_reply(const json_t *id, const json_t *result)
{
    return json_pack("{s:s,s:O,s:O}", "jsonrpc", "2.0", "id", id, "result", result);
}

typedef struct {
    View *view;
    json_t *id;
    MetiqWebFinish finish;
    void *data;
    gboolean context;
} BridgeCall;
static void bridge_reply(SurfaceStatus status, const json_t *payload, gpointer data)
{
    BridgeCall *c = data;
    json_t *reply = NULL;
    if (allowed(c->view, READ)) {
        json_auto_t *empty = c->context ? json_object() : NULL;
        reply = status == SURFACE_OK && (payload || empty) ? result_reply(c->id, empty ? empty : payload) :
            error_reply(c->id, status == SURFACE_DENIED ? "Permission denied" : "The daemon did not confirm the request");
    }
    c->finish(reply, c->data);
    json_decref(c->id);
    view_unref(c->view);
    g_free(c);
}
static void dispatch(MetiqWebVerb verb, const json_t *id, const json_t *params, void *data, MetiqWebFinish finish, void *reply)
{
    View *v = data;
    if (!allowed(v, READ)) { finish(error_reply(id, "View is unavailable or expired"), reply); return; }
    if (verb == METIQ_WEB_MCP_INITIALIZE) {
        if (v->phase || g_strcmp0(app_string(params, "protocolVersion"), "2026-01-26")) {
            finish(error_reply(id, "Unsupported MCP Apps initialization"), reply);
            return;
        }
        v->phase = 1;
        json_auto_t *result = json_pack("{s:s,s:{s:s,s:s},s:{s:{}},s:{}}", "protocolVersion", "2026-01-26",
            "hostInfo", "name", "Metiq", "version", "1.0.0", "hostCapabilities", "serverResources", "hostContext");
        json_t *caps = json_object_get(result, "hostCapabilities");
        if (allowed(v, INTERACT)) {
            if (json_is_true(json_object_get(v->payload, "messageSupported"))) json_object_set_new(caps, "serverTools", json_object());
            if (json_is_true(json_object_get(v->payload, "updateModelContextSupported"))) json_object_set_new(caps, "updateModelContext", json_object());
        }
        finish(result_reply(id, result), reply);
        return;
    }
    if (verb == METIQ_WEB_MCP_INITIALIZED) {
        if (v->phase != 1) { finish(NULL, reply); return; }
        v->phase = 2;
        const json_t *input = json_object_get(v->payload, "toolInput"), *result = json_object_get(v->payload, "toolResultPayload");
        json_auto_t *empty = json_object();
        const char *text = app_string(v->payload, "toolResult");
        json_auto_t *fallback = json_pack("{s:[{s:s,s:s}],s:b}", "content", "type", "text", "text", text ? text : "", "isError", 0);
        finish(json_pack("[{s:s,s:s,s:{s:O}},{s:s,s:s,s:O}]",
            "jsonrpc", "2.0", "method", "ui/notifications/tool-input", "params", "arguments", json_is_object(input) ? input : empty,
            "jsonrpc", "2.0", "method", "ui/notifications/tool-result", "params", json_is_object(result) ? result : fallback), reply);
        return;
    }
    if (v->phase != 2) { finish(error_reply(id, "MCP App is not initialized"), reply); return; }
    const char *method = NULL, *feature = READ;
    const char *key = NULL;
    const json_t *value = NULL;
    json_auto_t *args = json_copy(v->ref);
    switch (verb) {
    case METIQ_WEB_MCP_LIST_TOOLS: method = METIQ_DESKTOP_METHOD_mcp_app_listTools; break;
    case METIQ_WEB_MCP_LIST_RESOURCES: method = METIQ_DESKTOP_METHOD_mcp_app_listResources; break;
    case METIQ_WEB_MCP_LIST_TEMPLATES: method = METIQ_DESKTOP_METHOD_mcp_app_listResourceTemplates; break;
    case METIQ_WEB_MCP_READ_RESOURCE:
        method = METIQ_DESKTOP_METHOD_mcp_app_readResource; key = "uri"; value = json_object_get(params, key); break;
    case METIQ_WEB_MCP_CALL_TOOL:
        method = METIQ_DESKTOP_METHOD_mcp_app_callTool; feature = INTERACT;
        if (!json_is_true(json_object_get(v->payload, "messageSupported"))) goto readonly;
        key = "toolName"; value = json_object_get(params, "name");
        if (json_object_get(params, "arguments")) json_object_set(args, "arguments", json_object_get(params, "arguments"));
        break;
    case METIQ_WEB_MCP_UPDATE_CONTEXT:
        method = METIQ_DESKTOP_METHOD_mcp_app_updateModelContext; feature = INTERACT;
        if (!json_is_true(json_object_get(v->payload, "updateModelContextSupported"))) goto readonly;
        key = "content"; value = json_object_get(params, "structuredContent") ? params : json_object_get(params, key); break;
    default: finish(error_reply(id, "Unsupported request"), reply); return;
    }
    if (!allowed(v, feature)) { finish(error_reply(id, "Permission denied"), reply); return; }
    if (value) json_object_set(args, key, (json_t *)value);
    if (json_object_get(params, "cursor")) json_object_set(args, "cursor", json_object_get(params, "cursor"));
    BridgeCall *c = g_new(BridgeCall, 1);
    *c = (BridgeCall){view_ref(v), json_incref((json_t *)id), finish, reply, verb == METIQ_WEB_MCP_UPDATE_CONTEXT};
    app_surface_call_cancellable(v->controller, app_surface_feature(feature), method, args, v->cancel, bridge_reply, c);
    return;
readonly:
    finish(error_reply(id, "View is read-only"), reply);
}

static void ready(GtkWidget *widget, void *data)
{
    View *v = data;
    if (allowed(v, READ)) {
        g_autoptr(GtkWidget) root = g_weak_ref_get(&v->root);
        Apps *a = apps(root);
        if (widget) {
            gtk_widget_set_size_request(widget, -1, 260);
            gtk_box_append(a->content, widget);
            gtk_label_set_text(a->status, allowed(v, INTERACT) &&
                json_is_true(json_object_get(v->payload, "messageSupported")) ?
                "Tool calls from this app require approval in the inbox." : "This MCP app is read-only.");
        } else dismiss(a, "The isolated web component could not be opened.");
    } else if (widget) g_object_unref(g_object_ref_sink(widget));
    view_unref(v);
}
static void opened(SurfaceStatus status, const json_t *payload, gpointer data)
{
    View *v = data;
    if (allowed(v, READ)) {
        const char *html = app_string(payload, "html");
        json_int_t expires = json_integer_value(json_object_get(payload, "expiresAtMs"));
        if (status == SURFACE_OK && html && *html && expires > now_ms()) {
            v->payload = json_incref((json_t *)payload);
            v->expires = MIN(v->expires, expires);
            schedule_expiry(v);
            metiq_web_component_new_mcp(html, authorize, dispatch, view_ref(v), view_unref, ready, view_ref(v));
        } else {
            g_autoptr(GtkWidget) root = g_weak_ref_get(&v->root);
            dismiss(apps(root), status == SURFACE_DENIED ? "Permission denied." : "MCP app view unavailable or expired.");
        }
    }
    view_unref(v);
}
static void open_app(GtkButton *button, gpointer data)
{
    GtkWidget *root = data;
    Apps *a = apps(root);
    const json_t *row = g_object_get_data(G_OBJECT(button), "mcp-ref");
    json_int_t expiry = json_integer_value(json_object_get(row, "expiresAtMs"));
    dismiss(a, "");
    if (expiry <= now_ms()) { gtk_label_set_text(a->status, "The MCP app view expired."); return; }
    View *v = g_new0(View, 1);
    g_ref_count_init(&v->refs);
    g_weak_ref_init(&v->root, root);
    v->controller = a->controller;
    v->fence = app_controller_fence(v->controller);
    v->cancel = g_cancellable_new();
    v->expires = expiry;
    v->ref = json_pack("{s:s,s:s}", "viewId", app_string(row, "viewId"), "sessionKey", app_string(row, "sessionKey"));
    a->current = v;
    if (!allowed(v, READ)) { dismiss(a, "MCP app view unavailable."); return; }
    schedule_expiry(v);
    GtkWidget *close = gtk_button_new_with_label("Close MCP App");
    g_signal_connect(close, "clicked", G_CALLBACK(close_clicked), a);
    gtk_box_append(a->content, close);
    gtk_label_set_text(a->status, "Opening MCP app…");
    app_surface_call_cancellable(v->controller, app_surface_feature(READ), METIQ_DESKTOP_METHOD_mcp_app_view, v->ref,
        v->cancel, opened, view_ref(v));
}

GtkWidget *mcp_apps_new(void)
{
    GtkWidget *root = gtk_box_new(GTK_ORIENTATION_VERTICAL, 8);
    Apps *a = g_new0(Apps, 1);
    g_object_set_data_full(G_OBJECT(root), "mcp-apps", a, free_apps);
    GtkWidget *title = gtk_label_new("MCP Apps");
    gtk_label_set_xalign(GTK_LABEL(title), 0);
    gtk_widget_add_css_class(title, "title-3");
    a->rows = GTK_BOX(gtk_box_new(GTK_ORIENTATION_VERTICAL, 4));
    a->status = GTK_LABEL(gtk_label_new(""));
    gtk_label_set_xalign(a->status, 0);
    gtk_label_set_wrap(a->status, TRUE);
    a->content = GTK_BOX(gtk_box_new(GTK_ORIENTATION_VERTICAL, 4));
    gtk_box_append(GTK_BOX(root), title);
    gtk_box_append(GTK_BOX(root), GTK_WIDGET(a->rows));
    gtk_box_append(GTK_BOX(root), GTK_WIDGET(a->status));
    gtk_box_append(GTK_BOX(root), GTK_WIDGET(a->content));
    return root;
}

void mcp_apps_bind(GtkWidget *root, AppController *controller)
{
    Apps *a = apps(root);
    gboolean show = controller && metiq_web_component_engine_available() &&
        app_surface_gate(controller, app_surface_feature(READ)) == SURFACE_OK;
    gtk_widget_set_visible(root, show);
    if (!show || a->controller != controller) dismiss(a, "");
    a->controller = controller;
    const json_t *rows = show ? app_controller_mcp_apps(controller) : NULL;
    if (json_equal(rows, a->rows_snapshot)) return;
    json_decref(a->rows_snapshot);
    a->rows_snapshot = rows ? json_copy((json_t *)rows) : NULL;
    clear(a->rows);
    for (size_t i = 0; i < json_array_size(rows); i++) {
        json_t *row = json_array_get(rows, i);
        if (json_integer_value(json_object_get(row, "expiresAtMs")) <= now_ms()) continue;
        const char *tool = app_string(row, "toolName"), *server = app_string(row, "serverName");
        g_autofree char *label = g_strdup_printf("Open MCP App: %s / %s", server ? server : "", tool ? tool : "");
        GtkWidget *button = gtk_button_new_with_label(label);
        g_object_set_data_full(G_OBJECT(button), "mcp-ref", json_incref(row), unref_json);
        g_signal_connect(button, "clicked", G_CALLBACK(open_app), root);
        gtk_box_append(a->rows, button);
    }
}
