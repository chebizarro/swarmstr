#include <adwaita.h>
#include "controller.h"
#ifdef METIQ_HAVE_SIGNER
#include "signer-panel.h"
#endif
#ifdef METIQ_HAVE_PORTAL
#include <libportal/portal.h>
#endif

#ifndef METIQ_SMOKE
#define METIQ_FLAGS G_APPLICATION_HANDLES_COMMAND_LINE
#else

#define METIQ_FLAGS G_APPLICATION_NON_UNIQUE
#endif

typedef struct {
    AdwApplication *app;
    AppController *controller;
    MetiqProfileStore *store;
    MetiqVault *vault;
    GPtrArray *rows;
    json_t *profile;
    GtkBuilder *ui;
    GtkWindow *window;
    GtkStringList *sessions;
    GtkSingleSelection *selection;
    AdwDialog *diagnostics;
    GtkLabel *status;
    gboolean quitting, held, launch_hidden, follow_chat;
    gchar *selected_path, *selected_id;
#ifdef METIQ_HAVE_PORTAL
    XdpPortal *portal;
    GCancellable *portal_cancel;
    gboolean portal_pending;
#endif
    int exit_status;
#ifdef METIQ_SMOKE
    guint smoke_step;
#endif
} Desktop;

#ifdef METIQ_SMOKE
static MetiqVault *smoke_vault(void);
static void smoke_changed(Desktop *, AppChange);
static void smoke_start(Desktop *);
#endif

#define UI(w, name) GTK_WIDGET(gtk_builder_get_object((w)->ui, (name)))

static void add_profile(Desktop *);
static void change(AppController *, AppChange, const char *, gpointer);
static void quit(Desktop *);

static const char *or_empty(const char *s) { return s ? s : ""; }

static void accessible(GtkWidget *object, const char *name)
{
    gtk_accessible_update_property(GTK_ACCESSIBLE(object), GTK_ACCESSIBLE_PROPERTY_LABEL, name, -1);
}

static void toast(Desktop *w, const char *text)
{
    if (text && !w->quitting)
        adw_toast_overlay_add_toast(ADW_TOAST_OVERLAY(UI(w, "toasts")), adw_toast_new(text));
}

static GtkWidget *label(const char *text)
{
    GtkWidget *item = gtk_label_new(or_empty(text));
    gtk_label_set_xalign(GTK_LABEL(item), 0);
    gtk_label_set_wrap(GTK_LABEL(item), TRUE);
    gtk_label_set_wrap_mode(GTK_LABEL(item), PANGO_WRAP_WORD_CHAR);
    return item;
}

static void clear_box(GtkWidget *box)
{
    GtkWidget *child;
    while ((child = gtk_widget_get_first_child(box))) gtk_box_remove(GTK_BOX(box), child);
}

static void set_action(Desktop *w, const char *name, gboolean enabled)
{
    g_simple_action_set_enabled(G_SIMPLE_ACTION(g_action_map_lookup_action(G_ACTION_MAP(w->app), name)), enabled);
}

static void composer_state(Desktop *w)
{
    AppController *c = w->controller;
    gboolean ready = app_controller_state(c) == APP_READY;
    gboolean session = app_controller_session(c) != NULL;
    gboolean busy = app_controller_busy(c);
    gboolean can_send = ready && session && app_controller_allows(c, "agent");
    gboolean can_stop = ready && session && app_controller_allows(c, "chat.abort");
    const char *text = gtk_editable_get_text(GTK_EDITABLE(UI(w, "message")));
    g_autofree char *trimmed = g_strdup(text);
    gtk_widget_set_visible(UI(w, "composer"), session);
    gtk_widget_set_sensitive(UI(w, "message"), can_send);
    set_action(w, "send", can_send && !busy && *g_strstrip(trimmed));
    gtk_widget_set_visible(UI(w, "stop"), can_stop && busy);
    set_action(w, "stop", can_stop && busy);
    set_action(w, "new", ready && app_controller_allows(c, "agent"));
    set_action(w, "diagnostics", ready && app_controller_allows(c, "diagnostics.capabilities"));
}

static void render_chat(Desktop *w, gboolean rebuild, const char *error)
{
    AppController *c = w->controller;
    const char *session = app_controller_session(c);
    AppState s = app_controller_state(c);
    gtk_stack_set_visible_child_name(GTK_STACK(UI(w, "body")), session || s == APP_READY ? "chat" : "empty");
    adw_navigation_page_set_title(ADW_NAVIGATION_PAGE(UI(w, "detail")), session ? session : "Chat");
    if (rebuild) {
        GtkWidget *history = UI(w, "history");
        clear_box(history);
        if (!session && s == APP_READY)
            gtk_box_append(GTK_BOX(history), label("Select a session or start a new chat"));
        if (error) gtk_box_append(GTK_BOX(history), label(error));
        size_t i;
        json_t *row;
        json_array_foreach(app_controller_messages(c), i, row) {
            const char *role = app_string(row, "role");
            const char *text = app_string(row, "text");
            if (!role) continue;
            const char *title = !strcmp(role, "assistant") ? "Assistant" : !strcmp(role, "user") ? "You" :
                                !strcmp(role, "tool") ? "Tool Result" : NULL;
            if (!title || !text || !*text) continue;
            GtkWidget *heading = label(title), *body = label(text);
            gtk_widget_add_css_class(heading, "heading");
            gtk_label_set_selectable(GTK_LABEL(body), TRUE);
            gtk_box_append(GTK_BOX(history), heading);
            gtk_box_append(GTK_BOX(history), body);
        }
    }
    const MetiqChatPreview *p = app_controller_preview(c);
    gtk_label_set_text(GTK_LABEL(UI(w, "preview")), or_empty(p->text));
    gtk_widget_set_visible(UI(w, "preview"), p->text && *p->text);
    const char *run = app_controller_run_status(c), *tool = app_controller_tool(c);
    g_autofree char *activity = run && tool ? g_strconcat(run, "\n", tool, NULL) : g_strdup(run ? run : tool);
    gtk_label_set_text(GTK_LABEL(UI(w, "activity")), or_empty(activity));
    composer_state(w);
}

typedef struct {
    Desktop *w;
    AppFence fence;
    char *id;
    const char *decision;
    GPtrArray *fields;
} PromptAction;

typedef struct {
    gchar *id;
    GtkEditable *entry;
    GPtrArray *options;
    gboolean multi;
} QuestionField;

static void field_free(gpointer data)
{
    QuestionField *f = data;
    g_free(f->id);
    g_ptr_array_unref(f->options);
    g_free(f);
}

static void prompt_free(gpointer data, GClosure *closure G_GNUC_UNUSED)
{
    PromptAction *a = data;
    g_free(a->id);
    g_clear_pointer(&a->fields, g_ptr_array_unref);
    g_free(a);
}

static PromptAction *prompt_action(Desktop *w, const char *id)
{
    PromptAction *a = g_new0(PromptAction, 1);
    a->w = w;
    a->id = g_strdup(id);
    a->fence = app_controller_fence(w->controller);
    return a;
}

static void decision_clicked(GtkButton *button G_GNUC_UNUSED, gpointer data)
{
    PromptAction *a = data;
    app_controller_approve(a->w->controller, a->fence, a->id, a->decision);
}

static void answer_clicked(GtkButton *button G_GNUC_UNUSED, gpointer data)
{
    PromptAction *a = data;
    g_autoptr(json_t) answers = json_object();
    for (guint i = 0; i < a->fields->len; i++) {
        QuestionField *f = a->fields->pdata[i];
        g_autoptr(json_t) values = json_array();
        for (guint j = 0; j < f->options->len; j++) {
            GtkCheckButton *option = f->options->pdata[j];
            if (gtk_check_button_get_active(option))
                json_array_append_new(values, json_string(gtk_check_button_get_label(option)));
        }
        if (f->entry) {
            g_autofree char *trimmed = g_strdup(gtk_editable_get_text(f->entry));
            if (*g_strstrip(trimmed)) json_array_append_new(values, json_string(trimmed));
        }
        if (!f->multi && json_array_size(values) > 1) {
            toast(a->w, "Choose an option or enter another answer, not both");
            return;
        }
        if (!json_array_size(values)) {
            toast(a->w, "Answer each question before submitting");
            return;
        }
        json_object_set(answers, f->id, values);
    }
    app_controller_answer(a->w->controller, a->fence, a->id, answers);
}

static gboolean visible_prompt(Desktop *w, const json_t *row)
{
    const char *session = app_string(row, "sessionKey");
    return !session || !*session || !g_strcmp0(session, app_controller_session(w->controller));
}

static GtkWidget *prompt_group(GtkWidget *parent, const char *title)
{
    GtkWidget *box = gtk_box_new(GTK_ORIENTATION_VERTICAL, 6);
    GtkWidget *heading = label(title);
    gtk_widget_add_css_class(heading, "heading");
    gtk_box_append(GTK_BOX(box), heading);
    gtk_box_append(GTK_BOX(parent), box);
    return box;
}

static void approval_rows(Desktop *w, const char *err)
{
    GtkWidget *parent = UI(w, "approvals");
    clear_box(parent);
    if (err) gtk_box_append(GTK_BOX(parent), label("Could not refresh approvals"));
    size_t i;
    json_t *row;
    json_array_foreach(app_controller_approvals(w->controller), i, row) {
        if (!visible_prompt(w, row)) continue;
        const char *id = app_string(row, "id"), *command = app_string(row, "commandText");
        GtkWidget *box = prompt_group(parent, "Command Approval");
        gtk_box_append(GTK_BOX(box), label(command ? command : "Command details unavailable"));
        const char *host = app_string(row, "host"), *cwd = app_string(row, "cwd");
        if (host) gtk_box_append(GTK_BOX(box), label(host));
        if (cwd) gtk_box_append(GTK_BOX(box), label(cwd));
        size_t j;
        json_t *warning;
        json_array_foreach(json_object_get(row, "analysis_warnings"), j, warning)
            if (json_is_string(warning)) gtk_box_append(GTK_BOX(box), label(json_string_value(warning)));
        if (!app_controller_allows(w->controller, "exec.approval.resolve")) continue;
        const json_t *decisions = json_object_get(row, "allowedDecisions");
        const char *choices[][2] = {{"deny", "_Deny"}, {"allow-once", "_Allow Once"}};
        GtkWidget *buttons = gtk_box_new(GTK_ORIENTATION_HORIZONTAL, 6);
        gtk_box_set_homogeneous(GTK_BOX(buttons), TRUE);
        gtk_box_append(GTK_BOX(box), buttons);
        for (guint j = 0; j < G_N_ELEMENTS(choices); j++) {
            if (!app_contains(decisions, choices[j][0]) || (!command && j)) continue;
            GtkWidget *b = gtk_button_new_with_mnemonic(choices[j][1]);
            PromptAction *a = prompt_action(w, id);
            a->decision = choices[j][0];
            g_signal_connect_data(b, "clicked", G_CALLBACK(decision_clicked), a, prompt_free, 0);
            gtk_box_append(GTK_BOX(buttons), b);
        }
    }
}

static void question_rows(Desktop *w, const char *err)
{
    GtkWidget *parent = UI(w, "questions");
    clear_box(parent);
    if (err) gtk_box_append(GTK_BOX(parent), label("Could not refresh questions"));
    size_t i;
    json_t *row;
    json_array_foreach(app_controller_questions(w->controller), i, row) {
        if (!visible_prompt(w, row)) continue;
        GtkWidget *box = prompt_group(parent, "Agent Question");
        PromptAction *a = prompt_action(w, app_string(row, "id"));
        a->fields = g_ptr_array_new_with_free_func(field_free);
        size_t j;
        json_t *q;
        gboolean supported = TRUE;
        json_array_foreach(json_object_get(row, "questions"), j, q) {
            const char *id = app_string(q, "questionId"), *question = app_string(q, "question");
            if (!id || !question || json_is_true(json_object_get(q, "isSecret"))) {
                supported = FALSE;
                break;
            }
            gtk_box_append(GTK_BOX(box), label(question));
            QuestionField *f = g_new0(QuestionField, 1);
            f->id = g_strdup(id);
            f->options = g_ptr_array_new();
            g_ptr_array_add(a->fields, f);
            json_t *options = json_object_get(q, "options"), *option;
            GtkCheckButton *first = NULL;
            gboolean multi = json_is_true(json_object_get(q, "multiSelect"));
            f->multi = multi;
            gboolean other = json_is_true(json_object_get(q, "isOther"));
            size_t k;
            json_array_foreach(options, k, option) {
                const char *name = app_string(option, "label");
                if (!name) { supported = FALSE; continue; }
                GtkWidget *b = gtk_check_button_new_with_label(name);
                GtkWidget *child = gtk_check_button_get_child(GTK_CHECK_BUTTON(b));
                if (GTK_IS_LABEL(child)) {
                    gtk_label_set_wrap(GTK_LABEL(child), TRUE);
                    gtk_label_set_wrap_mode(GTK_LABEL(child), PANGO_WRAP_WORD_CHAR);
                }
                if (!multi && first) gtk_check_button_set_group(GTK_CHECK_BUTTON(b), first);
                if (!first) first = GTK_CHECK_BUTTON(b);
                g_ptr_array_add(f->options, b);
                gtk_box_append(GTK_BOX(box), b);
                const char *description = app_string(option, "description");
                if (description) gtk_box_append(GTK_BOX(box), label(description));
            }
            if (!first || other) {
                GtkWidget *entry = gtk_entry_new();
                gtk_entry_set_max_length(GTK_ENTRY(entry), 4096);
                gtk_entry_set_placeholder_text(GTK_ENTRY(entry), first ? "Other answer" : "Answer");
                gtk_editable_set_width_chars(GTK_EDITABLE(entry), 8);
                accessible(entry, question);
                gtk_box_append(GTK_BOX(box), entry);
                f->entry = GTK_EDITABLE(entry);
            }
        }
        if (supported && a->fields->len && app_controller_allows(w->controller, "question.resolve")) {
            GtkWidget *b = gtk_button_new_with_mnemonic("Submit _Answers");
            gtk_widget_set_halign(b, GTK_ALIGN_START);
            g_signal_connect_data(b, "clicked", G_CALLBACK(answer_clicked), a, prompt_free, 0);
            gtk_box_append(GTK_BOX(box), b);
        } else {
            gtk_box_append(GTK_BOX(box), label("These questions cannot be answered here"));
            prompt_free(a, NULL);
        }
    }
}

static void render_sessions(Desktop *w)
{
    guint selected = GTK_INVALID_LIST_POSITION;
    gtk_string_list_splice(w->sessions, 0, g_list_model_get_n_items(G_LIST_MODEL(w->sessions)), NULL);
    const json_t *rows = json_object_get(app_controller_sessions(w->controller), "sessions");
    const char *session = app_controller_session(w->controller);
    size_t i;
    json_t *row;
    json_array_foreach(rows, i, row) {
        const char *key = app_string(row, "key");
        if (!key || !*key) continue;
        if (!g_strcmp0(key, session)) selected = g_list_model_get_n_items(G_LIST_MODEL(w->sessions));
        gtk_string_list_append(w->sessions, key);
    }
    if (session && selected == GTK_INVALID_LIST_POSITION) {
        selected = g_list_model_get_n_items(G_LIST_MODEL(w->sessions));
        gtk_string_list_append(w->sessions, session);
    }
    gtk_single_selection_set_selected(w->selection, selected);
}

static void select_session(Desktop *w, const char *key)
{
    if (g_strcmp0(app_controller_session(w->controller), key))
        gtk_editable_set_text(GTK_EDITABLE(UI(w, "message")), "");
    app_controller_select(w->controller, key);
    render_sessions(w);
    adw_navigation_split_view_set_show_content(ADW_NAVIGATION_SPLIT_VIEW(UI(w, "split")), TRUE);
}

static void session_activated(GtkListView *list G_GNUC_UNUSED, guint pos, gpointer data)
{
    Desktop *w = data;
    const char *key = gtk_string_list_get_string(w->sessions, pos);
    if (key) select_session(w, key);
}

static void factory_setup(GtkSignalListItemFactory *f G_GNUC_UNUSED, GtkListItem *item,
                          gpointer unused G_GNUC_UNUSED)
{
    GtkWidget *title = gtk_label_new(NULL);
    gtk_label_set_xalign(GTK_LABEL(title), 0);
    gtk_label_set_ellipsize(GTK_LABEL(title), PANGO_ELLIPSIZE_END);
    gtk_label_set_max_width_chars(GTK_LABEL(title), 26);
    gtk_widget_set_margin_top(title, 6);
    gtk_widget_set_margin_bottom(title, 6);
    gtk_list_item_set_child(item, title);
}

static void factory_bind(GtkSignalListItemFactory *f G_GNUC_UNUSED, GtkListItem *item,
                         gpointer unused G_GNUC_UNUSED)
{
    gtk_label_set_text(GTK_LABEL(gtk_list_item_get_child(item)),
                       gtk_string_object_get_string(GTK_STRING_OBJECT(gtk_list_item_get_item(item))));
}

static void profile_menu(Desktop *w)
{
    g_autoptr(GMenu) menu = g_menu_new();
    for (guint i = 0; i < w->rows->len; i++) {
        json_t *row = w->rows->pdata[i];
        g_autoptr(GMenuItem) item = g_menu_item_new(app_string(row, "endpoint"), NULL);
        g_menu_item_set_action_and_target(item, "app.profile", "s", app_string(row, "id"));
        g_menu_append_item(menu, item);
    }
    g_autoptr(GMenu) commands = g_menu_new();
    g_menu_append(commands, "Add Daemon…", "app.add");
    g_menu_append(commands, "Pair Selected Daemon…", "app.pair");
    g_menu_append_section(menu, NULL, G_MENU_MODEL(commands));
    gtk_menu_button_set_menu_model(GTK_MENU_BUTTON(UI(w, "profiles")), G_MENU_MODEL(menu));
}

static void connect_profile(Desktop *w, json_t *row, json_t *auth)
{
#ifdef METIQ_HAVE_SIGNER
    if (w->profile != row) app_signer_reset(w->window);
#endif
    w->profile = row;
    if (w->selected_path &&
        !g_file_set_contents_full(w->selected_path, app_string(row, "id"), -1,
                                  G_FILE_SET_CONTENTS_CONSISTENT | G_FILE_SET_CONTENTS_DURABLE, 0600, NULL))
        toast(w, "Could not remember the selected daemon");
    adw_navigation_split_view_set_show_content(ADW_NAVIGATION_SPLIT_VIEW(UI(w, "split")), TRUE);
    set_action(w, "pair", !g_strcmp0(app_string(row, "transport"), "local"));
    set_action(w, "device-key", !g_strcmp0(app_string(row, "transport"), "local"));
#ifdef METIQ_HAVE_SIGNER
    set_action(w, "nostr-signer", TRUE);
#endif
    gtk_editable_set_text(GTK_EDITABLE(UI(w, "message")), "");
    app_controller_connect(w->controller, row, auth, auth != NULL);
}

typedef struct {
    Desktop *w;
    AdwEntryRow *endpoint, *path;
    AdwPasswordEntryRow *code;
    json_t *existing;
    AppFence fence;
    gboolean rotate;
} Setup;

static void setup_free(gpointer data)
{
    Setup *s = data;
    json_decref(s->existing);
    g_free(s);
}

static gboolean pair_profile(Desktop *w, json_t *row, const char *path, const char *code,
                             gboolean existing, GError **error)
{
    g_autoptr(json_t) auth = code && *code ? json_pack("{s:s}", "bootstrapToken", code) :
                                          app_local_bootstrap(path, error);
    if (!auth) return FALSE;
    if (!existing && !metiq_profile_store_save(w->store, row, error)) return FALSE;
    if (!existing) {
        g_ptr_array_add(w->rows, json_incref(row));
        profile_menu(w);
    }
    connect_profile(w, row, auth);
    return TRUE;
}

static void setup_response(AdwAlertDialog *dialog, const char *response, gpointer data)
{
    Setup *s = data;
    Desktop *w = s->w;
    if (strcmp(response, "pair") || w->quitting || g_object_get_data(G_OBJECT(w->window), "deleting-device") ||
        s->fence.owner != app_controller_fence(w->controller).owner) return;
    g_autoptr(GError) error = NULL;
    const char *ep = gtk_editable_get_text(GTK_EDITABLE(s->endpoint));
    g_autoptr(json_t) row = s->existing && !s->rotate ? json_incref(s->existing) : app_local_profile(ep);
    g_autofree char *code = g_strdup(gtk_editable_get_text(GTK_EDITABLE(s->code)));
    gtk_editable_set_text(GTK_EDITABLE(s->code), "");
    if (!row || !pair_profile(w, row, gtk_editable_get_text(GTK_EDITABLE(s->path)),
                              code, s->existing && !s->rotate, &error)) {
        const char *body = g_error_matches(error, METIQ_ERROR, METIQ_ERROR_TRUST) ?
            "Select the daemon’s same-user, private bootstrap.json file, or ask an authorized operator for a setup code." :
            "Enter a literal loopback address and check that the profile store is writable.";
        AdwDialog *notice = adw_alert_dialog_new("Could Not Pair Daemon", body);
        adw_alert_dialog_add_response(ADW_ALERT_DIALOG(notice), "close", "Close");
        adw_dialog_present(notice, GTK_WIDGET(w->window));
    }
    app_wipe_entry_copy(code);
    (void)dialog;
}

static void present_setup_full(Desktop *w, json_t *existing, gboolean rotate)
{
    if (!w->store) { toast(w, "The profile store is not available"); return; }
    Setup *s = g_new0(Setup, 1);
    s->w = w;
    s->existing = json_incref(existing);
    s->rotate = rotate;
    s->fence = app_controller_fence(w->controller);
    AdwDialog *dialog = adw_alert_dialog_new(rotate ? "Rotate and Pair Device Key?" : "Trust This Daemon?",
        rotate ? "A new device key and profile will be paired with this daemon. This does not revoke the old device; remove its pairing separately when the new connection is ready." :
        "Confirm the address and the daemon’s bootstrap file before pairing. Pairing grants this device access to chats, questions and command approvals.");
    AdwAlertDialog *alert = ADW_ALERT_DIALOG(dialog);
    AdwPreferencesGroup *fields = ADW_PREFERENCES_GROUP(adw_preferences_group_new());
    s->endpoint = ADW_ENTRY_ROW(adw_entry_row_new());
    s->path = ADW_ENTRY_ROW(adw_entry_row_new());
    s->code = ADW_PASSWORD_ENTRY_ROW(adw_password_entry_row_new());
    adw_preferences_row_set_title(ADW_PREFERENCES_ROW(s->endpoint), "Daemon _address");
    adw_preferences_row_set_title(ADW_PREFERENCES_ROW(s->path), "_Bootstrap file");
    adw_preferences_row_set_title(ADW_PREFERENCES_ROW(s->code), "_Setup code (optional)");
    adw_preferences_row_set_use_underline(ADW_PREFERENCES_ROW(s->endpoint), TRUE);
    adw_preferences_row_set_use_underline(ADW_PREFERENCES_ROW(s->path), TRUE);
    adw_preferences_row_set_use_underline(ADW_PREFERENCES_ROW(s->code), TRUE);
    gtk_editable_set_text(GTK_EDITABLE(s->endpoint), existing ? app_string(existing, "endpoint") : "ws://127.0.0.1:18789/ws");
    gtk_editable_set_editable(GTK_EDITABLE(s->endpoint), !existing);
    g_autofree char *path = g_build_filename(g_get_home_dir(), ".metiq", "bootstrap.json", NULL);
    gtk_editable_set_text(GTK_EDITABLE(s->path), path);
    adw_preferences_group_add(fields, GTK_WIDGET(s->endpoint));
    adw_preferences_group_add(fields, GTK_WIDGET(s->path));
    adw_preferences_group_add(fields, GTK_WIDGET(s->code));
    adw_alert_dialog_set_extra_child(alert, GTK_WIDGET(fields));
    adw_alert_dialog_add_responses(alert, "cancel", "_Cancel", "pair", "_Trust and Pair", NULL);
    adw_alert_dialog_set_close_response(alert, "cancel");
    adw_alert_dialog_set_response_appearance(alert, "pair", ADW_RESPONSE_SUGGESTED);
    /* No adw_dialog_set_content_width(): AdwAlertDialog sizes itself, and on
     * libadwaita 1.5.0 (Ubuntu 24.04) setting it segfaults in measure. */
    g_object_set_data_full(G_OBJECT(dialog), "setup", s, setup_free);
    g_signal_connect(alert, "response", G_CALLBACK(setup_response), s);
    adw_dialog_present(dialog, GTK_WIDGET(w->window));
}

static void present_setup(Desktop *w, json_t *existing) { present_setup_full(w, existing, FALSE); }
static void add_profile(Desktop *w) { present_setup(w, NULL); }

typedef struct { Desktop *desktop; json_t *profile; guint64 owner; } DeviceDialog;

static void device_dialog_free(gpointer data)
{
    DeviceDialog *d = data;
    json_decref(d->profile);
    g_free(d);
}

static void fingerprint_work(GTask *task, gpointer source G_GNUC_UNUSED, gpointer data, GCancellable *cancel)
{
    MetiqVault *vault = g_object_get_data(G_OBJECT(task), "vault");
    g_autoptr(GError) error = NULL;
    char *fingerprint = metiq_vault_device_fingerprint(vault, data, cancel, &error);
    if (fingerprint) g_task_return_pointer(task, fingerprint, g_free);
    else g_task_return_error(task, g_steal_pointer(&error));
}

static void fingerprint_ready(GObject *source, GAsyncResult *result, gpointer data G_GNUC_UNUSED)
{
    g_autofree char *fingerprint = g_task_propagate_pointer(G_TASK(result), NULL);
    gtk_label_set_text(GTK_LABEL(source), fingerprint ? fingerprint : "Device key missing, locked, or unavailable");
}

static void device_deleted(GObject *source G_GNUC_UNUSED, GAsyncResult *result, gpointer data)
{
    GtkWindow *window = data;
    g_object_set_data(G_OBJECT(window), "deleting-device", NULL);
    gboolean ok = g_task_propagate_boolean(G_TASK(result), NULL);
    if (gtk_widget_get_visible(GTK_WIDGET(window))) {
        AdwDialog *notice = adw_alert_dialog_new(ok ? "Device Key Deleted" : "Could Not Delete Device Key",
            ok ? "Pair again to use this profile. Delete the old pairing on the daemon to revoke access there." :
                 "The profile is disconnected. Check Secret Service before trying again; credentials may be partially removed.");
        adw_alert_dialog_add_response(ADW_ALERT_DIALOG(notice), "close", "Close");
        adw_dialog_present(notice, GTK_WIDGET(window));
    }
    g_object_unref(window);
}

static void device_response(AdwAlertDialog *dialog G_GNUC_UNUSED, const char *response, gpointer data)
{
    DeviceDialog *d = data;
    Desktop *w = d->desktop;
    if (w->quitting || d->profile != w->profile || d->owner != app_controller_fence(w->controller).owner) return;
    if (!strcmp(response, "rotate")) present_setup_full(w, d->profile, TRUE);
    else if (!strcmp(response, "delete-confirmed")) {
        g_object_set_data(G_OBJECT(w->window), "deleting-device", GINT_TO_POINTER(1));
        app_controller_delete_device(w->controller, d->profile, device_deleted, g_object_ref(w->window));
    }
    else if (!strcmp(response, "delete")) {
        AdwAlertDialog *confirm = ADW_ALERT_DIALOG(adw_alert_dialog_new("Delete Device Key?",
            "Metiq will disconnect and remove this profile’s local device key and token. You must pair again. This does not revoke the old device on the daemon."));
        adw_alert_dialog_add_responses(confirm, "cancel", "_Cancel", "delete-confirmed", "_Delete Key", NULL);
        adw_alert_dialog_set_response_appearance(confirm, "delete-confirmed", ADW_RESPONSE_DESTRUCTIVE);
        adw_alert_dialog_set_close_response(confirm, "cancel");
        DeviceDialog *next = g_new(DeviceDialog, 1);
        *next = (DeviceDialog){w, json_incref(d->profile), d->owner};
        g_object_set_data_full(G_OBJECT(confirm), "device", next, device_dialog_free);
        g_signal_connect(confirm, "response", G_CALLBACK(device_response), next);
        adw_dialog_present(ADW_DIALOG(confirm), GTK_WIDGET(w->window));
    }
}

static void present_device_key(Desktop *w)
{
    DeviceDialog *d = g_new(DeviceDialog, 1);
    *d = (DeviceDialog){w, json_incref(w->profile), app_controller_fence(w->controller).owner};
    AdwAlertDialog *dialog = ADW_ALERT_DIALOG(adw_alert_dialog_new("Gateway Device Key",
        "This Ed25519 fingerprint identifies the selected device to the daemon. It is separate from your Nostr identity."));
    GtkLabel *fingerprint = GTK_LABEL(gtk_label_new("Reading device fingerprint…"));
    gtk_label_set_wrap(fingerprint, TRUE);
    gtk_label_set_wrap_mode(fingerprint, PANGO_WRAP_CHAR);
    gtk_label_set_selectable(fingerprint, TRUE);
    adw_alert_dialog_set_extra_child(dialog, GTK_WIDGET(fingerprint));
    adw_alert_dialog_add_responses(dialog, "close", "_Close", "rotate", "_Rotate and Pair…", "delete", "_Delete Key…", NULL);
    adw_alert_dialog_set_close_response(dialog, "close");
    g_object_set_data_full(G_OBJECT(dialog), "device", d, device_dialog_free);
    g_signal_connect(dialog, "response", G_CALLBACK(device_response), d);
    g_autoptr(GTask) task = g_task_new(fingerprint, NULL, fingerprint_ready, NULL);
    g_task_set_task_data(task, app_profile_slot(w->profile), g_free);
    g_object_set_data_full(G_OBJECT(task), "vault", metiq_vault_ref(w->vault), (GDestroyNotify)metiq_vault_unref);
    g_task_run_in_thread(task, fingerprint_work);
    adw_dialog_present(ADW_DIALOG(dialog), GTK_WIDGET(w->window));
}

static void diag_closed(AdwDialog *dialog G_GNUC_UNUSED, Desktop *w)
{
    w->diagnostics = NULL;
    w->status = NULL;
}

static void diagnostics(Desktop *w)
{
    if (w->diagnostics) return;
    w->diagnostics = adw_dialog_new();
    adw_dialog_set_title(w->diagnostics, "Daemon Status");
    adw_dialog_set_content_width(w->diagnostics, 540);
    adw_dialog_set_content_height(w->diagnostics, 420);
    AdwToolbarView *page = ADW_TOOLBAR_VIEW(adw_toolbar_view_new());
    adw_toolbar_view_add_top_bar(page, adw_header_bar_new());
    GtkWidget *scroll = gtk_scrolled_window_new();
    gtk_scrolled_window_set_policy(GTK_SCROLLED_WINDOW(scroll), GTK_POLICY_NEVER, GTK_POLICY_AUTOMATIC);
    w->status = GTK_LABEL(label("Loading capabilities…"));
    gtk_label_set_selectable(w->status, TRUE);
    gtk_widget_set_valign(GTK_WIDGET(w->status), GTK_ALIGN_START);
    gtk_widget_set_margin_start(GTK_WIDGET(w->status), 18);
    gtk_widget_set_margin_end(GTK_WIDGET(w->status), 18);
    gtk_widget_set_margin_top(GTK_WIDGET(w->status), 16);
    gtk_scrolled_window_set_child(GTK_SCROLLED_WINDOW(scroll), GTK_WIDGET(w->status));
    adw_toolbar_view_set_content(page, scroll);
    adw_dialog_set_child(w->diagnostics, GTK_WIDGET(page));
    g_signal_connect(w->diagnostics, "closed", G_CALLBACK(diag_closed), w);
    adw_dialog_present(w->diagnostics, GTK_WIDGET(w->window));
    app_controller_diagnostics(w->controller);
}

static void preview_setting(AdwSwitchRow *row, GParamSpec *pspec G_GNUC_UNUSED, Desktop *w)
{
    gtk_label_set_selectable(GTK_LABEL(UI(w, "preview")), adw_switch_row_get_active(row));
}

static void finish_quit(Desktop *w)
{
    if (app_controller_state(w->controller) != APP_STOPPED) return;
#ifdef METIQ_HAVE_SIGNER
    if (app_signer_busy(w->window)) return;
#endif
#ifdef METIQ_HAVE_PORTAL
    if (w->portal_pending) return;
#endif
    if (w->held) { g_application_release(G_APPLICATION(w->app)); w->held = FALSE; }
    g_application_quit(G_APPLICATION(w->app));
}

#ifdef METIQ_HAVE_PORTAL
static void portal_done(GObject *source, GAsyncResult *result, gpointer data)
{
    Desktop *w = data;
    g_autoptr(GError) error = NULL;
    gboolean granted = xdp_portal_request_background_finish(XDP_PORTAL(source), result, &error);
    w->portal_pending = FALSE;
    if (w->quitting) { finish_quit(w); return; }
    toast(w, granted ? "Background settings updated" : "The desktop did not grant the background request");
}

static void portal_clicked(GtkButton *button, Desktop *w)
{
    if (w->portal_pending || w->quitting) return;
    if (!w->portal) w->portal = xdp_portal_initable_new(NULL);
    if (!w->portal) { toast(w, "The background portal is not available"); return; }
    gboolean enable = g_object_get_data(G_OBJECT(button), "enable-login") != NULL;
    GPtrArray *command = NULL;
    if (enable) {
        command = g_ptr_array_new();
        g_ptr_array_add(command, "metiq-desktop");
        g_ptr_array_add(command, "--background");
    }
    w->portal_pending = TRUE;
    xdp_portal_request_background(w->portal, NULL,
        "Keep receiving daemon updates without an open window", command,
        enable ? XDP_BACKGROUND_FLAG_AUTOSTART : XDP_BACKGROUND_FLAG_NONE,
        w->portal_cancel, portal_done, w);
}

static void add_portal_preference(AdwPreferencesGroup *group, Desktop *w, gboolean enable)
{
    GtkWidget *row = adw_action_row_new();
    GtkWidget *button = gtk_button_new_with_mnemonic(enable ? "_Enable" : "_Disable");
    adw_preferences_row_set_title(ADW_PREFERENCES_ROW(row), enable ? "Launch at Login" : "Stop Launching at Login");
    gtk_widget_set_valign(button, GTK_ALIGN_CENTER);
    accessible(button, enable ? "Enable Launch at Login" : "Disable Launch at Login");
    if (enable) g_object_set_data(G_OBJECT(button), "enable-login", GINT_TO_POINTER(1));
    adw_action_row_add_suffix(ADW_ACTION_ROW(row), button);
    adw_action_row_set_activatable_widget(ADW_ACTION_ROW(row), button);
    g_signal_connect(button, "clicked", G_CALLBACK(portal_clicked), w);
    adw_preferences_group_add(group, row);
}
#endif

static void settings(Desktop *w)
{
    AdwPreferencesDialog *dialog = ADW_PREFERENCES_DIALOG(adw_preferences_dialog_new());
    AdwPreferencesPage *page = ADW_PREFERENCES_PAGE(adw_preferences_page_new());
    adw_preferences_page_set_title(page, "General");
    AdwPreferencesGroup *group = ADW_PREFERENCES_GROUP(adw_preferences_group_new());
    adw_preferences_group_set_title(group, "Chat");
    GtkWidget *select = adw_switch_row_new();
    adw_preferences_row_set_title(ADW_PREFERENCES_ROW(select), "Selectable Reply Preview");
    adw_action_row_set_subtitle(ADW_ACTION_ROW(select), "Select and copy text while a reply is streaming");
    adw_switch_row_set_active(ADW_SWITCH_ROW(select), gtk_label_get_selectable(GTK_LABEL(UI(w, "preview"))));
    g_signal_connect(select, "notify::active", G_CALLBACK(preview_setting), w);
    adw_preferences_group_add(group, select);
    adw_preferences_page_add(page, group);
#ifdef METIQ_HAVE_PORTAL
    AdwPreferencesGroup *background = ADW_PREFERENCES_GROUP(adw_preferences_group_new());
    adw_preferences_group_set_title(background, "Background");
    adw_preferences_group_set_description(background, "Keep the selected daemon available when logging in");
    add_portal_preference(background, w, TRUE);
    add_portal_preference(background, w, FALSE);
    adw_preferences_page_add(page, background);
#endif
    adw_preferences_dialog_add(dialog, page);
    adw_dialog_present(ADW_DIALOG(dialog), GTK_WIDGET(w->window));
}

static void change(AppController *c, AppChange which, const char *detail, gpointer data)
{
    Desktop *w = data;
    if (which == APP_STATE && app_controller_state(c) == APP_STOPPED) {
        finish_quit(w);
        return;
    }
    if (w->quitting) return;
    if (which == APP_STATE) {
        AppState s = app_controller_state(c);
        GtkWidget *banner = UI(w, "banner");
        adw_banner_set_revealed(ADW_BANNER(banner), s != APP_READY && s != APP_DISCONNECTED);
        adw_banner_set_title(ADW_BANNER(banner), detail ? detail :
                            s == APP_PAIRING ? "Pairing the device…" : "Connecting to the daemon…");
        gboolean retry = s == APP_DENIED || s == APP_LOCKED || s == APP_FAILED || s == APP_UNSUPPORTED;
        adw_banner_set_button_label(ADW_BANNER(banner), retry ? "Reconnect" : NULL);
        set_action(w, "reconnect", retry && w->profile);
        if (s != APP_READY) {
            adw_status_page_set_title(ADW_STATUS_PAGE(UI(w, "empty")), w->profile ? "Daemon Profile" : "Add a Daemon");
            adw_status_page_set_description(ADW_STATUS_PAGE(UI(w, "empty")),
                w->profile ? "Use Daemon Profiles to pair or select a daemon" : "Pair Metiq with a local daemon to start a chat");
            gtk_widget_set_visible(UI(w, "add"), !w->profile);
            if (w->status) gtk_label_set_text(w->status, "Disconnected");
        } else {
            if (!w->held) { g_application_hold(G_APPLICATION(w->app)); w->held = TRUE; }
        }
        render_sessions(w);
        render_chat(w, TRUE, NULL);
        approval_rows(w, NULL);
        question_rows(w, NULL);
    } else if (which == APP_CHAT || which == APP_HISTORY) render_chat(w, which == APP_HISTORY, detail);
    else if (which == APP_SESSIONS) render_sessions(w);
    else if (which == APP_APPROVALS) approval_rows(w, detail);
    else if (which == APP_QUESTIONS) question_rows(w, detail);
    else if (which == APP_NOTICE) toast(w, detail);
    else if (which == APP_STATUS && w->status) {
        const json_t *payload = app_controller_status(c);
        g_autofree char *text = payload ? json_dumps(payload, JSON_INDENT(2) | JSON_SORT_KEYS) : NULL;
        gtk_label_set_text(w->status, text ? text : "Capabilities are unavailable");
    }
#ifdef METIQ_SMOKE
    smoke_changed(w, which);
#endif
}

#ifdef METIQ_HAVE_SIGNER
static gboolean signer_idle(gpointer data)
{
    finish_quit(data);
    return G_SOURCE_REMOVE;
}
#endif

static void quit(Desktop *w)
{
    if (w->quitting) return;
    w->quitting = TRUE;
#ifdef METIQ_HAVE_SIGNER
    app_signer_on_idle(w->window, signer_idle, w);
    app_signer_reset(w->window);
    if (app_signer_busy(w->window) && !w->held) {
        g_application_hold(G_APPLICATION(w->app));
        w->held = TRUE;
    }
#endif
#ifdef METIQ_HAVE_PORTAL
    g_cancellable_cancel(w->portal_cancel);
#endif
    gtk_widget_set_visible(GTK_WIDGET(w->window), FALSE);
    app_controller_quit(w->controller);
}

static gboolean close_window(GtkWindow *window, Desktop *w)
{
    if (!w->held && !w->profile) quit(w);
    else {
        if (!w->held) { g_application_hold(G_APPLICATION(w->app)); w->held = TRUE; }
        gtk_widget_set_visible(GTK_WIDGET(window), FALSE);
    }
    return TRUE;
}

static void action(GSimpleAction *action, GVariant *target, gpointer data)
{
    Desktop *w = data;
    if (!w->window || w->quitting) return;
    const char *name = g_action_get_name(G_ACTION(action));
    if (g_object_get_data(G_OBJECT(w->window), "deleting-device") && strcmp(name, "quit") && strcmp(name, "close")) {
        toast(w, "Wait for the device key deletion to finish");
        return;
    }
    if (!strcmp(name, "quit")) quit(w);
    else if (!strcmp(name, "close")) gtk_window_close(w->window);
    else if (!strcmp(name, "add")) add_profile(w);
    else if (!strcmp(name, "pair") && w->profile) present_setup(w, w->profile);
    else if (!strcmp(name, "device-key") && w->profile) present_device_key(w);
#ifdef METIQ_HAVE_SIGNER
    else if (!strcmp(name, "nostr-signer") && w->profile) {
        g_autofree char *slot = app_profile_slot(w->profile);
        app_signer_present(w->window, slot);
    }
#endif
    else if (!strcmp(name, "reconnect") && w->profile) connect_profile(w, w->profile, NULL);
    else if (!strcmp(name, "profile")) {
        const char *id = g_variant_get_string(target, NULL);
        for (guint i = 0; i < w->rows->len; i++) {
            json_t *row = w->rows->pdata[i];
            if (!g_strcmp0(id, app_string(row, "id"))) {
                if (row != w->profile) connect_profile(w, row, NULL);
                break;
            }
        }
    } else if (!strcmp(name, "new")) {
        g_autofree char *key = g_uuid_string_random();
        select_session(w, key);
        gtk_widget_grab_focus(UI(w, "message"));
    } else if (!strcmp(name, "send")) {
        GtkEditable *entry = GTK_EDITABLE(UI(w, "message"));
        g_autofree char *text = g_strdup(gtk_editable_get_text(entry));
        app_controller_send(w->controller, g_strstrip(text));
        gtk_editable_set_text(entry, "");
    } else if (!strcmp(name, "stop")) app_controller_abort(w->controller);
    else if (!strcmp(name, "diagnostics")) diagnostics(w);
    else if (!strcmp(name, "preferences")) settings(w);
    else if (!strcmp(name, "about")) {
        AdwDialog *dialog = adw_about_dialog_new();
        adw_about_dialog_set_application_name(ADW_ABOUT_DIALOG(dialog), "Metiq");
        adw_about_dialog_set_application_icon(ADW_ABOUT_DIALOG(dialog), METIQ_APP_ID);
        adw_dialog_present(dialog, GTK_WIDGET(w->window));
    }
}

static void send_enter(GtkEntry *entry G_GNUC_UNUSED, Desktop *w)
{
    g_action_group_activate_action(G_ACTION_GROUP(w->app), "send", NULL);
}

static void message_changed(GtkEditable *entry G_GNUC_UNUSED, Desktop *w) { composer_state(w); }

static void scroll_position(GtkAdjustment *a, Desktop *w)
{
    w->follow_chat = gtk_adjustment_get_upper(a) - gtk_adjustment_get_page_size(a) -
                      gtk_adjustment_get_value(a) < 24;
}

static void scroll_extent(GtkAdjustment *a, Desktop *w)
{
    if (w->follow_chat)
        gtk_adjustment_set_value(a, gtk_adjustment_get_upper(a) - gtk_adjustment_get_page_size(a));
}

#ifndef METIQ_SMOKE
static void load_profiles(Desktop *w)
{
    g_autofree char *dir = g_build_filename(g_get_user_config_dir(), "metiq-desktop", "profiles", NULL);
    g_autoptr(GError) error = NULL;
    w->store = metiq_profile_store_new_directory(dir, &error);
    if (!w->store) { toast(w, "Could not open the daemon profile store"); return; }
    w->selected_path = g_build_filename(dir, "selected", NULL);
    g_autoptr(GFile) selected = g_file_new_for_path(w->selected_path);
    g_autoptr(GFileInputStream) saved = g_file_read(selected, NULL, NULL);
    if (saved) {
        char id[37] = {0};
        gsize n = 0;
        if (g_input_stream_read_all(G_INPUT_STREAM(saved), id, sizeof id, &n, NULL, NULL) &&
            n == sizeof id - 1 && g_uuid_string_is_valid(id))
            w->selected_id = g_strdup(id);
    }
    GDir *files = g_dir_open(dir, 0, NULL);
    if (!files) return;
    const char *name;
    gboolean invalid = FALSE;
    while ((name = g_dir_read_name(files))) {
        if (!g_str_has_suffix(name, ".json")) continue;
        g_autofree char *id = g_strndup(name, strlen(name) - 5);
        json_t *row = metiq_profile_store_load(w->store, id, NULL);
        if (row) g_ptr_array_add(w->rows, row);
        else invalid = TRUE;
    }
    g_dir_close(files);
    if (invalid) toast(w, "Some profiles could not be loaded");
}

#endif

static void activate(GApplication *app, gpointer data)
{
    Desktop *w = data;
    if (w->window) {
        if (!w->launch_hidden) gtk_window_present(w->window);
        return;
    }
    w->ui = gtk_builder_new_from_resource("/org/metiq/Desktop/window.ui");
    w->window = GTK_WINDOW(UI(w, "window"));
    gtk_window_set_application(w->window, GTK_APPLICATION(app));
    g_signal_connect(w->window, "close-request", G_CALLBACK(close_window), w);
    w->rows = g_ptr_array_new_with_free_func((GDestroyNotify)json_decref);
    w->sessions = gtk_string_list_new(NULL);
    w->selection = gtk_single_selection_new(G_LIST_MODEL(g_object_ref(w->sessions)));
    gtk_single_selection_set_autoselect(w->selection, FALSE);
    GtkListView *list = GTK_LIST_VIEW(UI(w, "sessions"));
    gtk_list_view_set_model(list, GTK_SELECTION_MODEL(w->selection));
    g_autoptr(GtkListItemFactory) factory = gtk_signal_list_item_factory_new();
    g_signal_connect(factory, "setup", G_CALLBACK(factory_setup), NULL);
    g_signal_connect(factory, "bind", G_CALLBACK(factory_bind), NULL);
    gtk_list_view_set_factory(list, factory);
    g_signal_connect(list, "activate", G_CALLBACK(session_activated), w);
    g_signal_connect(UI(w, "message"), "activate", G_CALLBACK(send_enter), w);
    g_signal_connect(UI(w, "message"), "changed", G_CALLBACK(message_changed), w);
    GtkAdjustment *scroll = gtk_scrolled_window_get_vadjustment(GTK_SCROLLED_WINDOW(UI(w, "chat_scroll")));
    w->follow_chat = TRUE;
    g_signal_connect(scroll, "value-changed", G_CALLBACK(scroll_position), w);
    g_signal_connect(scroll, "changed", G_CALLBACK(scroll_extent), w);
    accessible(UI(w, "message"), "Message");
    accessible(UI(w, "profiles"), "Daemon Profiles");
    accessible(UI(w, "menu"), "Main Menu");
    accessible(UI(w, "stop"), "Stop Reply");
    accessible(UI(w, "sessions"), "Sessions");

    g_autoptr(GMenu) menu = g_menu_new();
    g_menu_append(menu, "New Chat", "app.new");
    g_menu_append(menu, "Daemon Status", "app.diagnostics");
    g_menu_append(menu, "Gateway Device Key…", "app.device-key");
#ifdef METIQ_HAVE_SIGNER
    g_menu_append(menu, "Nostr Signer…", "app.nostr-signer");
    set_action(w, "nostr-signer", FALSE);
#endif
    set_action(w, "device-key", FALSE);
    g_autoptr(GMenu) end = g_menu_new();
    g_menu_append(end, "Preferences", "app.preferences");
    g_menu_append(end, "About Metiq", "app.about");
    g_menu_append_section(menu, NULL, G_MENU_MODEL(end));
    gtk_menu_button_set_menu_model(GTK_MENU_BUTTON(UI(w, "menu")), G_MENU_MODEL(menu));

#ifdef METIQ_SMOKE
    g_autoptr(MetiqVault) vault = smoke_vault();
    w->store = metiq_profile_store_new_memory();
#else
    g_autoptr(MetiqVault) vault = metiq_vault_new_secret_service();
    load_profiles(w);
#endif
    w->vault = metiq_vault_ref(vault);
    w->controller = app_controller_new(vault, change, w);
    profile_menu(w);
    set_action(w, "pair", FALSE);
    change(w->controller, APP_STATE, NULL, w);
    for (guint i = 0; i < w->rows->len; i++) {
        json_t *row = w->rows->pdata[i];
        if (w->rows->len == 1 || !g_strcmp0(w->selected_id, app_string(row, "id"))) {
            connect_profile(w, row, NULL);
            break;
        }
    }
    adw_navigation_split_view_set_show_content(ADW_NAVIGATION_SPLIT_VIEW(UI(w, "split")), TRUE);
    if (!w->launch_hidden) gtk_window_present(w->window);
    else if (w->profile) {
        if (!w->held) { g_application_hold(app); w->held = TRUE; }
    } else quit(w);
#ifdef METIQ_SMOKE
    smoke_start(w);
#endif
}

#ifndef METIQ_SMOKE
static int command_line(GApplication *app, GApplicationCommandLine *cmd, Desktop *w)
{
    GVariantDict *options = g_application_command_line_get_options_dict(cmd);
    w->launch_hidden = g_variant_dict_contains(options, "background");
    g_application_activate(app);
    w->launch_hidden = FALSE;
    return 0;
}
#endif

#define ACTION(n, p) {.name = n, .activate = action, .parameter_type = p}
int main(int argc, char **argv)
{
    g_autoptr(AdwApplication) app = adw_application_new(METIQ_APP_ID, METIQ_FLAGS);
    Desktop w = {.app = app};
    const GActionEntry actions[] = {
        ACTION("add", NULL), ACTION("pair", NULL), ACTION("profile", "s"), ACTION("reconnect", NULL),
        ACTION("new", NULL), ACTION("send", NULL), ACTION("stop", NULL), ACTION("close", NULL),
        ACTION("quit", NULL), ACTION("about", NULL), ACTION("diagnostics", NULL), ACTION("preferences", NULL),
        ACTION("device-key", NULL),
#ifdef METIQ_HAVE_SIGNER
        ACTION("nostr-signer", NULL),
#endif
    };
    g_action_map_add_action_entries(G_ACTION_MAP(app), actions, G_N_ELEMENTS(actions), &w);
    gtk_application_set_accels_for_action(GTK_APPLICATION(app), "app.new", (const char *[]){"<Primary>n", NULL});
    gtk_application_set_accels_for_action(GTK_APPLICATION(app), "app.preferences", (const char *[]){"<Primary>comma", NULL});
    gtk_application_set_accels_for_action(GTK_APPLICATION(app), "app.close", (const char *[]){"<Primary>w", NULL});
    gtk_application_set_accels_for_action(GTK_APPLICATION(app), "app.quit", (const char *[]){"<Primary>q", NULL});
#ifndef METIQ_SMOKE
    g_application_add_main_option(G_APPLICATION(app), "background", 0, G_OPTION_FLAG_NONE,
                                  G_OPTION_ARG_NONE, "Run without an open window", NULL);
    g_signal_connect(app, "command-line", G_CALLBACK(command_line), &w);
#endif
#ifdef METIQ_HAVE_PORTAL
    w.portal_cancel = g_cancellable_new();
#endif
    g_signal_connect(app, "activate", G_CALLBACK(activate), &w);
    int status = g_application_run(G_APPLICATION(app), argc, argv);
    if (w.controller) {
        app_controller_quit(w.controller);
        app_controller_free(w.controller);
        gtk_window_destroy(w.window);
    }
    g_clear_object(&w.ui);
    g_clear_object(&w.sessions);
    g_clear_object(&w.selection);
    g_clear_pointer(&w.rows, g_ptr_array_unref);
    metiq_profile_store_free(w.store);
    metiq_vault_unref(w.vault);
    g_free(w.selected_path);
    g_free(w.selected_id);
#ifdef METIQ_HAVE_PORTAL
    g_clear_object(&w.portal_cancel);
    g_clear_object(&w.portal);
#endif
    return status ? status : w.exit_status;
}

#ifdef METIQ_SMOKE
#include "../../tests/smoke.h"
#endif
