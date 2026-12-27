#include "settings.h"
#include <errno.h>

#define READ METIQ_DESKTOP_FEATURE_typed_settings_read
#define EDIT METIQ_DESKTOP_FEATURE_typed_settings_edit
#define SECRET METIQ_DESKTOP_FEATURE_credentials
#define RESTART METIQ_DESKTOP_FEATURE_deferred_restart

static const char *str(const json_t *o, const char *key) { return json_string_value(json_object_get(o, key)); }
static gboolean flag(const json_t *o, const char *key) { return json_is_true(json_object_get(o, key)); }
static gboolean same(const char *a, const char *b) { return g_strcmp0(a, b) == 0; }
static json_t *value(const json_t *projection, const char *path) { return json_object_get(json_object_get(projection, "values"), path); }
void settings_draft_clear(SettingsDraft *d)
{
    g_clear_pointer(&d->base, json_decref);
    g_clear_pointer(&d->draft, json_decref);
    g_clear_pointer(&d->fresh, json_decref);
}
void settings_draft_receive(SettingsDraft *d, const json_t *snapshot)
{
    json_t **slot = json_object_size(d->draft) ? &d->fresh : &d->base;
    g_clear_pointer(slot, json_decref);
    *slot = json_incref((json_t *)snapshot);
    if (slot == &d->base) g_clear_pointer(&d->fresh, json_decref);
}
gboolean settings_draft_overlap(const SettingsDraft *d, const char *path)
{
    return !json_equal(value(d->base, path), value(d->fresh, path));
}
void settings_draft_review(SettingsDraft *d, const json_t *choices)
{
    if (!d->fresh) return;
    const char *path;
    json_t *v;
    json_object_foreach(d->draft, path, v)
        if (settings_draft_overlap(d, path) && !json_is_boolean(json_object_get(choices, path))) return;
    void *tmp;
    json_object_foreach_safe(d->draft, tmp, path, v)
        if (settings_draft_overlap(d, path) && !flag(choices, path)) json_object_del(d->draft, path);
    g_clear_pointer(&d->base, json_decref);
    d->base = g_steal_pointer(&d->fresh);
}

typedef struct {
    GtkWidget *page, *status, *form, *merge, *save, *restart, *credentials, *names, *name, *secret;
    AppController *controller;
    AppFence fence;
    guint64 epoch, offline_epoch;
    gboolean busy, invalidated, stale, loaded, credentials_loaded, online, restart_preparing;
    const char *notice;   /* static, sanitized completion text */
    SettingsDraft model;
    json_t *schema, *choices, *stored, *other_names;
    GHashTable *invalid;
} Settings;

typedef struct { GWeakRef page; guint64 epoch; } Pending;
static Pending *pending(Settings *s)
{
    Pending *p = g_new0(Pending, 1);
    g_weak_ref_init(&p->page, s->page);
    p->epoch = s->epoch;
    return p;
}
static void pending_free(gpointer data)
{
    Pending *p = data;
    g_weak_ref_clear(&p->page);
    g_free(p);
}
static GtkWidget *take_page(Pending *p, Settings **settings)
{
    *settings = NULL;
    if (!p) return NULL;
    GtkWidget *page = g_weak_ref_get(&p->page);
    *settings = page ? g_object_get_data(G_OBJECT(page), "settings") : NULL;
    if (!*settings || (*settings)->epoch != p->epoch) { g_clear_object(&page); *settings = NULL; }
    pending_free(p);
    return page;
}

static void load(Settings *s);
static void render(Settings *s);
static gboolean allows(Settings *s, const char *feature)
{
    if (!s->online) return same(feature, EDIT) && s->loaded && app_controller_offline_editor(s->controller);
    return app_surface_gate(s->controller, app_surface_feature(feature)) == SURFACE_OK;
}
static void status(Settings *s, const char *text) { gtk_label_set_text(GTK_LABEL(s->status), text); }
static const char *failure(SurfaceStatus st)
{
    switch (st) {
    case SURFACE_DENIED: return "The daemon denied access";
    case SURFACE_UNAVAILABLE: return "Settings unavailable on this daemon";
    case SURFACE_CONFLICT: return "Settings changed on the daemon. Review the draft before saving again.";
    default: return "The operation failed or could not be confirmed";
    }
}
static void buttons(Settings *s)
{
    gtk_widget_set_sensitive(s->form, !s->busy && !s->stale);
    gtk_widget_set_sensitive(s->merge, !s->busy && !s->invalidated);
    gtk_widget_set_sensitive(s->credentials, !s->busy);
    gtk_widget_set_visible(s->save, allows(s, EDIT));
    gtk_widget_set_sensitive(s->save, !s->busy && !s->stale && !s->invalidated &&
        json_object_size(s->model.draft) && !g_hash_table_size(s->invalid));
    gtk_widget_set_visible(s->restart, app_controller_restart_pending(s->controller));
    gtk_widget_set_sensitive(s->restart, !s->busy && allows(s, RESTART));
}
static void settle(Settings *s)
{
    s->busy = FALSE;
    buttons(s);
    if (s->invalidated) load(s);
}
static void call(Settings *s, const char *feature, const char *method, json_t *args, SurfaceReply reply)
{
    g_autoptr(json_t) params = args ? args : json_object();
    app_surface_call(s->controller, app_surface_feature(feature), method, params, reply, pending(s));
}
static GtkWidget *label(const char *text)
{
    GtkWidget *w = gtk_label_new(text);
    gtk_label_set_xalign(GTK_LABEL(w), 0);
    gtk_label_set_wrap(GTK_LABEL(w), TRUE);
    return w;
}
static GtkWidget *button(GtkWidget *box, const char *text, GCallback callback, gpointer data)
{
    GtkWidget *w = gtk_button_new_with_label(text);
    gtk_widget_set_halign(w, GTK_ALIGN_START);
    gtk_box_append(GTK_BOX(box), w);
    g_signal_connect(w, "clicked", callback, data);
    return w;
}
static void caption(GtkWidget *box, const char *text, GtkWidget *control)
{
    GtkWidget *l = label(text);
    GtkAccessible *labels[] = { GTK_ACCESSIBLE(l), NULL };
    gtk_label_set_mnemonic_widget(GTK_LABEL(l), control);
    gtk_accessible_update_relation(GTK_ACCESSIBLE(control), GTK_ACCESSIBLE_RELATION_LABELLED_BY, labels[0], NULL, -1);
    gtk_box_append(GTK_BOX(box), l);
    gtk_box_append(GTK_BOX(box), control);
}
static void empty(GtkWidget *box)
{
    GtkWidget *child;
    while ((child = gtk_widget_get_first_child(box))) gtk_box_remove(GTK_BOX(box), child);
}
static char *display(const json_t *v)
{
    if (!v || json_is_null(v)) return g_strdup("");
    if (json_is_string(v)) return g_strdup(json_string_value(v));
    if (json_is_array(v)) {
        GString *text = g_string_new(NULL);
        size_t i;
        json_t *entry;
        json_array_foreach(v, i, entry) {
            if (i) g_string_append_c(text, '\n');
            g_string_append(text, json_string_value(entry) ?: "");
        }
        return g_string_free(text, FALSE);
    }
    return json_dumps(v, JSON_ENCODE_ANY | JSON_COMPACT);
}
typedef struct {
    AppController *controller;
    AppFence fence;
    json_t *row, *keep;
    const char *field;
} EditControl;

static gboolean edit_current(const EditControl *control)
{
    AppFence fence = app_controller_fence(control->controller);
    return fence.owner == control->fence.owner && fence.generation == control->fence.generation;
}

static void edit_control_free(gpointer data)
{
    EditControl *control = data;
    json_decref(control->row);
    json_decref(control->keep);
    g_free((char *)control->field);
    g_free(control);
}

static EditControl *edit_control(GtkWidget *item, AppController *c, const json_t *row)
{
    EditControl *control = g_new0(EditControl, 1);
    control->controller = c;
    control->fence = app_controller_fence(c);
    control->row = json_incref((json_t *)row);
    g_object_set_data_full(G_OBJECT(item), "pending-edit-control", control, edit_control_free);
    return control;
}

static void revise_pending(GtkButton *item, EditControl *control)
{
    if (!edit_current(control)) return;
    g_autoptr(json_t) args = json_pack("{s:O,s:o}", "row", control->row,
        control->keep ? json_incref(control->keep) : json_object());
    if (control->field) {
        const char *key; json_t *value;
        json_object_foreach(json_object_get(control->row, "assignments"), key, value)
            if (!same(key, control->field)) json_object_set_new(json_object_get(args, "keep"), key, json_true());
    } else if (control->keep) {
        if (json_object_size(control->keep) != json_object_size(json_object_get(control->row, "assignments"))) return;
        json_object_set(args, "base", json_object_get(control->row, "base"));
        json_object_set(args, "current", json_object_get(control->row, "current"));
    }
    gtk_widget_set_sensitive(GTK_WIDGET(item), FALSE);
    app_controller_edit(control->controller, EDIT_REVISE, args, NULL, NULL);
    GtkWidget *dialog = gtk_widget_get_ancestor(GTK_WIDGET(item), ADW_TYPE_ALERT_DIALOG);
    if (dialog) adw_dialog_close(ADW_DIALOG(dialog));
}

static GtkWidget *revise_button(GtkWidget *box, AppController *c, const json_t *row, const char *title)
{
    GtkWidget *item = gtk_button_new_with_label(title);
    EditControl *control = edit_control(item, c, row);
    gtk_widget_set_halign(item, GTK_ALIGN_START);
    g_signal_connect(item, "clicked", G_CALLBACK(revise_pending), control);
    gtk_box_append(GTK_BOX(box), item);
    return item;
}

void pending_edit_field(GtkWidget *box, AppController *c, const char *task_id, const char *field, const char *title)
{
    size_t i; json_t *row;
    json_array_foreach(app_controller_pending_rows(c), i, row) {
        if (!same(task_id, str(row, "task_id"))) continue;
        const json_t *assignment = json_object_get(json_object_get(row, "assignments"), field);
        if (!assignment) continue;
        g_autofree char *draft = display(assignment);
        g_autofree char *caption = g_strdup_printf("Pending %s: %s", title, draft);
        gtk_box_append(GTK_BOX(box), label(caption));
        if (!same(str(row, "state"), "submitting")) {
            g_autofree char *discard = g_strdup_printf("Discard Pending %s", title);
            GtkWidget *item = revise_button(box, c, row, discard);
            EditControl *control = g_object_get_data(G_OBJECT(item), "pending-edit-control");
            control->field = g_strdup(field);
        }
    }
}

static void resolve_choice(GtkDropDown *picker, GParamSpec *spec G_GNUC_UNUSED, GtkWidget *rebase)
{
    EditControl *control = g_object_get_data(G_OBJECT(rebase), "pending-edit-control");
    const char *field = g_object_get_data(G_OBJECT(picker), "pending-field");
    guint selected = gtk_drop_down_get_selected(picker);
    if (!selected) json_object_del(control->keep, field);
    else json_object_set_new(control->keep, field, json_boolean(selected == 2));
    gtk_widget_set_sensitive(rebase, json_object_size(control->keep) == json_object_size(json_object_get(control->row, "assignments")));
}

static void pending_response(AdwAlertDialog *dialog, const char *response, EditControl *control)
{
    if (!edit_current(control) || (!same(response, "apply") && !same(response, "all"))) return;
    GtkWidget *content = g_object_get_data(G_OBJECT(dialog), "pending-list");
    g_autoptr(json_t) batch = json_array();
    for (GtkWidget *item = gtk_widget_get_first_child(content); item; item = gtk_widget_get_next_sibling(item)) {
        if (!GTK_IS_CHECK_BUTTON(item) || (!same(response, "all") && !gtk_check_button_get_active(GTK_CHECK_BUTTON(item)))) continue;
        EditControl *selected = g_object_get_data(G_OBJECT(item), "pending-edit-control");
        json_array_append(batch, selected->row);
    }
    if (json_array_size(batch)) app_controller_edit(control->controller, EDIT_APPLY, batch, NULL, NULL);
}

static void pending_closed(AdwDialog *dialog, GtkWidget *parent)
{
    if (g_object_get_data(G_OBJECT(parent), "pending-review-dialog") == dialog)
        g_object_set_data(G_OBJECT(parent), "pending-review-dialog", NULL);
}

void pending_edit_close(GtkWidget *parent)
{
    AdwDialog *dialog = g_object_steal_data(G_OBJECT(parent), "pending-review-dialog");
    if (dialog) adw_dialog_force_close(dialog);
}

void pending_edit_prompt(GtkWidget *parent, AppController *c)
{
    if (!c || app_controller_state(c) != APP_READY || g_object_get_data(G_OBJECT(parent), "pending-review-dialog")) return;
    const json_t *rows = app_controller_pending_rows(c);
    if (!json_array_size(rows)) return;
    AdwAlertDialog *dialog = ADW_ALERT_DIALOG(adw_alert_dialog_new("Review Pending Edits", "Nothing is submitted until Apply is chosen."));
    adw_alert_dialog_add_responses(dialog, "close", "Close", "apply", "Apply Selected", "all", "Apply All Ready Drafts", NULL);
    adw_alert_dialog_set_close_response(dialog, "close");
    GtkWidget *scroll = gtk_scrolled_window_new();
    gtk_scrolled_window_set_propagate_natural_height(GTK_SCROLLED_WINDOW(scroll), TRUE);
    gtk_scrolled_window_set_max_content_height(GTK_SCROLLED_WINDOW(scroll), 400);
    GtkWidget *content = gtk_box_new(GTK_ORIENTATION_VERTICAL, 6);
    gtk_scrolled_window_set_child(GTK_SCROLLED_WINDOW(scroll), content);
    adw_alert_dialog_set_extra_child(dialog, scroll);
    g_object_set_data(G_OBJECT(dialog), "pending-list", content);
    EditControl *control = edit_control(GTK_WIDGET(dialog), c, NULL);
    size_t i; json_t *row;
    gboolean has_draft = FALSE;
    json_array_foreach(rows, i, row) {
        const char *task = str(row, "task_id"), *state = str(row, "state");
        const char *resource = task ?: "Settings";
        if (same(state, "draft") && app_surface_gate(c, app_surface_feature(task ? METIQ_DESKTOP_FEATURE_task_edit : EDIT)) == SURFACE_OK) {
            GtkWidget *check = gtk_check_button_new_with_label(resource);
            edit_control(check, c, row);
            gtk_box_append(GTK_BOX(content), check);
            has_draft = TRUE;
        } else {
            g_autofree char *summary = g_strdup_printf("%s: %s", resource, state);
            gtk_box_append(GTK_BOX(content), label(summary));
        }
        if (same(str(row, "failure_code"), "schema_changed")) {
            g_autofree char *removed = json_dumps(json_object_get(json_object_get(row, "body"), "invalid_fields"), JSON_COMPACT);
            g_autofree char *warning = g_strdup_printf("Schema changed. Unavailable fields: %s", removed ?: "Unknown");
            gtk_box_append(GTK_BOX(content), label(warning));
        }
        json_t *assignments = json_object_get(row, "assignments");
        gboolean conflict = (same(state, "conflict") || same(str(row, "failure_code"), "schema_changed")) &&
            !json_is_null(json_object_get(row, "base")) && json_object_size(assignments);
        GtkWidget *rebase = NULL;
        if (conflict) {
            rebase = revise_button(content, c, row, "Rebase Draft");
            EditControl *resolve = g_object_get_data(G_OBJECT(rebase), "pending-edit-control");
            resolve->keep = json_object();
            gtk_widget_set_sensitive(rebase, FALSE);
        }
        const char *field; json_t *value;
        json_object_foreach(assignments, field, value) {
            g_autofree char *mine = display(value);
            g_autofree char *text = g_strdup_printf("%s: %s", field, mine);
            gtk_box_append(GTK_BOX(content), label(text));
            if (conflict) {
                g_autofree char *base = display(json_object_get(json_object_get(json_object_get(row, "body"), "originals"), field));
                g_autofree char *current = display(json_object_get(json_object_get(row, "current"), field));
                g_autofree char *compare = g_strdup_printf("Original: %s\nCurrent: %s", base, current);
                gtk_box_insert_child_after(GTK_BOX(content), label(compare), gtk_widget_get_prev_sibling(rebase));
                GtkWidget *picker = gtk_drop_down_new_from_strings((const char *[]) {"Choose…", "Keep Current", "Use Draft", NULL});
                g_object_set_data_full(G_OBJECT(picker), "pending-field", g_strdup(field), g_free);
                gtk_accessible_update_property(GTK_ACCESSIBLE(picker), GTK_ACCESSIBLE_PROPERTY_LABEL, field, -1);
                g_signal_connect_object(picker, "notify::selected", G_CALLBACK(resolve_choice), rebase, 0);
                gtk_box_insert_child_after(GTK_BOX(content), picker, gtk_widget_get_prev_sibling(rebase));
            }
        }
        if (!same(state, "submitting")) revise_button(content, c, row, "Discard Draft");
    }
    adw_alert_dialog_set_response_enabled(dialog, "apply", has_draft);
    adw_alert_dialog_set_response_enabled(dialog, "all", has_draft);
    g_signal_connect(dialog, "response", G_CALLBACK(pending_response), control);
    g_object_set_data(G_OBJECT(parent), "pending-review-dialog", dialog);
    g_signal_connect_object(dialog, "closed", G_CALLBACK(pending_closed), parent, 0);
    adw_dialog_present(ADW_DIALOG(dialog), parent);
}

static void edit(Settings *s, const char *path, json_t *v)
{
    if (!v) g_hash_table_add(s->invalid, g_strdup(path));
    else {
        g_hash_table_remove(s->invalid, path);
        if (json_equal(v, value(s->model.base, path))) json_object_del(s->model.draft, path);
        else json_object_set(s->model.draft, path, v);
        json_decref(v);
    }
    buttons(s);
}
static void typed(GtkEditable *w, Settings *s)
{
    const json_t *f = g_object_get_data(G_OBJECT(w), "field");
    const char *text = gtk_editable_get_text(w), *type = str(f, "type");
    json_t *v = NULL;
    if (same(type, "string")) v = json_string(text);
    else {
        char *end;
        errno = 0;
        if (same(type, "integer")) {
            gint64 n = g_ascii_strtoll(text, &end, 10);
            if (*text && !*end && !errno) v = json_integer(n);
        } else {
            double n = g_ascii_strtod(text, &end);
            if (*text && !*end && !errno) v = json_real(n);
        }
    }
    edit(s, str(f, "path"), v);
}
static void list_typed(GtkTextBuffer *buffer, Settings *s)
{
    GtkTextIter start, end;
    gtk_text_buffer_get_bounds(buffer, &start, &end);
    g_autofree char *text = gtk_text_buffer_get_text(buffer, &start, &end, FALSE);
    g_auto(GStrv) lines = g_strsplit(text, "\n", -1);
    json_t *v = json_array();
    for (guint i = 0; lines[i]; i++) if (*lines[i]) json_array_append_new(v, json_string(lines[i]));
    edit(s, g_object_get_data(G_OBJECT(buffer), "path"), v);
}
static void toggled(GtkSwitch *w, GParamSpec *pspec G_GNUC_UNUSED, Settings *s)
{
    edit(s, g_object_get_data(G_OBJECT(w), "path"), json_boolean(gtk_switch_get_active(w)));
}
static void selected(GtkDropDown *w, GParamSpec *pspec G_GNUC_UNUSED, Settings *s)
{
    GtkStringObject *item = gtk_drop_down_get_selected_item(w);
    if (item) edit(s, g_object_get_data(G_OBJECT(w), "path"), json_string(gtk_string_object_get_string(item)));
}
static void unset(GtkButton *w, Settings *s)
{
    edit(s, g_object_get_data(G_OBJECT(w), "path"), json_null());
    render(s);
}
static void choose(GtkDropDown *w, GParamSpec *pspec G_GNUC_UNUSED, Settings *s)
{
    guint n = gtk_drop_down_get_selected(w);
    if (n < 2) json_object_set_new(s->choices, g_object_get_data(G_OBJECT(w), "path"), json_boolean(n == 1));
}
static void rebase(GtkButton *w G_GNUC_UNUSED, Settings *s)
{
    settings_draft_review(&s->model, s->choices);
    if (s->model.fresh) { status(s, "Choose a value for every overlapping change"); return; }
    s->stale = FALSE;
    status(s, "Draft reviewed. Save to apply it.");
    render(s);
}

static void render(Settings *s)
{
    empty(s->form);
    empty(s->merge);
    json_object_clear(s->choices);
    g_hash_table_remove_all(s->invalid);
    const char *group = NULL;
    size_t i;
    json_t *f;
    json_array_foreach(s->schema, i, f) {
        const char *heading = str(f, "group"), *path = str(f, "path"), *title = str(f, "label"), *type = str(f, "type");
        if (!same(group, heading)) {
            group = heading;
            GtkWidget *h = label(group);
            gtk_widget_add_css_class(h, "heading");
            gtk_box_append(GTK_BOX(s->form), h);
        }
        if (!flag(f, "sensitive")) pending_edit_field(s->form, s->controller, NULL, path, title);
        const json_t *v = json_object_get(s->model.draft, path) ?: value(s->model.base, path);
        if (flag(f, "sensitive") || !flag(f, "editable") || !allows(s, EDIT)) {
            g_autofree char *text = flag(f, "sensitive") ? g_strdup(flag(v, "present") ? "Configured" : "Not configured") : display(v);
            g_autofree char *line = g_strdup_printf("%s: %s", title, text);
            gtk_box_append(GTK_BOX(s->form), label(line));
            continue;
        }
        GtkWidget *w;
        if (same(type, "bool")) {
            w = gtk_switch_new();
            gtk_widget_set_halign(w, GTK_ALIGN_START);
            gtk_switch_set_active(GTK_SWITCH(w), json_is_true(v));
            g_signal_connect(w, "notify::active", G_CALLBACK(toggled), s);
        } else if (same(type, "enum")) {
            GtkStringList *items = gtk_string_list_new(NULL);
            size_t j;
            json_t *choice;
            guint current = GTK_INVALID_LIST_POSITION;
            json_array_foreach(json_object_get(f, "enum"), j, choice) {
                if (!json_is_string(choice)) continue;
                if (json_equal(choice, v)) current = g_list_model_get_n_items(G_LIST_MODEL(items));
                gtk_string_list_append(items, json_string_value(choice));
            }
            w = gtk_drop_down_new(G_LIST_MODEL(items), NULL);
            gtk_drop_down_set_selected(GTK_DROP_DOWN(w), current);
            g_signal_connect(w, "notify::selected", G_CALLBACK(selected), s);
        } else if (same(type, "stringList")) {
            w = gtk_text_view_new();
            gtk_text_view_set_wrap_mode(GTK_TEXT_VIEW(w), GTK_WRAP_WORD_CHAR);
            GtkTextBuffer *buffer = gtk_text_view_get_buffer(GTK_TEXT_VIEW(w));
            g_autofree char *text = display(v);
            gtk_text_buffer_set_text(buffer, text, -1);
            g_object_set_data_full(G_OBJECT(buffer), "path", g_strdup(path), g_free);
            g_signal_connect(buffer, "changed", G_CALLBACK(list_typed), s);

        } else if (same(type, "string") || same(type, "number") || same(type, "integer")) {
            w = gtk_entry_new();
            g_autofree char *text = display(v);
            gtk_editable_set_text(GTK_EDITABLE(w), text);
            g_object_set_data_full(G_OBJECT(w), "field", json_incref(f), (GDestroyNotify)json_decref);
            g_signal_connect(w, "changed", G_CALLBACK(typed), s);
        } else { gtk_box_append(GTK_BOX(s->form), label("Unsupported field type")); continue; }
        g_object_set_data_full(G_OBJECT(w), "path", g_strdup(path), g_free);
        g_autofree char *instructions = same(type, "stringList") ? g_strdup_printf("%s (one item per line)", title) : NULL;
        caption(s->form, instructions ?: title, w);
        if (flag(f, "nullable")) {
            g_autofree char *clear = g_strdup_printf("Unset %s", title);
            GtkWidget *reset = button(s->form, clear, G_CALLBACK(unset), s);
            g_object_set_data_full(G_OBJECT(reset), "path", g_strdup(path), g_free);
        }
    }
    if (s->model.fresh) {
        gtk_box_append(GTK_BOX(s->merge), label("Settings changed on the daemon. Review before saving again."));
        json_array_foreach(s->schema, i, f) {
            const char *path = str(f, "path");
            json_t *draft = json_object_get(s->model.draft, path);
            if (!draft || !settings_draft_overlap(&s->model, path)) continue;
            g_autofree char *theirs = display(value(s->model.fresh, path)), *mine = display(draft);
            g_autofree char *keep = g_strdup_printf("Keep current: %s", theirs), *use = g_strdup_printf("Use draft: %s", mine);
            const char *options[] = {keep, use, NULL};
            GtkWidget *picker = gtk_drop_down_new_from_strings(options);
            gtk_drop_down_set_selected(GTK_DROP_DOWN(picker), GTK_INVALID_LIST_POSITION);
            g_object_set_data_full(G_OBJECT(picker), "path", g_strdup(path), g_free);
            g_signal_connect(picker, "notify::selected", G_CALLBACK(choose), s);
            caption(s->merge, str(f, "label"), picker);
        }
        button(s->merge, "Review and Rebase Draft", G_CALLBACK(rebase), s);
    }
    buttons(s);
}

static void listed(SurfaceStatus st, const json_t *payload, gpointer data)
{
    Settings *s;
    g_autoptr(GtkWidget) page = take_page(data, &s);
    if (!s) return;
    json_object_clear(s->stored);
    json_object_clear(s->other_names);
    GtkStringList *names = gtk_string_list_new(NULL);
    size_t i;
    json_t *entry;
    if (st == SURFACE_OK) {
        json_array_foreach(json_object_get(payload, "entries"), i, entry) {
            const char *name = str(entry, "name");
            if (name && same(str(entry, "kind"), "secret")) {
                gtk_string_list_append(names, name);
                const json_t *hosts = json_object_get(entry, "allowedHosts");
                if (json_is_array(hosts)) json_object_set(s->stored, name, (json_t *)hosts);
                else json_object_set_new(s->stored, name, json_array());
            } else if (name) json_object_set_new(s->other_names, name, json_true());
        }
    } else if (!s->notice) status(s, failure(st));
    s->credentials_loaded = st == SURFACE_OK && json_is_array(json_object_get(payload, "entries"));
    gtk_drop_down_set_model(GTK_DROP_DOWN(s->names), G_LIST_MODEL(names));
    gtk_drop_down_set_selected(GTK_DROP_DOWN(s->names), GTK_INVALID_LIST_POSITION);
    g_object_unref(names);
    settle(s);
}
static void list(Settings *s)
{
    gtk_widget_set_visible(s->credentials, allows(s, SECRET));
    if (allows(s, SECRET)) call(s, SECRET, METIQ_DESKTOP_METHOD_secrets_store_list, NULL, listed);
    else settle(s);
}
static void snapshot(SurfaceStatus st, const json_t *payload, gpointer data)
{
    Settings *s;
    g_autoptr(GtkWidget) page = take_page(data, &s);
    if (!s) return;
    if (st != SURFACE_OK || !str(payload, "baseHash") || strlen(str(payload, "baseHash")) != 64 ||
        !json_is_object(json_object_get(payload, "values"))) { status(s, failure(st)); settle(s); return; }
    g_autoptr(json_t) safe = json_object();
    g_autoptr(json_t) editable = json_object();
    size_t i;
    json_t *f;
    json_array_foreach(s->schema, i, f) {
        const char *path = str(f, "path");
        const json_t *v = value(payload, path);
        if (flag(f, "sensitive")) json_object_set_new(safe, path, json_pack("{s:b}", "present", flag(v, "present")));
        else if (v) json_object_set(safe, path, (json_t *)v);
        if (flag(f, "editable") && !flag(f, "sensitive")) json_object_set_new(editable, path, json_true());
    }
    const char *path;
    json_t *v;
    void *tmp;
    gboolean dropped = FALSE;
    json_object_foreach_safe(s->model.draft, tmp, path, v) {
        if (!flag(editable, path)) { json_object_del(s->model.draft, path); dropped = TRUE; }
    }
    g_autoptr(json_t) projection = json_pack("{s:s,s:O}", "baseHash", str(payload, "baseHash"), "values", safe);
    if (s->online && app_controller_offline_storage(s->controller)) {
        g_autoptr(json_t) safe_fields = json_array();
        json_array_foreach(s->schema, i, f) {
            if (flag(f, "sensitive")) json_object_del(safe, str(f, "path"));
            else json_array_append(safe_fields, f);
        }
        g_autoptr(json_t) schema = json_pack("{s:i,s:O}", "schemaVersion", 1, "fields", safe_fields);
        g_autoptr(json_t) args = json_pack("{s:i,s:O}", "kind", METIQ_CACHE_CONFIG_SCHEMA, "projection", schema);
        app_controller_edit(s->controller, EDIT_SNAPSHOT_SAVE, args, NULL, NULL);
        json_object_set_new(args, "kind", json_integer(METIQ_CACHE_CONFIG));
        json_object_set(args, "projection", projection);
        app_controller_edit(s->controller, EDIT_SNAPSHOT_SAVE, args, NULL, NULL);
        /* Preserve online-only presence for the live form. */
        json_array_foreach(s->schema, i, f) if (flag(f, "sensitive")) {
            const char *name = str(f, "path");
            json_object_set_new(safe, name, json_pack("{s:b}", "present", flag(value(payload, name), "present")));
        }
    }
    settings_draft_receive(&s->model, projection);
    s->stale = s->model.fresh != NULL;
    s->loaded = TRUE;
    status(s, dropped ? "Some fields are no longer editable. Those changes were removed." :
        s->notice ? s->notice : !s->online ? "Saved Settings / Offline. Edits are held for review." : !json_array_size(s->schema) ? "No settings available" : s->stale ? "Review the draft" : "");
    s->notice = NULL;
    render(s);
    list(s);
}
static void schema_result(SurfaceStatus st, const json_t *payload, gpointer data)
{
    Settings *s;
    g_autoptr(GtkWidget) page = take_page(data, &s);
    if (!s) return;
    const json_t *fields = json_object_get(payload, "fields");
    gboolean valid = st == SURFACE_OK && json_integer_value(json_object_get(payload, "schemaVersion")) == 1 && json_is_array(fields);
    g_autoptr(GHashTable) paths = g_hash_table_new(g_str_hash, g_str_equal);
    size_t i;
    json_t *f;
    json_array_foreach(fields, i, f) {
        const char *path = str(f, "path");
        if (!path || !str(f, "label") || !str(f, "group") || !str(f, "type") || !g_hash_table_add(paths, (gpointer)path)) valid = FALSE;
    }
    if (!valid) { status(s, failure(st)); settle(s); return; }
    g_clear_pointer(&s->schema, json_decref);
    s->schema = json_incref((json_t *)fields);
    if (s->online) call(s, READ, METIQ_DESKTOP_METHOD_config_desktopGet, NULL, snapshot);
    else {
        g_autoptr(json_t) args = json_pack("{s:i}", "kind", METIQ_CACHE_CONFIG);
        app_controller_edit(s->controller, EDIT_SNAPSHOT_READ, args, snapshot, pending(s));
    }
}
static void load(Settings *s)
{
    if (s->busy || !s->controller) return;
    s->invalidated = FALSE;
    s->busy = TRUE;
    status(s, "Loading settings…");
    buttons(s);
    if (s->online) call(s, READ, METIQ_DESKTOP_METHOD_config_desktopSchema, NULL, schema_result);
    else if (app_controller_offline_editor(s->controller)) {
        g_autoptr(json_t) args = json_pack("{s:i}", "kind", METIQ_CACHE_CONFIG_SCHEMA);
        app_controller_edit(s->controller, EDIT_SNAPSHOT_READ, args, schema_result, pending(s));
    } else {
        status(s, "Connect to a daemon to edit settings. No offline editor is available.");
        settle(s);
    }
}
static void refresh(GtkButton *w G_GNUC_UNUSED, Settings *s) { s->notice = NULL; load(s); }
static gboolean accept(Settings *s, SurfaceStatus st, const json_t *p)
{
    if (st != SURFACE_OK || !flag(p, "ok") || !json_is_boolean(json_object_get(p, "restart_pending"))) return FALSE;
    if (flag(p, "restart_pending")) app_controller_mark_restart_pending(s->controller);
    return TRUE;
}
static void saved(SurfaceStatus st, const json_t *p, gpointer data)
{
    Settings *s;
    g_autoptr(GtkWidget) page = take_page(data, &s);
    if (!s) return;
    if (accept(s, st, p)) { json_object_clear(s->model.draft); s->stale = FALSE; s->notice = "Settings saved"; }
    else { s->stale = TRUE; g_clear_pointer(&s->model.fresh, json_decref); s->notice = failure(st); }
    s->busy = FALSE;
    load(s);
}
static void staged(SurfaceStatus st, const json_t *payload G_GNUC_UNUSED, gpointer data)
{
    Settings *s;
    g_autoptr(GtkWidget) page = take_page(data, &s);
    if (!s) return;
    if (st == SURFACE_OK) {
        json_object_clear(s->model.draft);
        status(s, "Settings saved for review. Nothing was submitted.");
        render(s);
    } else status(s, failure(st));
    settle(s);
}

static void save(GtkButton *w G_GNUC_UNUSED, Settings *s)
{
    if (s->busy || s->stale || s->invalidated || !s->model.base || !json_object_size(s->model.draft) || g_hash_table_size(s->invalid)) return;
    if (!allows(s, EDIT)) return;
    if (app_controller_offline_storage(s->controller)) {
        g_autoptr(json_t) schema = json_pack("{s:i,s:O}", "schemaVersion", 1, "fields", s->schema);
        g_autoptr(json_t) args = json_pack("{s:O,s:O,s:O,s:O}", "base", json_object_get(s->model.base, "baseHash"),
            "originals", json_object_get(s->model.base, "values"), "changes", s->model.draft, "schema", schema);
        s->busy = TRUE;
        buttons(s);
        app_controller_edit(s->controller, EDIT_STAGE, args, staged, pending(s));
        return;
    }
    g_autoptr(json_t) changes = json_array();
    const char *key;
    json_t *v;
    json_object_foreach(s->model.draft, key, v) json_array_append_new(changes, json_pack("{s:s,s:O}", "path", key, "value", v));
    s->busy = TRUE;
    buttons(s);
    call(s, EDIT, METIQ_DESKTOP_METHOD_config_desktopPatch, json_pack("{s:s,s:O,s:s}",
        "baseHash", str(s->model.base, "baseHash"), "changes", changes, "restart", "defer"), saved);
}

static void secret_written(SurfaceStatus st, const json_t *p, gpointer data)
{
    Settings *s;
    g_autoptr(GtkWidget) page = take_page(data, &s);
    if (!s) return;
    status(s, st == SURFACE_OK && flag(p, "ok") ? "Credential store updated. Association is separate." : failure(st));
    list(s);
}
static void set_secret(GtkButton *w G_GNUC_UNUSED, Settings *s)
{
    g_autofree char *name = g_strdup(gtk_editable_get_text(GTK_EDITABLE(s->name)));
    g_strstrip(name);
    const char *secret = gtk_editable_get_text(GTK_EDITABLE(s->secret));
    if (s->busy || !s->credentials_loaded || !*name || !*secret || flag(s->other_names, name)) {
        status(s, "Enter a new credential name or select an existing credential"); return;
    }
    g_autoptr(json_t) none = json_array();
    json_t *params = json_pack("{s:s,s:s,s:s,s:O}", "name", name, "kind", "secret", "value", secret,
        "allowedHosts", json_object_get(s->stored, name) ?: none);
    gtk_editable_set_text(GTK_EDITABLE(s->secret), "");
    s->busy = TRUE;
    buttons(s);
    call(s, SECRET, METIQ_DESKTOP_METHOD_secrets_store_set, params, secret_written);
}
static gboolean stored(Settings *s, const char *name)
{
    return s->credentials_loaded && json_object_get(s->stored, name) != NULL;
}
static void picked_name(GtkDropDown *w, GParamSpec *pspec G_GNUC_UNUSED, Settings *s)
{
    GtkStringObject *item = gtk_drop_down_get_selected_item(w);
    if (item) gtk_editable_set_text(GTK_EDITABLE(s->name), gtk_string_object_get_string(item));
}
static void clear_response(AdwAlertDialog *d, const char *response, gpointer unused G_GNUC_UNUSED)
{
    Settings *s;
    g_autoptr(GtkWidget) page = take_page(g_object_steal_data(G_OBJECT(d), "settings-pending"), &s);
    if (!s || s->busy || !same(response, "clear")) return;
    s->busy = TRUE;
    buttons(s);
    call(s, SECRET, METIQ_DESKTOP_METHOD_secrets_store_delete,
         json_pack("{s:s}", "name", (char *)g_object_get_data(G_OBJECT(d), "name")), secret_written);
}
static gboolean confirm(Settings *s, const char *title, const char *body, const char *action, const char *text,
                    const char *name, GCallback response)
{
    GtkRoot *root = gtk_widget_get_root(s->page);
    if (!GTK_IS_WINDOW(root)) return FALSE;
    AdwAlertDialog *d = ADW_ALERT_DIALOG(adw_alert_dialog_new(title, body));
    adw_alert_dialog_add_responses(d, "cancel", "Cancel", action, text, NULL);
    adw_alert_dialog_set_close_response(d, "cancel");
    adw_alert_dialog_set_default_response(d, "cancel");
    adw_alert_dialog_set_response_appearance(d, action, ADW_RESPONSE_DESTRUCTIVE);
    if (name) g_object_set_data_full(G_OBJECT(d), "name", g_strdup(name), g_free);
    g_object_set_data_full(G_OBJECT(d), "settings-pending", pending(s), pending_free);
    g_signal_connect(d, "response", response, NULL);
    adw_dialog_present(ADW_DIALOG(d), s->page);
    return TRUE;
}
static void clear_secret(GtkButton *w G_GNUC_UNUSED, Settings *s)
{
    const char *name = gtk_editable_get_text(GTK_EDITABLE(s->name));
    if (s->busy || !stored(s, name)) { status(s, "Select a stored credential first"); return; }
    confirm(s, "Clear Stored Credential?", "Any provider using this name may stop working.", "clear", "Clear", name, G_CALLBACK(clear_response));
}
static void associated(SurfaceStatus st, const json_t *p, gpointer data)
{
    Settings *s;
    g_autoptr(GtkWidget) page = take_page(data, &s);
    if (!s) return;
    s->notice = accept(s, st, p) ? "Credential associated" :
        "Association not confirmed. The stored credential can be cleared separately.";
    s->busy = FALSE;
    load(s);
}
static void associate(GtkButton *w G_GNUC_UNUSED, Settings *s)
{
    const char *name = gtk_editable_get_text(GTK_EDITABLE(s->name));
    if (s->busy || s->stale || s->invalidated || !s->model.base || json_object_size(s->model.draft) || !stored(s, name)) {
        status(s, "Select a stored credential and save or review the current draft first"); return;
    }
    if (!json_is_object(value(s->model.base, "providers.openai.api_key"))) { status(s, "No OpenAI credential field available"); return; }
    s->busy = TRUE;
    buttons(s);
    call(s, SECRET, METIQ_DESKTOP_METHOD_config_desktopSetCredential,
         json_pack("{s:s,s:s,s:s,s:s,s:s}", "baseHash", str(s->model.base, "baseHash"), "kind", "provider",
            "target", "openai", "secretName", name, "restart", "defer"), associated);
}

static void restarted(SurfaceStatus st, const json_t *p G_GNUC_UNUSED, gpointer data)
{
    Settings *s;
    g_autoptr(GtkWidget) page = take_page(data, &s);
    if (!s) return;
    status(s, st == SURFACE_OK ? "Restart requested" : failure(st));
    settle(s);
}
static void cancel_restart(Settings *s)
{
    if (!s->restart_preparing) return;
    s->restart_preparing = FALSE;
    app_controller_cancel_restart(s->controller, s->fence);
}

static void restart_response(AdwAlertDialog *d, const char *response, gpointer unused G_GNUC_UNUSED)
{
    Settings *s;
    g_autoptr(GtkWidget) page = take_page(g_object_steal_data(G_OBJECT(d), "settings-pending"), &s);
    if (!s || !s->restart_preparing) return;
    if (!same(response, "restart")) {
        cancel_restart(s);
        settle(s);
        return;
    }
    s->restart_preparing = FALSE;
    app_controller_restart_after_preflight(s->controller, s->fence, restarted, pending(s));
}
static void preflight(SurfaceStatus st, const json_t *p, gpointer data)
{
    Settings *s;
    g_autoptr(GtkWidget) page = take_page(data, &s);
    if (!s || !s->restart_preparing) return;
    const json_t *runs = json_object_get(p, "inFlightRuns"), *sessions = json_object_get(p, "activeSessions");
    if (st == SURFACE_OK && flag(p, "ok") && json_is_integer(runs) && json_is_integer(sessions)) {
        g_autofree char *text = g_strdup_printf("In-flight runs: %lld. Active sessions: %lld. The outbox is paused.",
            (long long)json_integer_value(runs), (long long)json_integer_value(sessions));
        if (confirm(s, "Restart Daemon?", text, "restart", "Restart", NULL, G_CALLBACK(restart_response))) return;
    } else status(s, failure(st == SURFACE_OK ? SURFACE_FAILED : st));
    cancel_restart(s);
    settle(s);
}
static void restart(GtkButton *w G_GNUC_UNUSED, Settings *s)
{
    if (s->busy || !app_controller_pause_for_restart(s->controller, s->fence)) return;
    s->restart_preparing = TRUE;
    s->busy = TRUE;
    buttons(s);
    call(s, RESTART, METIQ_DESKTOP_METHOD_gateway_restart_preflight, NULL, preflight);
}

static void destroy(gpointer data)
{
    Settings *s = data;
    cancel_restart(s);
    settings_draft_clear(&s->model);
    json_decref(s->schema);
    json_decref(s->choices);
    json_decref(s->stored);
    json_decref(s->other_names);
    g_hash_table_unref(s->invalid);
    g_free(s);
}
GtkWidget *settings_page_new(void)
{
    Settings *s = g_new0(Settings, 1);
    s->schema = json_array(); s->choices = json_object(); s->stored = json_object(); s->other_names = json_object(); s->model.draft = json_object();
    s->invalid = g_hash_table_new_full(g_str_hash, g_str_equal, g_free, NULL);
    s->page = gtk_box_new(GTK_ORIENTATION_VERTICAL, 12);
    g_object_set_data_full(G_OBJECT(s->page), "settings", s, destroy);
    s->status = label("");
    gtk_box_append(GTK_BOX(s->page), s->status);
    button(s->page, "Refresh", G_CALLBACK(refresh), s);
    s->form = gtk_box_new(GTK_ORIENTATION_VERTICAL, 6);
    s->merge = gtk_box_new(GTK_ORIENTATION_VERTICAL, 6);
    gtk_box_append(GTK_BOX(s->page), s->form);
    gtk_box_append(GTK_BOX(s->page), s->merge);
    s->save = button(s->page, "Save Settings", G_CALLBACK(save), s);
    s->restart = button(s->page, "Restart Daemon…", G_CALLBACK(restart), s);
    s->credentials = gtk_box_new(GTK_ORIENTATION_VERTICAL, 6);
    gtk_box_append(GTK_BOX(s->page), s->credentials);
    gtk_box_append(GTK_BOX(s->credentials), label("Stored Credentials"));
    s->names = gtk_drop_down_new(NULL, NULL);
    s->name = gtk_entry_new();
    s->secret = gtk_password_entry_new();
    gtk_password_entry_set_show_peek_icon(GTK_PASSWORD_ENTRY(s->secret), FALSE);
    caption(s->credentials, "Stored credential", s->names);
    caption(s->credentials, "Credential name", s->name);
    caption(s->credentials, "New credential value", s->secret);
    g_signal_connect(s->names, "notify::selected", G_CALLBACK(picked_name), s);
    button(s->credentials, "Set or Replace Credential", G_CALLBACK(set_secret), s);
    button(s->credentials, "Clear Credential…", G_CALLBACK(clear_secret), s);
    button(s->credentials, "Associate With OpenAI", G_CALLBACK(associate), s);
    gtk_widget_set_visible(s->credentials, FALSE);
    buttons(s);
    return s->page;
}
void settings_bind(GtkWidget *page, AppController *c, gboolean invalidated)
{
    if (!page) return;
    Settings *s = g_object_get_data(G_OBJECT(page), "settings");
    AppFence fence = c ? app_controller_fence(c) : (AppFence){0};
    gboolean online = c && app_controller_state(c) == APP_READY;
    guint64 offline_epoch = c ? app_controller_offline_edit_epoch(c) : 0;
    gboolean changed = online ? s->fence.owner != fence.owner || s->fence.generation != fence.generation :
        s->offline_epoch != offline_epoch;
    if (s->controller != c || s->online != online || changed) {
        cancel_restart(s);
        s->controller = c; s->online = online; s->fence = fence; s->offline_epoch = offline_epoch; s->epoch++;
        s->busy = s->stale = s->loaded = s->invalidated = s->credentials_loaded = FALSE;
        s->notice = NULL;
        settings_draft_clear(&s->model);
        s->model.draft = json_object();
        json_object_clear(s->stored);
        json_object_clear(s->other_names);
        gtk_editable_set_text(GTK_EDITABLE(s->name), "");
        gtk_editable_set_text(GTK_EDITABLE(s->secret), "");
        gtk_drop_down_set_model(GTK_DROP_DOWN(s->names), NULL);
        g_clear_pointer(&s->schema, json_decref);
        s->schema = json_array();
        render(s);
        gtk_widget_set_visible(s->credentials, FALSE);
    }
    if (!c) { status(s, "Connect to a daemon to edit settings"); return; }
    if (invalidated) { s->stale = json_object_size(s->model.draft) != 0; s->invalidated = TRUE; }
    if (s->invalidated || !s->loaded) load(s);
}

void settings_pending_changed(GtkWidget *page)
{
    Settings *s = page ? g_object_get_data(G_OBJECT(page), "settings") : NULL;
    if (!s || s->busy) return;
    if (s->loaded && !g_hash_table_size(s->invalid)) render(s);
    else if (!s->loaded) load(s);
}
