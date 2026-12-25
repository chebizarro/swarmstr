#include "inbox-extras.h"
#include "desktop-features.generated.h"
#include <errno.h>
#include <math.h>

typedef enum { PLUGIN, OPERATOR_INPUT, DOMAINS } Domain;
static const struct { const char *feature, *list, *resolve, *rows, *title; } rules[] = {
    [PLUGIN] = {METIQ_DESKTOP_FEATURE_plugin_approvals, METIQ_DESKTOP_METHOD_plugin_approval_list,
                METIQ_DESKTOP_METHOD_plugin_approval_resolve, "approvals", "Plugin Approvals"},
    [OPERATOR_INPUT] = {METIQ_DESKTOP_FEATURE_operator_input, METIQ_DESKTOP_METHOD_operator_input_list,
                        METIQ_DESKTOP_METHOD_operator_input_resolve, "pending", "Operator Input"}
};
typedef struct {
    GtkWidget *host, *rows[DOMAINS], *status[DOMAINS];
    AppController *controller;
    AppFence fence;
    guint64 revision;
} Inbox;
typedef struct {
    GWeakRef host;
    guint64 revision;
    AppFence fence;
    Domain domain;
    json_t *row, *params;
} Request;

static GtkWidget *text(const char *value)
{
    GtkWidget *label = gtk_label_new(value);
    gtk_label_set_xalign(GTK_LABEL(label), 0);
    gtk_label_set_wrap(GTK_LABEL(label), TRUE);
    gtk_label_set_selectable(GTK_LABEL(label), TRUE);
    return label;
}

static Request *request_new(Inbox *inbox, Domain domain, json_t *row)
{
    Request *r = g_new0(Request, 1);
    g_weak_ref_init(&r->host, inbox->host);
    r->revision = inbox->revision;
    r->fence = inbox->fence;
    r->domain = domain;
    r->row = json_incref(row);
    return r;
}

static void request_free(Request *r)
{
    g_weak_ref_clear(&r->host);
    json_decref(r->row);
    json_decref(r->params);
    g_free(r);
}
static void closure_free(gpointer data, GClosure *unused G_GNUC_UNUSED) { request_free(data); }

static Inbox *current(Request *r, GtkWidget **hold)
{
    *hold = g_weak_ref_get(&r->host);
    Inbox *inbox = *hold ? g_object_get_data(G_OBJECT(*hold), "inbox-extras") : NULL;
    return inbox && inbox->controller && r->fence.owner == inbox->fence.owner &&
        r->fence.generation == inbox->fence.generation ? inbox : NULL;
}

static void message(Inbox *inbox, Domain domain, const char *value)
{
    gtk_label_set_text(GTK_LABEL(inbox->status[domain]), value);
}

static gboolean pending(Domain domain, const json_t *row)
{
    const char *id = app_string(row, "id");
    return id && *id && json_integer_value(json_object_get(row, "expiresAtMs")) > g_get_real_time()/1000 &&
        (domain != PLUGIN || !g_strcmp0(app_string(row, "status"), "pending"));
}

static void refresh(Inbox *inbox);

static void resolved(SurfaceStatus status, const json_t *reply, gpointer data)
{
    Request *r = data;
    g_autoptr(GtkWidget) hold = NULL;
    Inbox *inbox = current(r, &hold);
    if (inbox) {
        gboolean ok = status == SURFACE_OK && (r->domain == PLUGIN ?
            !g_strcmp0(app_string(reply, "id"), app_string(r->row, "id")) &&
            !g_strcmp0(app_string(reply, "decision"), app_string(r->params, "decision")) :
            json_is_true(json_object_get(reply, "ok")));
        if (ok) refresh(inbox);
        else message(inbox, r->domain, status == SURFACE_DENIED ? "Permission denied" : "Decision was not confirmed");
    }
    request_free(r);
}

static void checked(SurfaceStatus status, const json_t *reply, gpointer data)
{
    Request *r = data;
    g_autoptr(GtkWidget) hold = NULL;
    Inbox *inbox = current(r, &hold);
    if (inbox && status == SURFACE_OK) {
        size_t i; json_t *row;
        guint exact = 0, total = 0;
        json_array_foreach(json_object_get(reply, rules[r->domain].rows), i, row) {
            if (!pending(r->domain, row) || g_strcmp0(app_string(row, "id"), app_string(r->row, "id"))) continue;
            total++;
            if (json_equal(row, r->row)) exact++;
        }
        if (total == 1 && exact == 1) {
            app_surface_call(inbox->controller, app_surface_feature(rules[r->domain].feature), rules[r->domain].resolve,
                             r->params, resolved, r);
            return;
        }
        message(inbox, r->domain, "This request is no longer current");
    } else if (inbox) message(inbox, r->domain, "Could not check the request");
    request_free(r);
}

static json_t *typed_value(const char *type, const char *value)
{
    if (!strcmp(type, "string")) return json_string(value);
    if (!strcmp(type, "boolean")) {
        if (!strcmp(value, "true")) return json_true();
        if (!strcmp(value, "false")) return json_false();
        return NULL;
    }
    char *end = NULL;
    errno = 0;
    if (!strcmp(type, "integer")) {
        gint64 parsed = g_ascii_strtoll(value, &end, 10);
        return !errno && end != value && !*end ? json_integer(parsed) : NULL;
    }
    double parsed = g_ascii_strtod(value, &end);
    return !errno && end != value && !*end && isfinite(parsed) ? json_real(parsed) : NULL;
}

static void answer(AdwAlertDialog *dialog, const char *response, gpointer data)
{
    if (!strcmp(response, "close")) return;
    Request *binding = data;
    g_autoptr(GtkWidget) hold = NULL;
    Inbox *inbox = current(binding, &hold);
    if (!inbox || !pending(binding->domain, binding->row)) return;
    Request *r = request_new(inbox, binding->domain, binding->row);
    r->params = json_pack("{s:s,s:s}", "id", app_string(r->row, "id"), r->domain == PLUGIN ? "decision" : "action", response);
    GtkWidget *form = g_object_get_data(G_OBJECT(dialog), "form");
    if (form && !strcmp(response, "accept")) {
        g_autoptr(json_t) content = json_object();
        for (GtkWidget *entry = gtk_widget_get_first_child(form); entry; entry = gtk_widget_get_next_sibling(entry)) {
            const char *field = g_object_get_data(G_OBJECT(entry), "field");
            if (!field) continue;
            const char *value = gtk_editable_get_text(GTK_EDITABLE(entry));
            const char *type = g_object_get_data(G_OBJECT(entry), "type");
            if (*value || (!strcmp(type, "string") && g_object_get_data(G_OBJECT(entry), "required"))) {
                json_t *typed = typed_value(type, value);
                if (!typed) { request_free(r); message(inbox, binding->domain, "Enter a valid answer"); return; }
                json_object_set_new(content, field, typed);
            }
            gtk_editable_set_text(GTK_EDITABLE(entry), "");
        }
        json_object_set(r->params, "content", content);
    }
    g_autoptr(json_t) args = json_object();
    app_surface_call(inbox->controller, app_surface_feature(rules[r->domain].feature), rules[r->domain].list, args, checked, r);
}

static void review(GtkButton *button G_GNUC_UNUSED, gpointer data)
{
    Request *r = data;
    g_autoptr(GtkWidget) hold = NULL;
    Inbox *inbox = current(r, &hold);
    if (!inbox || !pending(r->domain, r->row)) return;
    const char *body = app_string(r->row, r->domain == PLUGIN ? "reason" : "message");
    AdwDialog *dialog = adw_alert_dialog_new(rules[r->domain].title, body);
    adw_alert_dialog_add_response(ADW_ALERT_DIALOG(dialog), "close", "Close");
    adw_alert_dialog_set_close_response(ADW_ALERT_DIALOG(dialog), "close");
    GtkWidget *box = gtk_box_new(GTK_ORIENTATION_VERTICAL, 6);
    const char *target = app_string(r->row, r->domain == PLUGIN ? "pluginId" : "server");
    if (target) gtk_box_append(GTK_BOX(box), text(target));
    const char *operation = app_string(r->row, r->domain == PLUGIN ? "action" : "tool");
    if (operation) gtk_box_append(GTK_BOX(box), text(operation));
    const char *kind = app_string(r->row, "kind"), *mode = app_string(r->row, "mode");
    gboolean supported = r->domain == PLUGIN || !g_strcmp0(kind, "skill-warning");
    if (r->domain == OPERATOR_INPUT && !g_strcmp0(kind, "mcp-elicitation")) {
        if (!g_strcmp0(mode, "url")) {
            supported = TRUE;
            gtk_box_append(GTK_BOX(box), text(app_string(r->row, "url")));
        } else if (!g_strcmp0(mode, "form")) {
            const json_t *schema = json_object_get(r->row, "schema");
            const json_t *fields = json_object_get(schema, "properties");
            const json_t *required = json_object_get(schema, "required");
            supported = json_object_size(fields) <= 32;
            const char *key; json_t *property;
            json_object_foreach(fields, key, property) {
                const char *type = app_string(property, "type");
                if (!type || !g_strv_contains((const char *const[]){"string", "boolean", "number", "integer", NULL}, type)) {
                    supported = FALSE; break;
                }
                gboolean secure = json_is_true(json_object_get(property, "writeOnly")) || !g_strcmp0(app_string(property, "format"), "password");
                GtkWidget *entry = secure ? gtk_password_entry_new() : gtk_entry_new();
                gtk_accessible_update_property(GTK_ACCESSIBLE(entry), GTK_ACCESSIBLE_PROPERTY_LABEL, key, -1);
                gtk_box_append(GTK_BOX(box), text(key));
                gtk_box_append(GTK_BOX(box), entry);
                g_object_set_data_full(G_OBJECT(entry), "field", g_strdup(key), g_free);
                g_object_set_data_full(G_OBJECT(entry), "type", g_strdup(type), g_free);
                if (app_contains(required, key)) g_object_set_data(G_OBJECT(entry), "required", GINT_TO_POINTER(1));
            }
            if (supported) g_object_set_data(G_OBJECT(dialog), "form", box);
        }
    }
    if (!supported) gtk_box_append(GTK_BOX(box), text("This request type is unavailable"));
    else if (r->domain == PLUGIN)
        adw_alert_dialog_add_responses(ADW_ALERT_DIALOG(dialog), "deny", "Deny", "approve", "Approve", NULL);
    else
        adw_alert_dialog_add_responses(ADW_ALERT_DIALOG(dialog), "cancel", "Cancel Request", "decline", "Decline", "accept", "Accept", NULL);
    adw_alert_dialog_set_extra_child(ADW_ALERT_DIALOG(dialog), box);
    g_signal_connect_data(dialog, "response", G_CALLBACK(answer), request_new(inbox, r->domain, r->row), closure_free, 0);
    adw_dialog_present(dialog, hold);
}

static void listed(SurfaceStatus status, const json_t *reply, gpointer data)
{
    Request *r = data;
    g_autoptr(GtkWidget) hold = NULL;
    Inbox *inbox = current(r, &hold);
    if (inbox && r->revision == inbox->revision) {
        const json_t *rows = json_object_get(reply, rules[r->domain].rows);
        message(inbox, r->domain, status == SURFACE_DENIED ? "Permission denied" : status == SURFACE_UNAVAILABLE ?
            "Unavailable on this daemon" : status == SURFACE_OK && json_is_array(rows) ? "No pending requests" : "Could not load requests");
        size_t i; json_t *row;
        g_autoptr(GHashTable) known = g_hash_table_new(g_str_hash, g_str_equal);
        json_array_foreach(rows, i, row) {
            if (!pending(r->domain, row) || !g_hash_table_add(known, (gpointer)app_string(row, "id"))) continue;
            GtkWidget *button = gtk_button_new_with_mnemonic("_Review Request…");
            gtk_box_append(GTK_BOX(inbox->rows[r->domain]), text(app_string(row, r->domain == PLUGIN ? "pluginId" : "message")));
            gtk_box_append(GTK_BOX(inbox->rows[r->domain]), button);
            g_signal_connect_data(button, "clicked", G_CALLBACK(review), request_new(inbox, r->domain, row), closure_free, 0);
            message(inbox, r->domain, "");
        }
    }
    request_free(r);
}

static void refresh(Inbox *inbox)
{
    inbox->revision++;
    for (guint i = 0; i < DOMAINS; ++i) {
        GtkWidget *child;
        while ((child = gtk_widget_get_first_child(inbox->rows[i]))) gtk_box_remove(GTK_BOX(inbox->rows[i]), child);
        message(inbox, i, inbox->controller ? "Loading…" : "Connect to the daemon to review requests");
        if (inbox->controller) {
            g_autoptr(json_t) args = json_object();
            app_surface_call(inbox->controller, app_surface_feature(rules[i].feature), rules[i].list, args, listed, request_new(inbox, i, NULL));
        }
    }
}

void inbox_extras_bind(GtkWidget *host, AppController *controller, AppChange change)
{
    if (!host) return;
    Inbox *inbox = g_object_get_data(G_OBJECT(host), "inbox-extras");
    if (!inbox) {
        inbox = g_new0(Inbox, 1);
        inbox->host = host;
        for (guint i = 0; i < DOMAINS; ++i) {
            GtkWidget *header = text(rules[i].title);
            gtk_widget_add_css_class(header, "heading");
            gtk_box_append(GTK_BOX(host), header);
            inbox->status[i] = text(NULL);
            inbox->rows[i] = gtk_box_new(GTK_ORIENTATION_VERTICAL, 4);
            gtk_box_append(GTK_BOX(host), inbox->status[i]);
            gtk_box_append(GTK_BOX(host), inbox->rows[i]);
        }
        g_object_set_data_full(G_OBJECT(host), "inbox-extras", inbox, g_free);
    }
    if (controller && app_controller_state(controller) != APP_READY) controller = NULL;
    AppFence fence = controller ? app_controller_fence(controller) : (AppFence){0};
    if (inbox->controller != controller || inbox->fence.owner != fence.owner || inbox->fence.generation != fence.generation || change == APP_INBOX_CHANGED) {
        inbox->controller = controller; inbox->fence = fence;
        refresh(inbox);
    }
}
