#include "tasks.h"
#include "canvas.h"
#include "settings.h"

typedef enum { TASKS, PLANS, SUBAGENTS, BOARDS, SUGGESTIONS } Tab;
typedef enum { LIST, DETAIL, PLAN, BOARD, SUGGEST, SUBAGENT_LIST, CREATE, EDIT, CANCEL, RESUME, ACCEPT, DISMISS, STEER, STOP, BOARD_ACTION, BOARD_GRANT, BOARD_DATA } Op;
static const struct { const char *feature, *method; } rules[] = {
    [LIST] = {METIQ_DESKTOP_FEATURE_task_read, METIQ_DESKTOP_METHOD_tasks_list},
    [DETAIL] = {METIQ_DESKTOP_FEATURE_task_read, METIQ_DESKTOP_METHOD_tasks_get},
    [PLAN] = {METIQ_DESKTOP_FEATURE_plan_read, METIQ_DESKTOP_METHOD_plans_get},
    [BOARD] = {METIQ_DESKTOP_FEATURE_board_read, METIQ_DESKTOP_METHOD_board_get},
    [SUGGEST] = {METIQ_DESKTOP_FEATURE_task_suggestions, METIQ_DESKTOP_METHOD_taskSuggestions_list},
    [CREATE] = {METIQ_DESKTOP_FEATURE_task_actions, METIQ_DESKTOP_METHOD_tasks_create},
    [EDIT] = {METIQ_DESKTOP_FEATURE_task_edit, METIQ_DESKTOP_METHOD_tasks_update},
    [CANCEL] = {METIQ_DESKTOP_FEATURE_task_actions, METIQ_DESKTOP_METHOD_tasks_cancel},
    [RESUME] = {METIQ_DESKTOP_FEATURE_task_actions, METIQ_DESKTOP_METHOD_tasks_resume},
    [ACCEPT] = {METIQ_DESKTOP_FEATURE_task_suggestions, METIQ_DESKTOP_METHOD_taskSuggestions_accept},
    [DISMISS] = {METIQ_DESKTOP_FEATURE_task_suggestions, METIQ_DESKTOP_METHOD_taskSuggestions_dismiss},
    [SUBAGENT_LIST] = {METIQ_DESKTOP_FEATURE_subagent_read, METIQ_DESKTOP_METHOD_subagents_list},
    [STEER] = {METIQ_DESKTOP_FEATURE_subagent_controls, METIQ_DESKTOP_METHOD_subagents_steer},
    [STOP] = {METIQ_DESKTOP_FEATURE_subagent_controls, METIQ_DESKTOP_METHOD_subagents_stop},
    [BOARD_ACTION] = {METIQ_DESKTOP_FEATURE_board_native_action, METIQ_DESKTOP_METHOD_board_action},
    [BOARD_GRANT] = {METIQ_DESKTOP_FEATURE_board_native_grant, METIQ_DESKTOP_METHOD_board_widget_grant},
    [BOARD_DATA] = {METIQ_DESKTOP_FEATURE_board_native_data, METIQ_DESKTOP_METHOD_board_data_read}
};

typedef struct {
    GtkWidget *root, *tabs, *lookup, *entry, *notice, *list, *detail, *new_task;
    AppController *c, *bound;
    AppFence fence;
    guint binding, selection, board_epoch;
    gboolean reading, dirty, writing;
    char *id, *plan, *board, *subagent_parent;
    GPtrArray *order;
    json_t *inventory, *agents;
} Page;

typedef struct { GWeakRef root; guint binding, selection, board_epoch; Op op; } Request;
typedef struct { Page *page; Op op; char *id; json_t *task; guint board_epoch; } Action;
typedef struct { Request *request; gchar *id; json_t *task; GtkWidget *title, *instructions, *urgent; } Editor;

static void load(Page *);
static void render_order(Page *);
static void send(Page *, Op, json_t *);

static gint index_of(GPtrArray *ids, const char *id)
{
    guint i = 0;
    return g_ptr_array_find_with_equal_func(ids, id, g_str_equal, &i) ? (gint)i : -1;
}

void task_visual_order_reconcile(GPtrArray *ids, const json_t *tasks)
{
    g_autoptr(GHashTable) present = g_hash_table_new(g_str_hash, g_str_equal);
    size_t i; json_t *task;
    json_array_foreach(tasks, i, task) {
        const char *id = app_string(task, "task_id");
        if (id && *id) g_hash_table_add(present, (gpointer)id);
    }
    for (guint j = ids->len; j > 0; j--)
        if (!g_hash_table_contains(present, ids->pdata[j-1])) g_ptr_array_remove_index(ids, j-1);
    json_array_foreach(tasks, i, task) {
        const char *id = app_string(task, "task_id");
        if (id && *id && index_of(ids, id) < 0) g_ptr_array_add(ids, g_strdup(id));
    }
}

void task_visual_order_move(GPtrArray *ids, const char *id, int delta)
{
    gint at = index_of(ids, id);
    if (at < 0 || (delta != -1 && delta != 1) || at + delta < 0 || (guint)(at + delta) >= ids->len) return;
    gpointer row = ids->pdata[at];
    ids->pdata[at] = ids->pdata[at + delta];
    ids->pdata[at + delta] = row;
}

static GtkWidget *text(const char *value)
{
    GtkWidget *widget = gtk_label_new(value);
    gtk_label_set_xalign(GTK_LABEL(widget), 0);
    gtk_label_set_wrap(GTK_LABEL(widget), TRUE);
    gtk_label_set_selectable(GTK_LABEL(widget), TRUE);
    return widget;
}

static void clear(GtkWidget *box)
{
    while (gtk_widget_get_first_child(box)) gtk_box_remove(GTK_BOX(box), gtk_widget_get_first_child(box));
}

static void add_text(GtkWidget *box, const char *value)
{
    gtk_box_append(GTK_BOX(box), text(value));
}

static Tab active(Page *p) { return gtk_drop_down_get_selected(GTK_DROP_DOWN(p->tabs)); }
static gboolean allowed(Page *p, Op op)
{
    if ((op == LIST || op == EDIT) && app_controller_offline_editor(p->c)) return TRUE;
    return p->c && app_controller_state(p->c) == APP_READY &&
        app_surface_gate(p->c, app_surface_feature(rules[op].feature)) == SURFACE_OK;
}

static Request *request(Page *p, Op op)
{
    Request *r = g_new0(Request, 1);
    r->op = op; r->binding = p->binding; r->selection = p->selection; r->board_epoch = p->board_epoch;
    g_weak_ref_init(&r->root, p->root);
    return r;
}
static void request_free(Request *r) { g_weak_ref_clear(&r->root); g_free(r); }

static void done(SurfaceStatus, const json_t *, gpointer);

static void editor_free(gpointer data)
{
    Editor *e = data;
    request_free(e->request); json_decref(e->task); g_free(e->id); g_free(e);
}

static void confirm_response(AdwAlertDialog *dialog, const char *response, gpointer data)
{
    Editor *e = data;
    g_autoptr(GtkWidget) root = g_weak_ref_get(&e->request->root);
    Page *p = root ? g_object_get_data(G_OBJECT(root), "tasks") : NULL;
    Op op = e->request->op;
    if (!p || e->request->binding != p->binding || e->request->selection != p->selection ||
        p->writing || !allowed(p, op) || g_strcmp0(response, "confirm")) return;
    if (op == BOARD_GRANT) {
        if (e->request->board_epoch == p->board_epoch && !p->reading && active(p) == BOARDS)
            send(p, op, e->task);
        return;
    }
    if (op == STEER || op == STOP) {
        const char *parent = app_string(e->task, "parent_session_id");
        json_t *generation = json_object_get(e->task, "generation");
        if (!e->id || !parent || g_strcmp0(parent, p->subagent_parent) ||
            !json_is_integer(generation) || json_integer_value(generation) <= 0) return;
        g_autoptr(json_t) args = json_pack("{s:s,s:s,s:O}", "parent_session_id", parent, "run_id", e->id, "generation", generation);
        if (op == STEER) {
            g_autofree char *text = g_strstrip(g_strdup(gtk_editable_get_text(GTK_EDITABLE(e->instructions))));
            if (!*text || strlen(text) > 65536) {
                gtk_label_set_text(GTK_LABEL(p->notice), "Enter a steering message");
                return;
            }
            json_object_set_new(args, "text", json_string(text));
            json_object_set_new(args, "priority", json_string(gtk_check_button_get_active(GTK_CHECK_BUTTON(e->urgent)) ? "urgent" : "normal"));
        }
        send(p, op, args);
        return;
    }
    if (op == CANCEL) {
        g_autoptr(json_t) args = json_pack("{s:s}", "task_id", e->id);
        send(p, CANCEL, args);
        return;
    }
    g_autofree char *title = g_strstrip(g_strdup(gtk_editable_get_text(GTK_EDITABLE(e->title))));
    g_autofree char *instructions = g_strstrip(g_strdup(gtk_editable_get_text(GTK_EDITABLE(e->instructions))));
    if (!*title || !*instructions) {
        gtk_label_set_text(GTK_LABEL(p->notice), "Title and instructions are required");
        return;
    }
    g_autoptr(json_t) fields = json_pack("{s:s,s:s}", "title", title, "instructions", instructions);
    if (op == CREATE) {
        g_autoptr(json_t) args = json_pack("{s:O}", "task", fields);
        send(p, CREATE, args);
    } else {
        if (!g_strcmp0(title, app_string(e->task, "title"))) json_object_del(fields, "title");
        if (!g_strcmp0(instructions, app_string(e->task, "instructions"))) json_object_del(fields, "instructions");
        if (!json_object_size(fields)) return;
        p->writing = TRUE;
        gtk_widget_set_sensitive(p->root, FALSE);
        app_controller_save_task(p->c, e->task, fields, done, request(p, EDIT));
    }
    (void)dialog;
}

static void show_editor(Page *p, Op op, json_t *task, const char *id)
{
    gboolean destructive = op == CANCEL || op == STOP;
    AdwAlertDialog *confirm = ADW_ALERT_DIALOG(adw_alert_dialog_new(
        op == STOP ? "Stop this subagent?" : op == STEER ? "Steer Subagent" :
        op == CANCEL ? "Cancel this task?" : op == CREATE ? "New Task" : "Edit Task", NULL));
    adw_alert_dialog_add_responses(confirm, "close", op == STOP ? "Keep Running" : op == CANCEL ? "Keep Task" : "Cancel",
        "confirm", op == STOP ? "Stop Subagent" : op == STEER ? "Send" : op == CANCEL ? "Cancel Task" : "Save", NULL);
    adw_alert_dialog_set_close_response(confirm, "close");
    adw_alert_dialog_set_default_response(confirm, destructive ? "close" : "confirm");
    adw_alert_dialog_set_response_appearance(confirm, "confirm", destructive ? ADW_RESPONSE_DESTRUCTIVE : ADW_RESPONSE_SUGGESTED);
    Editor *e = g_new0(Editor, 1);
    e->request = request(p, op); e->id = g_strdup(id); e->task = json_incref(task);
    if (op == STEER) {
        GtkWidget *fields = gtk_box_new(GTK_ORIENTATION_VERTICAL, 6);
        GtkWidget *form = gtk_list_box_new();
        gtk_list_box_set_selection_mode(GTK_LIST_BOX(form), GTK_SELECTION_NONE);
        gtk_widget_add_css_class(form, "boxed-list");
        e->instructions = adw_entry_row_new();
        adw_preferences_row_set_title(ADW_PREFERENCES_ROW(e->instructions), "Steering Message");
        gtk_list_box_append(GTK_LIST_BOX(form), e->instructions);
        gtk_box_append(GTK_BOX(fields), form);
        e->urgent = gtk_check_button_new_with_label("Urgent");
        gtk_check_button_set_active(GTK_CHECK_BUTTON(e->urgent), TRUE);
        gtk_box_append(GTK_BOX(fields), e->urgent);
        adw_alert_dialog_set_extra_child(confirm, fields);
    } else if (!destructive) {
        GtkWidget *fields = gtk_list_box_new();
        gtk_list_box_set_selection_mode(GTK_LIST_BOX(fields), GTK_SELECTION_NONE);
        gtk_widget_add_css_class(fields, "boxed-list");
        e->title = adw_entry_row_new();
        e->instructions = adw_entry_row_new();
        adw_preferences_row_set_title(ADW_PREFERENCES_ROW(e->title), "Title");
        adw_preferences_row_set_title(ADW_PREFERENCES_ROW(e->instructions), "Instructions");
        if (app_string(task, "title")) gtk_editable_set_text(GTK_EDITABLE(e->title), app_string(task, "title"));
        if (app_string(task, "instructions")) gtk_editable_set_text(GTK_EDITABLE(e->instructions), app_string(task, "instructions"));
        gtk_list_box_append(GTK_LIST_BOX(fields), e->title);
        gtk_list_box_append(GTK_LIST_BOX(fields), e->instructions);
        adw_alert_dialog_set_extra_child(confirm, fields);
    }
    g_object_set_data_full(G_OBJECT(confirm), "editor", e, editor_free);
    g_signal_connect(confirm, "response", G_CALLBACK(confirm_response), e);
    adw_dialog_present(ADW_DIALOG(confirm), p->root);
}

static void action_free(gpointer data)
{
    Action *a = data; g_free(a->id); json_decref(a->task); g_free(a);
}

static void clicked(GtkButton *button, gpointer data)
{
    Action *a = data; Page *p = a->page;
    if (p->writing || !allowed(p, a->op)) return;
    switch (a->op) {
    case LIST:
        g_free(p->id); p->id = g_strdup(a->id); p->selection++;
        clear(p->detail); load(p);
        break;
    case BOARD_ACTION:
        if (a->task && a->board_epoch == p->board_epoch && !p->reading && active(p) == BOARDS)
            send(p, BOARD_ACTION, a->task);
        break;
    case BOARD_GRANT: {
        if (a->board_epoch != p->board_epoch || p->reading || active(p) != BOARDS) break;
        gboolean revoke = !g_strcmp0(app_string(a->task, "decision"), "rejected");
        AdwAlertDialog *dialog = ADW_ALERT_DIALOG(adw_alert_dialog_new(
            revoke ? "Revoke Widget Access?" : "Allow Widget Access?", a->id));
        adw_alert_dialog_add_responses(dialog, "close", "Cancel", "confirm",
            revoke ? "Revoke Access" : "Grant Access", NULL);
        adw_alert_dialog_set_close_response(dialog, "close");
        adw_alert_dialog_set_default_response(dialog, "close");
        Editor *e = g_new0(Editor, 1);
        e->request = request(p, BOARD_GRANT);
        e->task = json_incref(a->task);
        g_object_set_data_full(G_OBJECT(dialog), "editor", e, editor_free);
        g_signal_connect(dialog, "response", G_CALLBACK(confirm_response), e);
        adw_dialog_present(ADW_DIALOG(dialog), p->root);
        break;
    }
    case CREATE: case EDIT: case CANCEL: case STEER: case STOP: show_editor(p, a->op, a->task, a->id); break;
    case PLAN: case BOARD: case SUBAGENT_LIST: {
        char **selector = a->op == PLAN ? &p->plan : a->op == SUBAGENT_LIST ? &p->subagent_parent : &p->board;
        g_free(*selector); *selector = g_strdup(a->id);
        gtk_drop_down_set_selected(GTK_DROP_DOWN(p->tabs), a->op == PLAN ? PLANS : a->op == SUBAGENT_LIST ? SUBAGENTS : BOARDS);
        break;
    }
    default: {
        g_autoptr(json_t) args = json_pack("{s:s}", a->op == ACCEPT || a->op == DISMISS ? "taskId" : "task_id", a->id);
        send(p, a->op, args);
        break;
    }
    }
    (void)button;
}

static GtkWidget *action(Page *p, GtkWidget *box, const char *caption, Op op, const char *id, json_t *task)
{
    GtkWidget *button = gtk_button_new_with_label(caption);
    Action *a = g_new0(Action, 1);
    *a = (Action){p, op, g_strdup(id), json_incref(task), p->board_epoch};
    g_object_set_data_full(G_OBJECT(button), "action", a, action_free);
    g_signal_connect(button, "clicked", G_CALLBACK(clicked), a);
    gtk_widget_set_halign(button, GTK_ALIGN_START);
    gtk_box_append(GTK_BOX(box), button);
    return button;
}

static void move_clicked(GtkButton *button, gpointer data)
{
    Page *p = data;
    task_visual_order_move(p->order, g_object_get_data(G_OBJECT(button), "id"),
        GPOINTER_TO_INT(g_object_get_data(G_OBJECT(button), "delta")));
    render_order(p);
}

static void render_order(Page *p)
{
    clear(p->list);
    if (!p->order->len) add_text(p->list, "No tasks");
    for (guint i = 0; i < p->order->len; i++) {
        const char *id = p->order->pdata[i];
        json_t *task = json_object_get(p->inventory, id);
        GtkWidget *line = gtk_box_new(GTK_ORIENTATION_HORIZONTAL, 6);
        const char *title = app_string(task, "title") ?: id;
        action(p, line, title, LIST, id, NULL);
        const MetiqDesktopFeatureRule *local = app_surface_feature(METIQ_DESKTOP_FEATURE_task_order);
        if (local && !g_strcmp0(local->grant_predicate, "local"))
            for (int delta = -1; delta <= 1; delta += 2) {
                GtkWidget *move = gtk_button_new_from_icon_name(delta < 0 ? "go-up-symbolic" : "go-down-symbolic");
                g_autofree char *name = g_strdup_printf("Move %s %s", title, delta < 0 ? "up" : "down");
                gtk_accessible_update_property(GTK_ACCESSIBLE(move), GTK_ACCESSIBLE_PROPERTY_LABEL, name, -1);
                gtk_widget_set_sensitive(move, delta < 0 ? i > 0 : i + 1 < p->order->len);
                g_object_set_data_full(G_OBJECT(move), "id", g_strdup(id), g_free);
                g_object_set_data(G_OBJECT(move), "delta", GINT_TO_POINTER(delta));
                g_signal_connect(move, "clicked", G_CALLBACK(move_clicked), p);
                gtk_box_append(GTK_BOX(line), move);
            }
        gtk_box_append(GTK_BOX(p->list), line);
    }
}

static gboolean status_in(const char *status, const char * const *states)
{
    return status && g_strv_contains(states, status);
}

static void render_detail(Page *p, const json_t *payload)
{
    clear(p->detail);
    json_t *task = json_object_get(payload, "task");
    const char *id = app_string(task, "task_id"), *status = app_string(task, "status");
    if (!id || g_strcmp0(id, p->id)) return;
    add_text(p->detail, app_string(task, "title"));
    pending_edit_field(p->detail, p->c, id, "title", "Title");
    add_text(p->detail, app_string(task, "instructions"));
    pending_edit_field(p->detail, p->c, id, "instructions", "Instructions");
    g_autofree char *metadata = g_strdup_printf("Status: %s · Agent: %s · Authority: %s", status ?: "Unknown",
        app_string(task, "assigned_agent") ?: "Unassigned",
        app_string(json_object_get(task, "authority"), "autonomy_mode") ?: "Not specified");
    add_text(p->detail, metadata);
    const char *agent = app_string(task, "assigned_agent");
    if (agent && app_controller_offline_editor(p->c) && !json_object_get(p->agents, agent))
        add_text(p->detail, "Assigned agent is not in the saved catalog");
    g_autoptr(GString) dependencies = g_string_new("Dependencies:");
    size_t i; json_t *item;
    json_array_foreach(json_object_get(task, "dependencies"), i, item)
        if (json_is_string(item)) g_string_append_printf(dependencies, " %s", json_string_value(item));
    add_text(p->detail, dependencies->str);
    json_array_foreach(json_object_get(payload, "runs"), i, item) {
        g_autofree char *run = g_strdup_printf("%s · %s", app_string(item, "run_id") ?: "Attempt", app_string(item, "status") ?: "Unknown");
        add_text(p->detail, run);
    }
    if (allowed(p, PLAN) && app_string(task, "plan_id")) action(p, p->detail, "View Plan", PLAN, app_string(task, "plan_id"), NULL);
    if (allowed(p, BOARD) && app_string(task, "session_id")) action(p, p->detail, "View Board", BOARD, app_string(task, "session_id"), NULL);
    if (allowed(p, SUBAGENT_LIST) && app_string(task, "session_id")) action(p, p->detail, "View Subagents", SUBAGENT_LIST, app_string(task, "session_id"), NULL);
    const char *current_run = app_string(task, "current_run_id");
    if (allowed(p, EDIT) && (!current_run || !*current_run) && status_in(status, (const char *[]){"pending","planned","ready","blocked",NULL})) action(p, p->detail, "Edit Task…", EDIT, id, task);
    if (allowed(p, RESUME) && status_in(status, (const char *[]){"pending","planned","ready","blocked","failed",NULL})) action(p, p->detail, "Resume Task", RESUME, id, NULL);
    if (allowed(p, CANCEL) && !status_in(status, (const char *[]){"cancelled","completed",NULL})) action(p, p->detail, "Cancel Task…", CANCEL, id, NULL);
}

static void save_agents(SurfaceStatus status, const json_t *payload, gpointer data)
{
    Request *r = data;
    g_autoptr(GtkWidget) root = g_weak_ref_get(&r->root);
    Page *p = root ? g_object_get_data(G_OBJECT(root), "tasks") : NULL;
    if (p && p->binding == r->binding && status == SURFACE_OK) {
        g_autoptr(json_t) saved = json_object();
        size_t i; json_t *row;
        json_array_foreach(json_object_get(payload, "agents"), i, row) {
            const char *id = app_string(row, "agent_id");
            if (id) json_object_set_new(saved, id, json_true());
        }
        g_autoptr(json_t) args = json_pack("{s:i,s:O}", "kind", METIQ_CACHE_AGENTS, "projection", saved);
        app_controller_edit(p->c, EDIT_SNAPSHOT_SAVE, args, NULL, NULL);
    }
    request_free(r);
}

static void board_binding_done(SurfaceStatus status, const json_t *payload, gpointer data)
{
    GWeakRef *label = data;
    g_autoptr(GtkWidget) target = g_weak_ref_get(label);
    g_weak_ref_clear(label);
    g_free(label);
    if (!target) return;
    json_t *value = json_object_get(payload, "result");
    g_autofree char *dump = value && !json_is_string(value) ? json_dumps(value, JSON_ENCODE_ANY | JSON_COMPACT) : NULL;
    gtk_label_set_text(GTK_LABEL(target), status == SURFACE_OK ?
        (json_string_value(value) ?: dump ?: "No binding result") :
        status == SURFACE_DENIED ? "Access denied" : "Could not read binding");
}

static void render_native_card(Page *p, GtkWidget *box, json_t *row)
{
    json_t *descriptor = json_object_get(row, "nativeDescriptor");
    const char *state = app_string(row, "grantState");
    gboolean granted = !g_strcmp0(state, "granted");
    gboolean pending = !g_strcmp0(state, "pending");
    const char *ticket = granted ? app_string(row, "viewTicket") : NULL;
    const char *description = app_string(descriptor, "description");
    if (description && *description) add_text(box, description);
    json_t *bindings = json_object_get(descriptor, "dataBindings");
    json_t *actions = json_object_get(descriptor, "actionVerbs");
    if (!ticket && (json_array_size(bindings) || json_array_size(actions)))
        add_text(box, !g_strcmp0(state, "rejected") ? "Access was denied or revoked" : "This widget requires approval");

    size_t i; json_t *item;
    if (ticket && json_array_size(bindings)) {
        if (!allowed(p, BOARD_DATA)) add_text(box, "Bound data is unavailable with the current permissions or daemon");
        else json_array_foreach(bindings, i, item) {
            const char *id = json_string_value(item);
            if (!id || !*id) continue;
            add_text(box, id);
            GtkWidget *label = text("Loading…");
            gtk_box_append(GTK_BOX(box), label);
            GWeakRef *target = g_new0(GWeakRef, 1);
            g_weak_ref_init(target, label);
            g_autoptr(json_t) args = json_pack("{s:s,s:s}", "ticket", ticket, "bindingId", id);
            app_surface_call(p->c, app_surface_feature(rules[BOARD_DATA].feature), rules[BOARD_DATA].method,
                             args, board_binding_done, target);
        }
    }
    gboolean can_act = allowed(p, BOARD_ACTION);
    if (!can_act && json_array_size(actions))
        add_text(box, "Actions are unavailable with the current permissions or daemon");
    json_array_foreach(actions, i, item) {
        const char *id = json_string_value(item);
        if (!id || !*id) continue;
        g_autoptr(json_t) args = ticket ? json_pack("{s:s,s:s}", "ticket", ticket, "action", id) : NULL;
        gtk_widget_set_sensitive(action(p, box, id, BOARD_ACTION, NULL, args), ticket && can_act);
    }
    const char *name = app_string(row, "name"), *instance = app_string(row, "instanceId");
    json_t *revision = json_object_get(row, "revision");
    if ((pending || granted) && name && instance && json_is_integer(revision)) {
        g_autoptr(GString) summary = g_string_new(NULL);
        json_array_foreach(json_object_get(row, "declaredSummary"), i, item) {
            const char *line = json_string_value(item);
            if (line) g_string_append_printf(summary, "%s%s", summary->len ? "\n" : "", line);
        }
        g_autoptr(json_t) args = json_pack("{s:s,s:s,s:O,s:s,s:s}", "sessionKey", p->board, "name", name,
            "revision", revision, "instance_id", instance, "decision", granted ? "rejected" : "granted");
        gboolean can_grant = allowed(p, BOARD_GRANT);
        gtk_widget_set_sensitive(action(p, box, granted ? "Revoke Access" : "Review Access",
            BOARD_GRANT, summary->str, args), can_grant);
        if (!can_grant) add_text(box, "Only an operator with approval permission can change access");
    }
}

static void render(Page *p, Op op, const json_t *payload)
{
    json_t *row; size_t i;
    switch (op) {
    case LIST: {
        json_t *rows = json_object_get(payload, "tasks");
        if (app_controller_state(p->c) == APP_READY && app_controller_offline_storage(p->c) && json_is_array(rows)) {
            g_autoptr(json_t) saved = json_array();
            json_array_foreach(rows, i, row) {
                if (i == 500) break;
                if (!app_string(row, "task_id")) continue;
                json_t *safe = json_object();
                const char *fields[] = {"task_id", "title", "instructions", "revision", "status", "current_run_id", "assigned_agent", "dependencies", NULL};
                for (guint index = 0; fields[index]; index++) {
                    json_t *v = json_object_get(row, fields[index]);
                    if (v) json_object_set(safe, fields[index], v);
                }
                json_array_append_new(saved, safe);
            }
            g_autoptr(json_t) projection = json_pack("{s:O}", "tasks", saved);
            g_autoptr(json_t) args = json_pack("{s:i,s:O}", "kind", METIQ_CACHE_TASKS, "projection", projection);
            app_controller_edit(p->c, EDIT_SNAPSHOT_SAVE, args, NULL, NULL);
            g_autoptr(json_t) empty = json_object();
            app_surface_call(p->c, app_surface_feature(METIQ_DESKTOP_FEATURE_agents_read), METIQ_DESKTOP_METHOD_agents_list,
                empty, save_agents, request(p, LIST));
        }
        task_visual_order_reconcile(p->order, rows);
        json_object_clear(p->inventory);
        json_array_foreach(rows, i, row) {
            const char *id = app_string(row, "task_id");
            if (id && *id && !json_object_get(p->inventory, id)) json_object_set(p->inventory, id, row);
        }
        render_order(p);
        if (p->id && json_object_get(p->inventory, p->id)) {
            if (app_controller_offline_editor(p->c)) {
                g_autoptr(json_t) cached = json_pack("{s:O}", "task", json_object_get(p->inventory, p->id));
                render_detail(p, cached);
            } else {
                g_autoptr(json_t) args = json_pack("{s:s}", "task_id", p->id);
                send(p, DETAIL, args);
            }
        } else { g_clear_pointer(&p->id, g_free); clear(p->detail); }
        break;
    }
    case DETAIL: render_detail(p, payload); break;
    case PLAN: {
        clear(p->list);
        json_t *plan = json_object_get(payload, "plan");
        if (g_strcmp0(p->plan, app_string(plan, "plan_id"))) break;
        add_text(p->list, app_string(plan, "title"));
        add_text(p->list, app_string(plan, "status"));
        json_array_foreach(json_object_get(plan, "steps"), i, row) add_text(p->list, app_string(row, "title"));
        json_t *decisions = json_object_get(payload, "approvals");
        if (!json_array_size(decisions)) add_text(p->list, "No decisions recorded");
        json_array_foreach(decisions, i, row) add_text(p->list, app_string(row, "decision"));
        break;
    }
    case BOARD: {
        clear(p->list);
        if (g_strcmp0(p->board, app_string(payload, "sessionKey"))) break;
        json_t *widgets = json_object_get(payload, "widgets");
        if (!json_array_size(widgets)) add_text(p->list, "No widgets");
        json_array_foreach(widgets, i, row) {
            const char *kind = app_string(row, "contentKind");
            const char *title = app_string(row, "title") ?: app_string(row, "name");
            const char *subtitle = !g_strcmp0(kind, "plugin") ? app_string(row, "pluginKind") :
                status_in(kind, (const char *[]){"mcp-app",NULL}) ?
                "This widget requires a later desktop version." : "Unsupported widget.";
            AdwPreferencesGroup *card = ADW_PREFERENCES_GROUP(adw_preferences_group_new());
            adw_preferences_group_set_title(card, title ?: "Widget");
            if (!g_strcmp0(kind, "native-descriptor")) {
                GtkWidget *box = gtk_box_new(GTK_ORIENTATION_VERTICAL, 6);
                adw_preferences_group_add(card, box);
                render_native_card(p, box, row);
            } else if (!g_strcmp0(kind, "canvas-doc")) {
                const char *id = app_string(row, "canvasDocId");
                adw_preferences_group_add(card, id && *id ? canvas_document_new(p->c, id) : text("Canvas reference is unavailable."));
            } else if (!g_strcmp0(kind, "html")) {
                GtkWidget *box = gtk_box_new(GTK_ORIENTATION_VERTICAL, 6);
                adw_preferences_group_add(card, box);
                render_native_card(p, box, row);
                gtk_box_append(GTK_BOX(box), canvas_board_html(p->c, row));
            } else adw_preferences_group_add(card, text(subtitle));
            gtk_box_append(GTK_BOX(p->list), GTK_WIDGET(card));
        }
        break;
    }
    case SUBAGENT_LIST: {
        clear(p->list);
        json_t *records = json_object_get(payload, "records");
        if (!json_is_array(records)) {
            add_text(p->list, "Invalid subagent inventory");
            break;
        }
        if (!json_array_size(records)) add_text(p->list, "No subagents for this session");
        json_array_foreach(records, i, row) {
            const char *id = app_string(row, "run_id"), *status = app_string(row, "status");
            if (!id || !*id || g_strcmp0(p->subagent_parent, app_string(row, "parent_session_id")) ||
                !json_is_integer(json_object_get(row, "generation")) || json_integer_value(json_object_get(row, "generation")) <= 0) continue;
            add_text(p->list, app_string(row, "message") ?: id);
            g_autofree char *detail = g_strdup_printf("%s · %s", status ?: "Unknown", app_string(row,"session_id") ?: id);
            add_text(p->list, detail);
            if (g_strcmp0(status, "running") == 0) {
                GtkWidget *line = gtk_box_new(GTK_ORIENTATION_HORIZONTAL, 6);
                gtk_widget_set_sensitive(action(p, line, "Steer…", STEER, id, row), allowed(p, STEER));
                gtk_widget_set_sensitive(action(p, line, "Stop…", STOP, id, row), allowed(p, STOP));
                gtk_box_append(GTK_BOX(p->list), line);
            }
        }
        break;
    }
    case SUGGEST:
        clear(p->list);
        if (!json_array_size(json_object_get(payload, "suggestions"))) add_text(p->list, "No suggestions");
        json_array_foreach(json_object_get(payload, "suggestions"), i, row) {
            const char *id = app_string(row, "id");
            if (!id || !*id) continue;
            GtkWidget *group = gtk_box_new(GTK_ORIENTATION_VERTICAL, 6);
            add_text(group, app_string(row, "title") ?: id);
            add_text(group, app_string(row, "tldr"));
            if (allowed(p, ACCEPT)) action(p, group, "Accept", ACCEPT, id, NULL);
            if (allowed(p, DISMISS)) action(p, group, "Dismiss", DISMISS, id, NULL);
            gtk_box_append(GTK_BOX(p->list), group);
        }
        break;
    default: break;
    }
}

static void done(SurfaceStatus status, const json_t *payload, gpointer data)
{
    Request *r = data;
    g_autoptr(GtkWidget) root = g_weak_ref_get(&r->root);
    Page *p = root ? g_object_get_data(G_OBJECT(root), "tasks") : NULL;
    if (p && p->binding == r->binding) {
        gboolean writing = r->op >= CREATE;
        if (writing) {
            p->writing = FALSE; p->dirty |= status == SURFACE_OK;
            gtk_widget_set_sensitive(p->root, TRUE);
        } else p->reading = FALSE;
        if (p->selection == r->selection) {
            gtk_label_set_text(GTK_LABEL(p->notice), status == SURFACE_OK ? (json_is_true(json_object_get(payload, "pending")) ? "Task edit saved for review. Nothing was submitted." :
                app_controller_offline_editor(p->c) ? "Saved Tasks / Offline" : "") :
                status == SURFACE_DENIED ? "The daemon denied access" :
                status == SURFACE_CONFLICT ? (r->op >= STEER ? "The subagent changed. Refresh before acting again." :
                    "The task changed. Refresh and review before editing again.") :
                status == SURFACE_UNAVAILABLE ? "Unavailable on this connection" :
                "Could not confirm the operation. Refresh before trying again.");
            if (!writing && status == SURFACE_OK && (r->op != BOARD || r->board_epoch == p->board_epoch)) render(p, r->op, payload);
            else if (!writing) { clear(p->list); clear(p->detail); }
        }
        if (p->dirty && !p->reading && !p->writing) load(p);
    }
    request_free(r);
}

static void send(Page *p, Op op, json_t *args)
{
    Request *r = request(p, op);
    if (op >= CREATE) {
        p->writing = TRUE;
        gtk_widget_set_sensitive(p->root, FALSE);
    } else p->reading = TRUE;
    app_surface_call(p->c, app_surface_feature(rules[op].feature), rules[op].method, args, done, r);
}

static void cached_agents(SurfaceStatus status, const json_t *payload, gpointer data)
{
    Request *r = data;
    g_autoptr(GtkWidget) root = g_weak_ref_get(&r->root);
    Page *p = root ? g_object_get_data(G_OBJECT(root), "tasks") : NULL;
    if (p && p->binding == r->binding) {
        g_clear_pointer(&p->agents, json_decref);
        if (status == SURFACE_OK) p->agents = json_incref((json_t *)payload);
        g_autoptr(json_t) args = json_pack("{s:i}", "kind", METIQ_CACHE_TASKS);
        app_controller_edit(p->c, EDIT_SNAPSHOT_READ, args, done, r);
        return;
    }
    request_free(r);
}

static void load(Page *p)
{
    if (p->writing || p->reading) { p->dirty = TRUE; return; }
    p->dirty = FALSE;
    Tab tab = active(p);
    gtk_widget_set_visible(p->lookup, tab == PLANS ? allowed(p, PLAN) : tab == SUBAGENTS ? allowed(p, SUBAGENT_LIST) : tab == BOARDS && allowed(p, BOARD));
    gtk_widget_set_visible(p->new_task, tab == TASKS && allowed(p, CREATE));
    if (!p->c || app_controller_state(p->c) != APP_READY) {
        if (tab == TASKS && app_controller_offline_editor(p->c)) {
            p->reading = TRUE;
            g_autoptr(json_t) args = json_pack("{s:i}", "kind", METIQ_CACHE_AGENTS);
            app_controller_edit(p->c, EDIT_SNAPSHOT_READ, args, cached_agents, request(p, LIST));
        } else gtk_label_set_text(GTK_LABEL(p->notice), "Connect to a daemon to edit tasks. No offline editor is available.");
        return;
    }
    g_autoptr(json_t) args = NULL;
    Op op;
    switch (tab) {
    case TASKS: op = LIST; args = json_pack("{s:i}", "limit", 500); break;
    case PLANS: if (!p->plan || !*p->plan) return; op = PLAN; args = json_pack("{s:s}", "plan_id", p->plan); break;
    case SUBAGENTS:
        if (!allowed(p, SUBAGENT_LIST)) {
            gtk_label_set_text(GTK_LABEL(p->notice), "Subagents are unavailable on this connection");
            return;
        }
        if (!p->subagent_parent || !*p->subagent_parent) {
            gtk_label_set_text(GTK_LABEL(p->notice), "Open a parent session by its key");
            return;
        }
        op = SUBAGENT_LIST; args = json_pack("{s:s}", "parent_session_id", p->subagent_parent); break;
    case BOARDS: if (!p->board || !*p->board) return; p->board_epoch++; clear(p->list); op = BOARD; args = json_pack("{s:s}", "sessionKey", p->board); break;
    case SUGGESTIONS: op = SUGGEST; args = json_object(); break;
    default: return;
    }
    send(p, op, args);
}

static void tab_changed(GObject *object, GParamSpec *param, gpointer data)
{
    Page *p = data;
    clear(p->list); clear(p->detail);
    gtk_label_set_text(GTK_LABEL(p->notice), "");
    gtk_editable_set_text(GTK_EDITABLE(p->entry), (active(p) == PLANS ? p->plan : active(p) == SUBAGENTS ? p->subagent_parent : p->board) ?: "");
    p->selection++;
    load(p);
    (void)object; (void)param;
}
static void refresh(GtkButton *button, gpointer data) { (void)button; load(data); }
static void lookup(GtkButton *button, gpointer data)
{
    Page *p = data;
    char **id = active(p) == PLANS ? &p->plan : active(p) == SUBAGENTS ? &p->subagent_parent : &p->board;
    g_free(*id); *id = g_strstrip(g_strdup(gtk_editable_get_text(GTK_EDITABLE(p->entry))));
    tab_changed(NULL, NULL, p);
    (void)button;
}

static void destroy(gpointer data)
{
    Page *p = data;
    g_free(p->id); g_free(p->plan); g_free(p->board); g_free(p->subagent_parent);
    g_ptr_array_unref(p->order); json_decref(p->inventory); json_decref(p->agents); g_free(p);
}

GtkWidget *tasks_page_new(void)
{
    Page *p = g_new0(Page, 1);
    p->root = gtk_box_new(GTK_ORIENTATION_VERTICAL, 8);
    p->order = g_ptr_array_new_with_free_func(g_free);
    p->inventory = json_object();
    p->tabs = gtk_drop_down_new_from_strings((const char *[]){"Tasks","Plans","Subagents","Boards","Suggestions",NULL});
    gtk_box_append(GTK_BOX(p->root), p->tabs);
    p->lookup = gtk_box_new(GTK_ORIENTATION_HORIZONTAL, 6);
    p->entry = gtk_entry_new();
    gtk_accessible_update_property(GTK_ACCESSIBLE(p->entry), GTK_ACCESSIBLE_PROPERTY_LABEL, "Plan ID or session key", -1);
    GtkWidget *open = gtk_button_new_with_label("Open");
    gtk_box_append(GTK_BOX(p->lookup), p->entry);
    gtk_box_append(GTK_BOX(p->lookup), open);
    gtk_box_append(GTK_BOX(p->root), p->lookup);
    g_signal_connect(open, "clicked", G_CALLBACK(lookup), p);
    GtkWidget *button = gtk_button_new_with_label("Refresh");
    gtk_widget_set_halign(button, GTK_ALIGN_START);
    gtk_box_append(GTK_BOX(p->root), button);
    g_signal_connect(button, "clicked", G_CALLBACK(refresh), p);
    p->notice = text(NULL);
    gtk_box_append(GTK_BOX(p->root), p->notice);
    p->new_task = action(p, p->root, "New Task…", CREATE, NULL, NULL);
    p->list = gtk_box_new(GTK_ORIENTATION_VERTICAL, 6);
    p->detail = gtk_box_new(GTK_ORIENTATION_VERTICAL, 6);
    gtk_box_append(GTK_BOX(p->root), p->list);
    gtk_box_append(GTK_BOX(p->root), p->detail);
    g_signal_connect(p->tabs, "notify::selected", G_CALLBACK(tab_changed), p);
    g_object_set_data_full(G_OBJECT(p->root), "tasks", p, destroy);
    load(p);
    return p->root;
}

void tasks_page_bind(GtkWidget *root, AppController *c, AppChange what)
{
    if (!root) return;
    Page *p = g_object_get_data(G_OBJECT(root), "tasks");
    AppFence fence = c ? app_controller_fence(c) : (AppFence){0};
    gboolean different_owner = c && p->bound && (p->bound != c || p->fence.owner != fence.owner);
    if (what == APP_STATE) {
        if (p->c == c && p->fence.generation == fence.generation && c && app_controller_state(c) == APP_READY && gtk_widget_get_sensitive(root))
            { load(p); return; }
        p->binding++; p->c = c;
        if (c) { p->fence = fence; p->bound = c; }
        p->reading = p->dirty = p->writing = FALSE;
        if (different_owner) {
            g_ptr_array_set_size(p->order, 0);
            g_clear_pointer(&p->id, g_free); g_clear_pointer(&p->plan, g_free); g_clear_pointer(&p->board, g_free); g_clear_pointer(&p->subagent_parent, g_free);
        }
        clear(p->list); clear(p->detail); json_object_clear(p->inventory);
        gtk_widget_set_sensitive(root, c && (app_controller_state(c) == APP_READY || app_controller_offline_editor(c)));
        tab_changed(NULL, NULL, p);
    } else if ((what == APP_TASKS_CHANGED || what == APP_PENDING_EDITS || what == APP_CANVAS_CHANGED) && p->c == c) {
        if (active(p) == BOARDS) { p->board_epoch++; clear(p->list); }
        gtk_widget_set_sensitive(root, !p->writing && (app_controller_state(c) == APP_READY || app_controller_offline_editor(c)));
        load(p);
    }
}
