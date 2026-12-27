#include "tenancy.h"
#include "desktop-features.generated.h"

typedef struct {
    GtkWidget *root, *rows, *status, *search, *create;
    char *selected;
    AppController *controller;
    AppFence fence;
    guint64 epoch, revision;
    TenancyCreated created;
    gpointer data;
    gboolean busy;
} Page;

typedef struct {
    GWeakRef target;
    guint64 revision;
    char *id, *agent;
    GtkWidget *entry;
} Request;

static void refresh(Page *);

static void page_free(gpointer data)
{
    Page *p = data;
    g_free(p->selected);
    g_free(p);
}

static Request *request(Page *page, const char *id)
{
    Request *r = g_new0(Request, 1);
    g_weak_ref_init(&r->target, page->root);
    r->revision = page->revision;
    r->id = g_strdup(id);
    return r;
}

static void release(Request *r)
{
    g_weak_ref_clear(&r->target);
    g_free(r->id);
    g_free(r->agent);
    g_free(r);
}

static void release_closure(gpointer data, GClosure *closure G_GNUC_UNUSED) { release(data); }

static Page *current(Request *r, GtkWidget **hold)
{
    *hold = g_weak_ref_get(&r->target);
    Page *page = *hold ? g_object_get_data(G_OBJECT(*hold), "tenancy") : NULL;
    if (!page || !page->controller || page->revision != r->revision) return NULL;
    AppFence fence = app_controller_fence(page->controller);
    return fence.owner == page->fence.owner && fence.generation == page->fence.generation ? page : NULL;
}

static void note(Page *page, const char *message) { gtk_label_set_text(GTK_LABEL(page->status), message); }

static const char *status_text(SurfaceStatus status)
{
    switch (status) {
    case SURFACE_OK: return "";
    case SURFACE_DENIED: return "The daemon denied access";
    case SURFACE_UNAVAILABLE: return "Unavailable on this daemon";
    default: return "The operation could not be confirmed";
    }
}

static GtkWidget *label(GtkBox *box, const char *value)
{
    GtkWidget *widget = gtk_label_new(value);
    gtk_label_set_xalign(GTK_LABEL(widget), 0);
    gtk_label_set_wrap(GTK_LABEL(widget), TRUE);
    gtk_box_append(box, widget);
    return widget;
}

static void call(Page *p, const char *feature, const char *method, json_t *params, SurfaceReply callback, Request *r)
{
    app_surface_call(p->controller, app_surface_feature(feature), method, params, callback, r);
}

static void set_role_reply(SurfaceStatus status, const json_t *value, gpointer data)
{
    Request *r = data;
    g_autoptr(GtkWidget) hold = NULL;
    Page *p = current(r, &hold);
    if (p) {
        p->busy = FALSE;
        if (status == SURFACE_OK && !g_strcmp0(app_string(json_object_get(value, "profile"), "id"), r->id)) refresh(p);
        else note(p, status_text(status == SURFACE_OK ? SURFACE_FAILED : status));
    }
    release(r);
}

static void confirm_role(AdwAlertDialog *dialog G_GNUC_UNUSED, const char *response, Request *r)
{
    g_autoptr(GtkWidget) hold = NULL;
    Page *p = current(r, &hold);
    if (!p || p->busy || (strcmp(response, "save") && strcmp(response, "clear"))) return;
    g_autofree char *role = g_strdup(gtk_editable_get_text(GTK_EDITABLE(r->entry)));
    if (!strcmp(response, "save") && !*g_strstrip(role)) return;
    g_autoptr(json_t) params = json_pack("{s:s,s:o}", "profileId", r->id,
        "role", !strcmp(response, "clear") ? json_null() : json_string(role));
    p->busy = TRUE;
    note(p, "Saving role…");
    call(p, METIQ_DESKTOP_FEATURE_user_roles, METIQ_DESKTOP_METHOD_users_setRole, params, set_role_reply, request(p, r->id));
}

static void edit_role(GtkButton *button, Request *r)
{
    g_autoptr(GtkWidget) hold = NULL;
    Page *p = current(r, &hold);
    if (!p || p->busy) return;
    AdwAlertDialog *dialog = ADW_ALERT_DIALOG(adw_alert_dialog_new("Set User Role",
        "Use a configured role name. Clearing a role can revoke access when role enforcement is enabled."));
    adw_alert_dialog_add_responses(dialog, "cancel", "Cancel", "clear", "Clear Role", "save", "Save", NULL);
    adw_alert_dialog_set_response_appearance(dialog, "clear", ADW_RESPONSE_DESTRUCTIVE);
    adw_alert_dialog_set_close_response(dialog, "cancel");
    Request *confirmation = request(p, r->id);
    confirmation->entry = gtk_entry_new();
    gtk_entry_set_placeholder_text(GTK_ENTRY(confirmation->entry), "Configured role name");
    gtk_accessible_update_property(GTK_ACCESSIBLE(confirmation->entry), GTK_ACCESSIBLE_PROPERTY_LABEL, "Configured role name", -1);
    adw_alert_dialog_set_extra_child(dialog, confirmation->entry);
    g_signal_connect_data(dialog, "response", G_CALLBACK(confirm_role), confirmation, release_closure, 0);
    adw_dialog_present(ADW_DIALOG(dialog), GTK_WIDGET(button));
}

static void users_reply(SurfaceStatus status, const json_t *value, gpointer data)
{
    Request *r = data;
    g_autoptr(GtkWidget) hold = NULL;
    Page *p = current(r, &hold);
    if (p) {
        p->busy = FALSE;
        const json_t *profiles = json_object_get(value, "profiles");
        if (status != SURFACE_OK || !json_is_array(profiles)) note(p, status_text(status == SURFACE_OK ? SURFACE_FAILED : status));
        else {
            note(p, "");
            label(GTK_BOX(p->rows), "Roles limit permissions. Use separate daemons and state directories to isolate mutually untrusted users.");
            if (!json_array_size(profiles)) label(GTK_BOX(p->rows), "No users");
            size_t i; json_t *row;
            json_array_foreach(profiles, i, row) {
                const char *id = app_string(row, "id"), *name = app_string(row, "displayName"), *role = app_string(row, "role");
                if (!id || !*id) continue;
                g_autofree char *description = g_strdup_printf("%s · %s", name ? name : id, role ? role : "No role");
                GtkWidget *line = gtk_box_new(GTK_ORIENTATION_HORIZONTAL, 8);
                gtk_box_append(GTK_BOX(p->rows), line);
                label(GTK_BOX(line), description);
                GtkWidget *button = gtk_button_new_with_mnemonic("_Edit Role…");
                g_autofree char *accessible = g_strdup_printf("Edit role for %s", name ? name : id);
                gtk_accessible_update_property(GTK_ACCESSIBLE(button), GTK_ACCESSIBLE_PROPERTY_LABEL, accessible, -1);
                gtk_box_append(GTK_BOX(line), button);
                g_signal_connect_data(button, "clicked", G_CALLBACK(edit_role), request(p, id), release_closure, 0);
            }
        }
    }
    release(r);
}

static void self_reply(SurfaceStatus status, const json_t *value, gpointer data)
{
    Request *r = data;
    g_autoptr(GtkWidget) hold = NULL;
    Page *p = current(r, &hold);
    if (p) {
        const json_t *profile = json_object_get(value, "profile");
        const char *id = app_string(profile, "id"), *name = app_string(profile, "displayName"), *role = app_string(profile, "role");
        note(p, status_text(status == SURFACE_OK && (!id || !*id) ? SURFACE_FAILED : status));
        if (status == SURFACE_OK && id && *id) {
            g_autofree char *badge = g_strdup_printf("Signed in as %s · %s", name ? name : id, role ? role : "No role");
            label(GTK_BOX(p->rows), badge);
            g_autoptr(GString) scopes = g_string_new("Effective scopes: ");
            const json_t *granted = app_controller_scopes(p->controller);
            size_t i; json_t *scope;
            json_array_foreach(granted, i, scope) {
                const char *text = json_string_value(scope);
                if (text) { if (i) g_string_append(scopes, ", "); g_string_append(scopes, text); }
            }
            label(GTK_BOX(p->rows), scopes->str);
        }
        if (app_surface_gate(p->controller, app_surface_feature(METIQ_DESKTOP_FEATURE_user_roles)) == SURFACE_OK) {
            g_autoptr(json_t) params = json_object();
            call(p, METIQ_DESKTOP_FEATURE_user_roles, METIQ_DESKTOP_METHOD_users_list, params, users_reply, request(p, NULL));
        } else p->busy = FALSE;
    }
    release(r);
}

static void created_reply(SurfaceStatus status, const json_t *value, gpointer data)
{
    Request *r = data;
    g_autoptr(GtkWidget) hold = NULL;
    Page *p = current(r, &hold);
    if (p) {
        p->busy = FALSE;
        if (status == SURFACE_OK && json_is_true(json_object_get(value, "created")) && !g_strcmp0(app_string(value, "key"), r->id)) {
            app_controller_refresh_sessions(p->controller);
            p->created(r->id, r->agent, p->data);
        } else note(p, status_text(status == SURFACE_OK ? SURFACE_FAILED : status));
    }
    release(r);
}

static void agent_clicked(GtkButton *button G_GNUC_UNUSED, Request *r)
{
    g_autoptr(GtkWidget) hold = NULL;
    Page *p = current(r, &hold);
    if (!p || p->busy) return;
    g_free(p->selected);
    p->selected = g_strdup(r->id);
    gtk_widget_set_sensitive(p->create, app_surface_gate(p->controller, app_surface_feature(METIQ_DESKTOP_FEATURE_agent_session_picker)) == SURFACE_OK);
    g_autofree char *selected = g_strdup_printf("Selected agent: %s", p->selected);
    note(p, selected);
}

static void create_clicked(GtkButton *button G_GNUC_UNUSED, Page *p)
{
    if (p->busy || !p->selected || !p->controller) return;
    g_autofree char *key = g_uuid_string_random();
    g_autoptr(json_t) params = json_pack("{s:s,s:s}", "key", key, "agentId", p->selected);
    Request *created = request(p, key);
    created->agent = g_strdup(p->selected);
    p->busy = TRUE;
    note(p, "Creating session…");
    call(p, METIQ_DESKTOP_FEATURE_agent_session_picker, METIQ_DESKTOP_METHOD_sessions_create, params, created_reply, created);
}

static void filter_agents(GtkEditable *search, Page *p)
{
    g_autofree char *needle = g_utf8_casefold(gtk_editable_get_text(search), -1);
    for (GtkWidget *row = gtk_widget_get_first_child(p->rows); row; row = gtk_widget_get_next_sibling(row)) {
        const char *title = g_object_get_data(G_OBJECT(row), "agent-title");
        if (!title) continue;
        g_autofree char *folded = g_utf8_casefold(title, -1);
        gtk_widget_set_visible(row, !*needle || strstr(folded, needle));
    }
}

static void agents_reply(SurfaceStatus status, const json_t *value, gpointer data)
{
    Request *r = data;
    g_autoptr(GtkWidget) hold = NULL;
    Page *p = current(r, &hold);
    if (p) {
        p->busy = FALSE;
        const json_t *agents = json_object_get(value, "agents");
        note(p, status_text(status == SURFACE_OK && !json_is_array(agents) ? SURFACE_FAILED : status));
        if (status == SURFACE_OK && json_is_array(agents)) {
            g_autoptr(GHashTable) seen = g_hash_table_new(g_str_hash, g_str_equal);
            size_t i; json_t *row;
            gboolean allowed = app_surface_gate(p->controller, app_surface_feature(METIQ_DESKTOP_FEATURE_agent_session_picker)) == SURFACE_OK;
            json_array_foreach(agents, i, row) {
                const char *id = app_string(row, "agent_id"), *name = app_string(row, "name");
                if (!id || !*id || !g_hash_table_add(seen, (gpointer)id)) continue;
                char *title = name && *name ? g_strdup_printf("%s (%s)", name, id) : g_strdup(id);
                GtkWidget *button = gtk_button_new_with_label(title);
                g_object_set_data_full(G_OBJECT(button), "agent-title", title, g_free);
                gtk_widget_set_sensitive(button, allowed);
                gtk_box_append(GTK_BOX(p->rows), button);
                g_signal_connect_data(button, "clicked", G_CALLBACK(agent_clicked), request(p, id), release_closure, 0);
            }
            if (!g_hash_table_size(seen)) note(p, "No agents");
            else if (!allowed) note(p, "Creating sessions requires daemon administrator access");
            filter_agents(GTK_EDITABLE(p->search), p);
        }
    }
    release(r);
}

static void refresh(Page *p)
{
    p->revision++;
    g_clear_pointer(&p->selected, g_free);
    if (p->create) gtk_widget_set_sensitive(p->create, FALSE);
    GtkWidget *child;
    while ((child = gtk_widget_get_first_child(p->rows))) gtk_box_remove(GTK_BOX(p->rows), child);
    p->busy = p->controller && app_controller_state(p->controller) == APP_READY;
    if (!p->busy) { note(p, "Connect to a daemon to continue"); return; }
    note(p, "Loading…");
    g_autoptr(json_t) params = json_object();
    if (p->created) call(p, METIQ_DESKTOP_FEATURE_agents_read, METIQ_DESKTOP_METHOD_agents_list, params, agents_reply, request(p, NULL));
    else call(p, METIQ_DESKTOP_FEATURE_user_badge, METIQ_DESKTOP_METHOD_users_self, params, self_reply, request(p, NULL));
}

static void refresh_clicked(GtkButton *button G_GNUC_UNUSED, Page *p) { if (!p->busy) refresh(p); }

GtkWidget *tenancy_page_new(TenancyCreated created, gpointer data)
{
    Page *p = g_new0(Page, 1);
    p->root = gtk_box_new(GTK_ORIENTATION_VERTICAL, 8);
    p->created = created;
    p->data = data;
    g_object_set_data_full(G_OBJECT(p->root), "tenancy", p, page_free);
    label(GTK_BOX(p->root), created ? "Agent for New Session" : "Daemon Identity");
    p->status = label(GTK_BOX(p->root), "");
    if (created) {
        p->search = gtk_search_entry_new();
        gtk_accessible_update_property(GTK_ACCESSIBLE(p->search), GTK_ACCESSIBLE_PROPERTY_LABEL, "Filter agents", -1);
        gtk_box_append(GTK_BOX(p->root), p->search);
        g_signal_connect(p->search, "changed", G_CALLBACK(filter_agents), p);
    }
    p->rows = gtk_box_new(GTK_ORIENTATION_VERTICAL, 6);
    gtk_box_append(GTK_BOX(p->root), p->rows);
    if (created) {
        p->create = gtk_button_new_with_mnemonic("_Create Session");
        gtk_widget_set_sensitive(p->create, FALSE);
        gtk_box_append(GTK_BOX(p->root), p->create);
        g_signal_connect(p->create, "clicked", G_CALLBACK(create_clicked), p);
    }
    GtkWidget *button = gtk_button_new_with_mnemonic("_Refresh");
    gtk_widget_set_halign(button, GTK_ALIGN_START);
    gtk_box_append(GTK_BOX(p->root), button);
    g_signal_connect(button, "clicked", G_CALLBACK(refresh_clicked), p);
    return p->root;
}

void tenancy_bind(GtkWidget *widget, AppController *controller, guint64 epoch)
{
    if (!widget) return;
    Page *p = g_object_get_data(G_OBJECT(widget), "tenancy");
    AppController *ready = controller && app_controller_state(controller) == APP_READY ? controller : NULL;
    AppFence fence = ready ? app_controller_fence(ready) : (AppFence){0};
    if (p->revision && p->epoch == epoch && p->controller == ready &&
        p->fence.owner == fence.owner && p->fence.generation == fence.generation) return;
    p->controller = ready;
    p->fence = fence;
    p->epoch = epoch;
    refresh(p);
}
