#include "onboarding.h"
#include "desktop-storage-lifecycle.h"
#include "service-controller.h"
#include "trust.h"
#include "vault-private.h"
#include <sodium.h>

typedef struct {
    AdwDialog *dialog;
    AdwNavigationView *navigation;
    GtkBox *body;
    AdwPreferencesGroup *group;
    Desktop *desktop;
    MetiqVault *vault;
    MetiqOnboardingChoose choose;
    gpointer data;
    GSubprocess *helper;
    GDataInputStream *output;
    GCancellable *cancel;
    char *phase, *endpoint, *binding, *notice, *backup;
    GtkEditable *fields[7];
    AdwComboRow *mode;
    gboolean busy, closed, autostart, authenticated, service_running, pairing_status;
} Wizard;

static void render(Wizard *);
static void submit(Wizard *, const char *, json_t *);

static void close_pipe(Wizard *w)
{
    if (w->helper) g_output_stream_close(g_subprocess_get_stdin_pipe(w->helper), NULL, NULL);
}

static void closed(AdwDialog *dialog G_GNUC_UNUSED, gpointer data)
{
    Wizard *w = data;
    w->closed = TRUE;
    g_cancellable_cancel(w->cancel);
    if (!w->busy) close_pipe(w);
}

static void destroy(gpointer data)
{
    Wizard *w = data;
    close_pipe(w);
    g_clear_object(&w->output);
    g_clear_object(&w->helper);
    g_clear_object(&w->cancel);
    metiq_vault_unref(w->vault);
    app_wipe_entry_copy(w->backup);
    g_free(w->backup); g_free(w->phase); g_free(w->endpoint); g_free(w->binding); g_free(w->notice);
    g_free(w);
}

static json_t *profile(Wizard *w)
{
    g_autoptr(json_t) row = json_pack("{s:i,s:s,s:s,s:s,s:s}", "schema_version", 1,
        "id", w->binding, "credential_ref", w->binding, "transport", "local", "endpoint", w->endpoint);
    return row && metiq_profile_validate(row, NULL) ? json_incref(row) : NULL;
}

static json_t *exchange(Wizard *w, json_t *request, GCancellable *cancel)
{
    if (!w->helper) return NULL;
    g_autofree char *wire = json_dumps(request, JSON_COMPACT);
    if (!wire) return NULL;
    GOutputStream *input = g_subprocess_get_stdin_pipe(w->helper);
    gboolean sent = g_output_stream_write_all(input, wire, strlen(wire), NULL, cancel, NULL) &&
        g_output_stream_write_all(input, "\n", 1, NULL, cancel, NULL);
    app_wipe_entry_copy(wire);
    if (!sent) return NULL;
    g_autoptr(GString) line = g_string_sized_new(256);
    while (line->len < 65536) {
        guint8 byte;
        if (g_input_stream_read(G_INPUT_STREAM(w->output), &byte, 1, cancel, NULL) != 1) break;
        if (byte == '\n') {
            json_t *reply = json_loadb(line->str, line->len, JSON_REJECT_DUPLICATES, NULL);
            app_wipe_entry_copy(line->str);
            return reply;
        }
        g_string_append_c(line, (char) byte);
    }
    app_wipe_entry_copy(line->str);
    return NULL;
}

static json_t *paired(Wizard *w, json_t *request, GCancellable *cancel, gboolean authenticate)
{
    g_autoptr(json_t) row = profile(w);
    if (!row) return NULL;
    g_autofree char *slot = app_profile_slot(row);
    g_autoptr(GError) error = NULL;
    g_autofree char *token = vault_load(w->vault, slot, "device-token", cancel, &error);
    unsigned char seed[32] = {0};
    if (error || !vault_seed(w->vault, slot, !authenticate && !token, seed, cancel, &error)) {
        sodium_memzero(seed, sizeof seed);
        app_wipe_entry_copy(token);
        return NULL;
    }
    g_autofree char *encoded = g_base64_encode(seed, sizeof seed);
    sodium_memzero(seed, sizeof seed);
    json_object_set_new(request, "seed", json_string(encoded));
    app_wipe_entry_copy(encoded);
    g_autoptr(json_t) reply = NULL;
    if (!token && !authenticate) {
        reply = exchange(w, request, cancel);
        const char *issued = app_string(reply, "deviceToken");
        if (!issued || !*issued) return g_steal_pointer(&reply);
        /* Finish the local credential commit even if the user just closed. */
        if (!vault_store(w->vault, slot, "device-token", issued, NULL, NULL)) return NULL;
        token = g_strdup(issued);
        json_object_del(reply, "deviceToken");
    }
    if (!token) return NULL;
    json_object_set_new(request, "deviceToken", json_string(token));
    app_wipe_entry_copy(token);
    json_object_set_new(request, "action", json_string(authenticate ? "authenticate" : "confirm"));
    return exchange(w, request, cancel);
}

static void worker(GTask *task, gpointer source, gpointer data, GCancellable *cancel)
{
    Wizard *w = g_object_get_data(source, "metiq-onboarding");
    json_t *request = data;
    const char *action = app_string(request, "action");
    if (!g_strcmp0(action, "discover") || !g_strcmp0(action, "install-helpers")) {
        gboolean installing = !strcmp(action, "install-helpers");
        close_pipe(w);
        if (w->helper) g_subprocess_wait(w->helper, cancel, NULL);
        if (g_cancellable_is_cancelled(cancel)) {
            g_task_return_error_if_cancelled(task);
            return;
        }
        g_clear_object(&w->output);
        g_clear_object(&w->helper);
        g_autofree char *metadata = g_build_filename(g_get_user_config_dir(), "metiq-desktop", NULL);
        if (installing && !metiq_service_onboarding_install(cancel)) {
            g_task_return_pointer(task, NULL, NULL);
            return;
        }
        gboolean needs_helpers = FALSE;
        w->helper = metiq_service_onboarding_launch(metadata, &needs_helpers);
        if (needs_helpers && !installing) {
            g_task_return_pointer(task, json_pack("{s:s}", "phase", "installing"), (GDestroyNotify)json_decref);
            return;
        }
        if (w->helper) w->output = g_data_input_stream_new(g_subprocess_get_stdout_pipe(w->helper));
        if (installing) {
            action = "discover";
            json_object_set_new(request, "action", json_string(action));
        }
    }
    json_t *reply = (!g_strcmp0(action, "pair") || !g_strcmp0(action, "authenticate")) ?
        paired(w, request, cancel, !g_strcmp0(action, "authenticate")) : exchange(w, request, cancel);
    g_task_return_pointer(task, reply, (GDestroyNotify)json_decref);
}

static void service_call(Wizard *, MetiqServiceOperation);

static void service_done(GObject *source, GAsyncResult *result, gpointer data)
{
    g_autoptr(AdwDialog) dialog = data;
    Wizard *w = g_object_get_data(G_OBJECT(dialog), "metiq-onboarding");
    MetiqServiceOperation op = GPOINTER_TO_INT(g_object_get_data(G_OBJECT(dialog), "service-op"));
    MetiqServiceResult current = metiq_service_finish(METIQ_SERVICE_CONTROLLER(source), result);
    if (w->closed) { close_pipe(w); return; }
    if (w->pairing_status) {
        w->pairing_status = FALSE;
        w->service_running = current.outcome == METIQ_SERVICE_OBSERVED && !g_strcmp0(current.state, "running");
        submit(w, "pair", NULL);
        return;
    }
    if (!current.state || current.outcome != METIQ_SERVICE_OBSERVED) {
        w->authenticated = FALSE;
        g_free(w->notice); w->notice = g_strdup("Setup is committed. Service setup was not confirmed. Check status and retry.");
        w->busy = FALSE; render(w); return;
    }
    if (w->authenticated) {
        w->authenticated = FALSE;
        w->busy = FALSE;
        g_autoptr(json_t) row = profile(w);
        if (!strcmp(current.state, "running") && row && metiq_storage_record_managed_service(row, "systemd-user")) {
            g_free(w->phase); w->phase = g_strdup("ready");
            w->choose(w->data, row);
        } else {
            g_free(w->notice); w->notice = g_strdup("Service status or the offline storage association could not be confirmed.");
        }
        render(w);
    } else if (op == METIQ_SERVICE_STATUS && !strcmp(current.state, "not-installed"))
        service_call(w, METIQ_SERVICE_INSTALL);
    else if (op != METIQ_SERVICE_START && strcmp(current.state, "running"))
        service_call(w, METIQ_SERVICE_START);
    else if (!strcmp(current.state, "running")) {
        w->service_running = TRUE;
        submit(w, "authenticate", NULL);
    } else {
        w->busy = FALSE;
        g_free(w->notice); w->notice = g_strdup("The service is not running yet. Check status and resume service setup.");
        render(w);
    }
}

static void service_call(Wizard *w, MetiqServiceOperation op)
{
    g_object_set_data(G_OBJECT(w->dialog), "service-op", GINT_TO_POINTER(op));
    if (op == METIQ_SERVICE_INSTALL)
        metiq_service_install(metiq_service_controller_local(), w->autostart, w->cancel, service_done, g_object_ref(w->dialog));
    else
        metiq_service_call(metiq_service_controller_local(), op, w->cancel, service_done, g_object_ref(w->dialog));
}

static void received(GObject *source, GAsyncResult *result, gpointer data G_GNUC_UNUSED)
{
    Wizard *w = g_object_get_data(source, "metiq-onboarding");
    g_autoptr(json_t) reply = g_task_propagate_pointer(G_TASK(result), NULL);
    if (w->closed) { close_pipe(w); return; }
    w->busy = FALSE;
    const char *phase = app_string(reply, "phase");
    const char *code = app_string(reply, "code");
    json_t *request = g_task_get_task_data(G_TASK(result));
    gboolean released = !g_strcmp0(app_string(request, "action"), "release");
    g_clear_pointer(&w->notice, g_free);
    if (!phase || !*phase) {
        g_free(w->phase); w->phase = g_strdup("recoverableFailure");
        w->notice = g_strdup("This step could not be confirmed. Resume Setup to check what was saved.");
    } else {
        g_free(w->phase); w->phase = g_strdup(phase);
        const char *endpoint = app_string(reply, "endpoint");
        const char *binding = app_string(reply, "binding");
        if (endpoint && *endpoint) { g_free(w->endpoint); w->endpoint = g_strdup(endpoint); }
        if (binding && *binding) { g_free(w->binding); w->binding = g_strdup(binding); }
        app_wipe_entry_copy(w->backup); g_free(w->backup);
        w->backup = g_strdup(app_string(reply, "recoveryKey"));
        if (!strcmp(phase, "installing") && !g_strcmp0(app_string(request, "action"), "discover")) {
            submit(w, "install-helpers", NULL);
            return;
        }
        if (code && *code) w->notice = g_strdup(!strcmp(phase, "pairing") ?
            "Setup is committed. Resolve the gateway startup issue and retry pairing." :
            "This step could not be confirmed. Check inputs or reopen setup to resume.");
        else if (released) { w->busy = TRUE; render(w); service_call(w, METIQ_SERVICE_STATUS); return; }
        else if (!strcmp(phase, "service") || !strcmp(phase, "ready")) {
            g_autoptr(json_t) row = profile(w);
            gboolean ready = !strcmp(phase, "ready");
            if (!row || !metiq_profile_store_save(w->desktop->store, row, NULL)) {
                if (ready) { g_free(w->phase); w->phase = g_strdup("service"); }
                w->notice = g_strdup("Could not save the local profile.");
            } else if (ready) {
                g_free(w->phase); w->phase = g_strdup("service");
                w->authenticated = w->busy = TRUE;
                render(w); service_call(w, METIQ_SERVICE_STATUS); return;
            }
        }
    }
    render(w);
}

static void submit(Wizard *w, const char *action, json_t *params)
{
    if (w->closed) return;
    if (!strcmp(action, "discover")) { g_free(w->phase); w->phase = g_strdup("discovering"); }
    w->busy = TRUE;
    json_t *request = json_pack("{s:s}", "action", action);
    if ((!strcmp(action, "pair") || !strcmp(action, "authenticate")) && w->service_running)
        json_object_set_new(request, "serviceRunning", json_true());
    if (params) json_object_set(request, "params", params);
    g_autoptr(GTask) task = g_task_new(w->dialog, w->cancel, received, NULL);
    g_task_set_task_data(task, request, (GDestroyNotify)json_decref);
    render(w);
    g_task_run_in_thread(task, worker);
}

static GtkEditable *entry(Wizard *w, const char *title, const char *initial, gboolean secret)
{
    GtkWidget *row = secret ? adw_password_entry_row_new() : adw_entry_row_new();
    adw_preferences_row_set_title(ADW_PREFERENCES_ROW(row), title);
    if (initial) gtk_editable_set_text(GTK_EDITABLE(row), initial);
    adw_preferences_group_add(w->group, row);
    return GTK_EDITABLE(row);
}

static void body_text(Wizard *w, const char *text, gboolean selectable)
{
    GtkWidget *label = gtk_label_new(text);
    gtk_label_set_xalign(GTK_LABEL(label), 0);
    gtk_label_set_wrap(GTK_LABEL(label), TRUE);
    gtk_label_set_selectable(GTK_LABEL(label), selectable);
    gtk_box_append(w->body, label);
}

static json_t *relays(const char *value)
{
    g_auto(GStrv) split = g_strsplit(value, ",", -1);
    json_t *array = json_array();
    for (char **it = split; *it; it++) if (*g_strstrip(*it)) json_array_append_new(array, json_string(*it));
    return array;
}

static void clicked(GtkButton *button, Wizard *w)
{
    const char *action = g_object_get_data(G_OBJECT(button), "wizard-action");
    if (w->busy || w->closed) return;
    if (!strcmp(action, "close") || !strcmp(action, "manual")) {
        if (!strcmp(action, "manual")) w->choose(w->data, NULL);
        adw_dialog_close(w->dialog); return;
    }
    if (!strcmp(action, "edit")) { g_free(w->phase); w->phase = g_strdup("configuration"); render(w); return; }
    if (!strcmp(action, "pair")) {
        w->pairing_status = w->busy = TRUE;
        render(w); service_call(w, METIQ_SERVICE_STATUS); return;
    }
    g_autoptr(json_t) params = NULL;
    if (!strcmp(action, "identity")) {
        guint mode = adw_combo_row_get_selected(w->mode);
        const char *modes[] = {"generate", "import_nsec", "nip46"};
        if (mode >= G_N_ELEMENTS(modes)) return;
        params = json_pack("{s:s}", "mode", modes[mode]);
        if (mode > 0) json_object_set_new(params, mode == 1 ? "nsec" : "signer_url",
            json_string(gtk_editable_get_text(w->fields[0])));
        gtk_editable_set_text(w->fields[0], "");
    } else if (!strcmp(action, "configure")) {
        const char *v[7];
        for (guint i = 0; i < G_N_ELEMENTS(v); i++) v[i] = gtk_editable_get_text(w->fields[i]);
        params = json_pack("{s:o,s:o,s:s,s:{s:{s:s,s:s}}}", "read_relays", relays(v[0]), "write_relays", relays(v[1]),
            "workspace_dir", v[2], "providers", v[3], "model", v[4], "api_key", v[5]);
        if (*v[6]) json_object_set_new(json_object_get(json_object_get(params, "providers"), v[3]), "base_url", json_string(v[6]));
        gtk_editable_set_text(w->fields[5], "");
    } else if (!strcmp(action, "verify")) params = json_pack("{s:b}", "consent", 1);
    submit(w, action, params);
}

static void action(Wizard *w, const char *label, const char *verb, gboolean suggested)
{
    GtkWidget *button = gtk_button_new_with_mnemonic(label);
    gtk_widget_set_halign(button, GTK_ALIGN_START);
    if (suggested) gtk_widget_add_css_class(button, "suggested-action");
    g_object_set_data(G_OBJECT(button), "wizard-action", (gpointer) verb);
    g_signal_connect(button, "clicked", G_CALLBACK(clicked), w);
    gtk_box_append(w->body, button);
}

static void autostart_changed(AdwSwitchRow *row, GParamSpec *spec G_GNUC_UNUSED, Wizard *w)
{
    w->autostart = adw_switch_row_get_active(row);
}

static const char *page_title(const char *phase)
{
    const char *phases[] = {"discovering", "installing", "identity", "configuration", "verifying", "activating", "pairing", "service", "ready"};
    const char *titles[] = {"Checking This Computer", "Installing Verified Helpers", "1 of 6 · Identity", "2 of 6 · Configuration", "3 of 6 · Provider Check",
        "4 of 6 · Activation", "5 of 6 · Pairing", "6 of 6 · Service", "Setup Complete"};
    for (guint i = 0; i < G_N_ELEMENTS(phases); i++)
        if (!strcmp(phase, phases[i])) return titles[i];
    return "Set Up Metiq";
}

static AdwPreferencesGroup *preferences(Wizard *w)
{
    GtkWidget *group = adw_preferences_group_new();
    gtk_box_append(w->body, group);
    return ADW_PREFERENCES_GROUP(group);
}

static void render(Wizard *w)
{
    GtkWidget *toolbar = adw_toolbar_view_new();
    adw_toolbar_view_add_top_bar(ADW_TOOLBAR_VIEW(toolbar), adw_header_bar_new());
    GtkWidget *scroll = gtk_scrolled_window_new();
    GtkWidget *clamp = adw_clamp_new();
    GtkWidget *body = gtk_box_new(GTK_ORIENTATION_VERTICAL, 12);
    gtk_widget_set_margin_start(body, 18); gtk_widget_set_margin_end(body, 18);
    gtk_widget_set_margin_top(body, 12); gtk_widget_set_margin_bottom(body, 12);
    w->body = GTK_BOX(body);
    adw_clamp_set_child(ADW_CLAMP(clamp), body);
    gtk_scrolled_window_set_child(GTK_SCROLLED_WINDOW(scroll), clamp);
    adw_toolbar_view_set_content(ADW_TOOLBAR_VIEW(toolbar), scroll);
    AdwNavigationPage *page = adw_navigation_page_new(toolbar, page_title(w->phase));
    AdwNavigationPage *pages[] = {page};
    adw_navigation_view_replace(w->navigation, pages, 1);
    if (w->notice) body_text(w, w->notice, FALSE);
    if (w->backup && *w->backup) {
        body_text(w, "Back up this private key now. It will not be shown again.", FALSE);
        body_text(w, w->backup, TRUE);
    }
    if (w->busy) {
        GtkWidget *spinner = gtk_spinner_new();
        gtk_spinner_start(GTK_SPINNER(spinner));
        gtk_box_append(w->body, spinner);
    } else if (!strcmp(w->phase, "welcome") || !strcmp(w->phase, "recoverableFailure")) {
        GtkWidget *status = adw_status_page_new();
        adw_status_page_set_title(ADW_STATUS_PAGE(status), "Set Up Metiq");
        adw_status_page_set_description(ADW_STATUS_PAGE(status), "Set up a local daemon or connect to one you already use.");
        gtk_widget_add_css_class(status, "compact");
        gtk_box_append(w->body, status);
        action(w, !strcmp(w->phase, "welcome") ? "_Set Up This Computer" : "_Resume Setup", "discover", TRUE);
        action(w, "_Connect to a Daemon", "manual", FALSE);
    } else if (!strcmp(w->phase, "existing")) {
        body_text(w, "An existing daemon was detected. Its configuration and service have not been changed.", FALSE);
        action(w, "_Connect to a Daemon", "manual", TRUE);
    } else if (!strcmp(w->phase, "identity")) {
        const char *modes[] = {"Generate a Key", "Import a Private Key", "Use a Remote Signer", NULL};
        g_autoptr(GtkStringList) choices = gtk_string_list_new(modes);
        w->mode = ADW_COMBO_ROW(adw_combo_row_new());
        adw_preferences_row_set_title(ADW_PREFERENCES_ROW(w->mode), "Identity");
        adw_combo_row_set_model(w->mode, G_LIST_MODEL(choices));
        w->group = preferences(w);
        adw_preferences_group_add(w->group, GTK_WIDGET(w->mode));
        w->fields[0] = entry(w, "Private key or bunker URL", NULL, TRUE);
        action(w, "_Set Up Identity", "identity", TRUE);
    } else if (!strcmp(w->phase, "configuration")) {
        g_autofree char *workspace = g_build_filename(g_get_home_dir(), ".metiq", "workspace", NULL);
        w->group = preferences(w);
        w->fields[0] = entry(w, "Read relays (comma separated)", NULL, FALSE);
        w->fields[1] = entry(w, "Write relays (comma separated)", NULL, FALSE);
        w->fields[2] = entry(w, "Workspace folder", workspace, FALSE);
        w->fields[3] = entry(w, "Provider", "openai", FALSE);
        w->fields[4] = entry(w, "Model", NULL, FALSE);
        w->fields[5] = entry(w, "Provider API key", NULL, TRUE);
        w->fields[6] = entry(w, "Provider base URL (optional)", NULL, FALSE);
        action(w, "_Prepare Configuration", "configure", TRUE);
    } else if (!strcmp(w->phase, "verifying")) {
        body_text(w, "This check sends a small synthetic completion to the configured provider and may incur charges. It sends no user prompts or history.", FALSE);
        action(w, "_Run Live Check", "verify", TRUE);
        action(w, "_Edit Configuration", "edit", FALSE);
    } else if (!strcmp(w->phase, "activating")) {
        body_text(w, "The current configuration passed verification. Activation commits it to the daemon.", FALSE);
        action(w, "_Activate Daemon", "activate", TRUE);
    } else if (!strcmp(w->phase, "pairing")) {
        body_text(w, "Pair with the local daemon. The device key and token will be saved in the system credential vault.", FALSE);
        action(w, "_Trust and Pair", "pair", TRUE);
    } else if (!strcmp(w->phase, "service")) {
        body_text(w, "Setup is committed. Register and start the local service for this account.", FALSE);
        AdwSwitchRow *login = ADW_SWITCH_ROW(adw_switch_row_new());
        adw_preferences_row_set_title(ADW_PREFERENCES_ROW(login), "Start New Service at Login");
        adw_switch_row_set_active(login, w->autostart);
        g_signal_connect(login, "notify::active", G_CALLBACK(autostart_changed), w);
        adw_preferences_group_add(preferences(w), GTK_WIDGET(login));
        action(w, "_Resume Service Setup", "release", TRUE);
        action(w, "_Use Existing Daemon", "manual", FALSE);
    } else if (!strcmp(w->phase, "ready")) body_text(w, "The local Metiq service is running and the paired profile is ready.", FALSE);
    GtkWidget *later = gtk_button_new_with_mnemonic(!strcmp(w->phase, "ready") ? "_Close" : "_Later");
    g_object_set_data(G_OBJECT(later), "wizard-action", "close");
    g_signal_connect_swapped(later, "clicked", G_CALLBACK(adw_dialog_close), w->dialog);
    gtk_widget_set_halign(later, GTK_ALIGN_START);
    gtk_box_append(w->body, later);
}

void metiq_onboarding_present(GtkWidget *parent, Desktop *desktop, MetiqOnboardingChoose choose, gpointer data)
{
    Wizard *w = g_new0(Wizard, 1);
    w->desktop = desktop;
    w->vault = metiq_vault_ref(desktop->vault);
    w->choose = choose; w->data = data;
    w->cancel = g_cancellable_new();
    w->phase = g_strdup("welcome");
    w->dialog = ADW_DIALOG(adw_dialog_new());
    adw_dialog_set_title(w->dialog, "Set Up Metiq");
    adw_dialog_set_content_width(w->dialog, 480);
    adw_dialog_set_content_height(w->dialog, 520);
    w->navigation = ADW_NAVIGATION_VIEW(adw_navigation_view_new());
    adw_dialog_set_child(w->dialog, GTK_WIDGET(w->navigation));
    g_object_set_data_full(G_OBJECT(w->dialog), "metiq-onboarding", w, destroy);
    g_signal_connect(w->dialog, "closed", G_CALLBACK(closed), w);
    render(w);
    adw_dialog_present(w->dialog, parent);
}
