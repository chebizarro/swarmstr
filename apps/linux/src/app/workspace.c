#ifndef _POSIX_C_SOURCE
#define _POSIX_C_SOURCE 200809L
#endif
#include "desktop-storage-lifecycle.h"
#include "workspace.h"
#include "onboarding.h"
#include "surfaces/connections.h"
#include "surfaces/capabilities.h"
#include "surfaces/management.h"
#include "surfaces/tasks.h"
#include "surfaces/settings.h"
#include "surfaces/tenancy.h"
#include "surfaces/inbox-extras.h"
#include "surfaces/workspace.h"
#include "surfaces/voice.h"
#include "surfaces/wake-word.h"
#include "surfaces/review.h"
#include "webview-host.h"
#include "desktop-features.generated.h"
#include <errno.h>
#include <fcntl.h>
#include <sys/stat.h>
#include <unistd.h>
#ifdef METIQ_HAVE_SIGNER
#include "signer-panel.h"
#endif

struct WorkspaceWindow {
    Desktop *desktop;
    DaemonContext *context; /* registry-owned */
    json_t *profile;        /* context binding, borrowed */
    GtkBuilder *ui;
    GtkWindow *window;
    WakeCapture *wake;
    gboolean wake_enabled;
    GtkWidget *connections, *terminal, *workspace_tabs, *worktrees, *changes, *capabilities, *tenancy, *agent_picker, *agent_expander, *approval_inbox;
    GtkStringList *sessions, *timeline;
    guint64 timeline_epoch;
    GtkSingleSelection *selection;
    gboolean follow_chat, steering;
    char *steer_key, *steer_run, *steer_text;
    guint64 steer_epoch;
    const char *route;
    char *session, *session_agent;
    DesktopLink *link;
    DaemonContext *link_context;
    gboolean link_sessions_failed;
    guint64 epoch;
#ifdef METIQ_SMOKE
    guint smoke_step;
#endif
};

static AppController *controller(WorkspaceWindow *w)
{
    return daemon_context_controller(w->context);
}

#ifdef METIQ_SMOKE
static MetiqVault *smoke_vault(void);
static void smoke_changed(WorkspaceWindow *, AppChange);
static void smoke_start(WorkspaceWindow *);
#endif

#define UI(w, name) GTK_WIDGET(gtk_builder_get_object((w)->ui, (name)))

static void add_profile(WorkspaceWindow *);
static void navigate(WorkspaceWindow *, const char *, gboolean);
static AppFence window_fence(WorkspaceWindow *w)
{
    return controller(w) ? app_controller_fence(controller(w)) : (AppFence){0};
}
static gboolean same_connection(WorkspaceWindow *w, AppFence expected)
{
    AppFence now = window_fence(w);
    return now.owner == expected.owner && now.generation == expected.generation;
}

static void change(AppController *, AppChange, const char *, gpointer);
static void quit(WorkspaceWindow *);

static const char *or_empty(const char *s) { return s ? s : ""; }

static void accessible(GtkWidget *object, const char *name)
{
    gtk_accessible_update_property(GTK_ACCESSIBLE(object), GTK_ACCESSIBLE_PROPERTY_LABEL, name, -1);
}

static void toast(WorkspaceWindow *w, const char *text)
{
    if (text && !w->desktop->quitting)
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

static void set_action(WorkspaceWindow *w, const char *name, gboolean enabled)
{
    g_simple_action_set_enabled(G_SIMPLE_ACTION(g_action_map_lookup_action(G_ACTION_MAP(w->desktop->app), name)), enabled);
}

static gboolean feature_available(AppController *c, const MetiqDesktopFeatureRule *rule)
{
    if (!c || app_controller_state(c) != APP_READY || !rule->minimum_daemon_build || rule->linux_exception)
        return FALSE;
    const json_t *hello = app_controller_hello(c);
    /* The frozen baseline is the existing v4 surface, including development
     * builds. For later qualified features, require a known build until a
     * release ordering policy is available. Capabilities alone never lift a gate. */
    if (strcmp(rule->minimum_daemon_build, METIQ_DESKTOP_PRIOR_BASELINE) &&
        g_strcmp0(rule->minimum_daemon_build, app_string(json_object_get(hello, "server"), "version")))
        return FALSE;
    const json_t *auth = json_object_get(hello, "auth");
    const json_t *scopes = json_object_get(auth, "scopes");
    const json_t *events = json_object_get(json_object_get(hello, "features"), "events");
    if (strcmp(rule->grant_predicate, "operator") || g_strcmp0(app_string(auth, "role"), "operator"))
        return FALSE;
    for (guint i = 0; rule->methods[i]; i++)
        if (!app_controller_allows(c, rule->methods[i])) return FALSE;
    for (guint i = 0; rule->events[i]; i++)
        if (!app_contains(events, rule->events[i])) return FALSE;
    for (guint i = 0; rule->all_scopes[i]; i++) {
        const char *scope = rule->all_scopes[i];
        if (!app_contains(scopes, scope) &&
            (strcmp(scope, "operator.read") || !app_contains(scopes, "operator.write"))) return FALSE;
    }
    return TRUE;
}

static const char *feature_summary_status(AppController *c, const MetiqDesktopFeatureRule *rule)
{
    if (!rule->minimum_daemon_build) return "Not yet available";
    if (!c || app_controller_state(c) != APP_READY) return "Unavailable on this connection";
    switch (app_surface_gate(c, rule)) {
    case SURFACE_OK: return "Supported by daemon";
    case SURFACE_DENIED: return "Not granted on this connection";
    default: return "Unavailable on this connection";
    }
}

static gboolean allows(WorkspaceWindow *w, const char *feature)
{
    for (guint i = 0; i < G_N_ELEMENTS(metiq_desktop_features); i++)
        if (!strcmp(metiq_desktop_features[i].id, feature))
            return feature_available(controller(w), &metiq_desktop_features[i]);
    return FALSE;
}

static void wake_refresh(WorkspaceWindow *w)
{
    GApplication *app = G_APPLICATION(w->desktop->app);
    GdkSurface *surface = gtk_native_get_surface(GTK_NATIVE(w->window));
    gboolean visible = gtk_widget_get_mapped(GTK_WIDGET(w->window)) && GDK_IS_TOPLEVEL(surface) &&
        !(gdk_toplevel_get_state(GDK_TOPLEVEL(surface)) & GDK_TOPLEVEL_STATE_MINIMIZED);
    gboolean ready = !w->desktop->quitting && (visible || app_os_has_tray(w->desktop->os)) && !g_object_get_data(G_OBJECT(app), "active-talk") &&
        allows(w, METIQ_DESKTOP_FEATURE_wake_word) && allows(w, METIQ_DESKTOP_FEATURE_talk_relay);
    AppFence fence = ready ? window_fence(w) : (AppFence){0};
    wake_capture_target(w->wake, ready ? controller(w) : NULL, fence.owner, fence.generation);
}

static void wake_visibility(GtkWidget *widget G_GNUC_UNUSED, WorkspaceWindow *w) { wake_refresh(w); }

static void wake_toplevel_state(GdkToplevel *surface G_GNUC_UNUSED, GParamSpec *ps G_GNUC_UNUSED, GtkWindow *window)
{
    WorkspaceWindow *w = g_object_get_data(G_OBJECT(window), "metiq-workspace");
    if (w) wake_refresh(w);
}

static void wake_realized(GtkWidget *widget, WorkspaceWindow *w)
{
    GdkSurface *surface = gtk_native_get_surface(GTK_NATIVE(widget));
    if (GDK_IS_TOPLEVEL(surface))
        g_signal_connect_object(surface, "notify::state", G_CALLBACK(wake_toplevel_state), w->window, 0);
}

static void wake_state(gboolean listening, gpointer data)
{
    WorkspaceWindow *w = data;
    gtk_widget_set_visible(UI(w, "wake_indicator"), listening);
    app_os_wake_listening(w->desktop->os, listening);
    app_os_update(w->desktop->os, controller(w), app_string(w->profile, "id"), APP_STATE,
                  gtk_window_is_active(w->window), FALSE);
}

static void wake_reply(SurfaceStatus status, const json_t *reply, gpointer data)
{
    GtkWindow *window = data;
    WorkspaceWindow *w = g_object_get_data(G_OBJECT(window), "metiq-workspace");
    if (w && status != SURFACE_STALE && (status != SURFACE_OK || !json_is_true(json_object_get(reply, "woken"))))
        toast(w, "The daemon did not confirm wake.");
    g_object_unref(window);
}

static void wake_activate(gpointer data)
{
    WorkspaceWindow *w = data;
    if (!allows(w, METIQ_DESKTOP_FEATURE_wake_word) || !allows(w, METIQ_DESKTOP_FEATURE_talk_relay) ||
        !w->profile || !w->desktop->vault || w->desktop->quitting) return;
    g_autoptr(json_t) params = json_pack("{s:s,s:s}", "source", "voice", "text", "Desktop wake word");
    app_surface_call(controller(w), app_surface_feature(METIQ_DESKTOP_FEATURE_wake_word), "wake",
                     params, wake_reply, g_object_ref(w->window));
    gtk_window_present(w->window);
    talk_present(G_APPLICATION(w->desktop->app), w->window, w->profile, w->desktop->vault);
}

static void open_talk(GtkButton *button G_GNUC_UNUSED, WorkspaceWindow *w)
{
    GtkRoot *root = gtk_widget_get_root(GTK_WIDGET(button));
    if (GTK_IS_WINDOW(root) && w->profile && w->desktop->vault &&
        allows(w, METIQ_DESKTOP_FEATURE_talk_relay))
        talk_present(G_APPLICATION(w->desktop->app), GTK_WINDOW(root), w->profile, w->desktop->vault);
}

static void composer_state(WorkspaceWindow *w)
{
    AppController *c = controller(w);
    gboolean ready = c && app_controller_state(c) == APP_READY;
    gboolean session = w->session != NULL;
    if (w->changes) {
        gboolean available = ready && session && app_surface_gate(c, app_surface_feature(METIQ_DESKTOP_FEATURE_session_touched_files)) == SURFACE_OK;
        review_page_bind(w->changes, available ? c : NULL, w->epoch, available ? w->session : NULL, NULL);
        gtk_widget_set_visible(w->changes, available);
    }
    if (w->worktrees) review_page_bind(w->worktrees, ready ? c : NULL, w->epoch, NULL, app_string(w->profile, "endpoint"));
    gboolean busy = c && app_controller_busy(c);
    gboolean durable = app_controller_durable_target(c);
    gboolean explicit_agent = app_surface_gate(c, app_surface_feature(METIQ_DESKTOP_FEATURE_agents_read)) == SURFACE_OK;
    gboolean can_send = session && (!explicit_agent || w->session_agent) &&
        (durable ? app_controller_can_queue(c) : ready && allows(w, METIQ_DESKTOP_FEATURE_legacy_composer));
    gboolean can_stop = ready && session && allows(w, METIQ_DESKTOP_FEATURE_stop);
    const char *text = gtk_editable_get_text(GTK_EDITABLE(UI(w, "message")));
    g_autofree char *trimmed = g_strdup(text);
    gtk_widget_set_visible(UI(w, "composer"), session);
    gtk_widget_set_visible(UI(w, "talk_button"), allows(w, METIQ_DESKTOP_FEATURE_talk_relay));
    gboolean can_steer = ready && session && app_controller_steering_run(c) && allows(w, METIQ_DESKTOP_FEATURE_targeted_steering);
    gboolean can_attach = ready && session && !busy && (!explicit_agent || w->session_agent) && allows(w, METIQ_DESKTOP_FEATURE_attachments);
    gtk_widget_set_visible(UI(w, "attach"), ready && allows(w, METIQ_DESKTOP_FEATURE_attachments));
    set_action(w, "attach", can_attach && !w->steering && *g_strstrip(trimmed));
    gtk_widget_set_visible(UI(w, "steer"), can_steer);
    gtk_widget_set_sensitive(UI(w, "message"), can_send || can_steer || can_attach);
    gboolean controls = ready && session && allows(w, METIQ_DESKTOP_FEATURE_session_controls);
    gtk_widget_set_visible(UI(w, "chat_controls"), controls);
    set_action(w, "chat-controls", controls && !w->steering);
    set_action(w, "steer", can_steer && !w->steering && strlen(text) <= 16384 && *g_strstrip(trimmed));
    set_action(w, "send", can_send && !w->steering && (durable || !busy) && *g_strstrip(trimmed));
    gtk_widget_set_visible(UI(w, "stop"), can_stop && busy && !g_strcmp0(w->route, METIQ_DESKTOP_ROUTE_chat));
    set_action(w, "stop", can_stop && busy);
    set_action(w, "new", ready && (explicit_agent || allows(w, METIQ_DESKTOP_FEATURE_legacy_composer)));
    set_action(w, "refresh-outbox", ready && app_controller_uses_outbox(c));
}

typedef struct {
    GWeakRef window;
    AppFence fence;
    guint64 epoch;
    char *session, *run, *draft, *text, *key, *agent;
    guint formats;
    gsize limit, cap;
} DraftRequest;

static void draft_done(DraftRequest *r, WorkspaceWindow *w, const char *notice, gboolean accepted)
{
    if (w) {
        w->steering = FALSE;
        if (w->epoch == r->epoch && same_connection(w, r->fence)) {
            GtkEditable *entry = GTK_EDITABLE(UI(w, "message"));
            if (accepted && !strcmp(gtk_editable_get_text(entry), r->draft)) gtk_editable_set_text(entry, "");
            toast(w, notice);
        }
        composer_state(w);
    }
    g_weak_ref_clear(&r->window);
    g_free(r->session); g_free(r->run); g_free(r->draft); g_free(r->text); g_free(r->key); g_free(r->agent);
    g_free(r);
}

static WorkspaceWindow *draft_window(GObject *window)
{
    return window ? g_object_get_data(window, "metiq-workspace") : NULL;
}

static const MetiqDesktopFeatureRule *steering_feature(void)
{
    return app_surface_feature(METIQ_DESKTOP_FEATURE_targeted_steering);
}

static const char *steering_disposition(SurfaceStatus status, const json_t *reply, const DraftRequest *r, gboolean *accept)
{
    gboolean matched = status == SURFACE_OK && !g_strcmp0(app_string(reply, "runId"), r->run) &&
                        !g_strcmp0(app_string(reply, "inputId"), r->key);
    const char *reason = app_string(reply, "reason"), *state = app_string(reply, "status");
    *accept = matched && !g_strcmp0(state, "accepted") && json_is_true(json_object_get(reply, "receiptPersisted"));
    if (matched && !g_strcmp0(state, "rejected") &&
        (!g_strcmp0(reason, "stale_run") || !g_strcmp0(reason, "target_ended"))) return "Run already finished";
    return *accept ? "Steering queued for this run" : "Steering was not confirmed. The draft was kept.";
}

static void steering_result(SurfaceStatus status, const json_t *reply, gpointer data)
{
    DraftRequest *r = data;
    g_autoptr(GObject) window = g_weak_ref_get(&r->window);
    gboolean accept;
    const char *notice = steering_disposition(status, reply, r, &accept);
    WorkspaceWindow *w = draft_window(window);
    if (w && accept && w->epoch == r->epoch && !g_strcmp0(w->steer_key, r->key))
        g_clear_pointer(&w->steer_key, g_free);
    draft_done(r, w, notice, accept);
}

static void steering_target(SurfaceStatus status, const json_t *reply, gpointer data)
{
    DraftRequest *r = data;
    g_autoptr(GObject) window = g_weak_ref_get(&r->window);
    WorkspaceWindow *w = draft_window(window);
    if (!w || w->epoch != r->epoch || !same_connection(w, r->fence) || status != SURFACE_OK) {
        draft_done(r, w, "Steering is unavailable. The draft was kept.", FALSE); return;
    }
    const json_t *target = json_object_get(reply, "target");
    const char *physical = app_string(target, "sessionId");
    if (g_strcmp0(app_string(target, "runId"), r->run) || !physical || !*physical) {
        draft_done(r, w, "Run already finished", FALSE); return;
    }
    g_autoptr(json_t) args = json_pack("{s:s,s:s,s:s,s:s,s:s}", "sessionKey", r->session, "sessionId", physical,
                                     "runId", r->run, "idempotencyKey", r->key, "message", r->text);
    app_surface_call(controller(w), steering_feature(), METIQ_DESKTOP_METHOD_sessions_steerActive, args, steering_result, r);
}

static void steering_profile(SurfaceStatus status, const json_t *reply G_GNUC_UNUSED, gpointer data)
{
    DraftRequest *r = data;
    g_autoptr(GObject) window = g_weak_ref_get(&r->window);
    WorkspaceWindow *w = draft_window(window);
    if (!w || w->epoch != r->epoch || !same_connection(w, r->fence) || status != SURFACE_OK) {
        draft_done(r, w, "Steering is unavailable. The draft was kept.", FALSE); return;
    }
    g_autoptr(json_t) args = json_pack("{s:s}", "sessionKey", r->session);
    app_surface_call(controller(w), steering_feature(), METIQ_DESKTOP_METHOD_sessions_steerTarget, args, steering_target, r);
}

static void steer_run(WorkspaceWindow *w)
{
    const char *run = app_controller_steering_run(controller(w));
    const char *draft = gtk_editable_get_text(GTK_EDITABLE(UI(w, "message")));
    g_autofree char *text = g_strdup(draft);
    if (!run || !w->session || w->steering || !allows(w, METIQ_DESKTOP_FEATURE_targeted_steering) ||
        !*g_strstrip(text) || strlen(text) > 16384) return;
    DraftRequest *r = g_new0(DraftRequest, 1);
    g_weak_ref_init(&r->window, w->window);
    r->fence = window_fence(w); r->epoch = w->epoch;
    r->session = g_strdup(w->session); r->run = g_strdup(run);
    if (!w->steer_key || w->steer_epoch != w->epoch || g_strcmp0(w->steer_run, run) || g_strcmp0(w->steer_text, text)) {
        g_free(w->steer_key); g_free(w->steer_run); g_free(w->steer_text);
        w->steer_key = g_uuid_string_random(); w->steer_run = g_strdup(run); w->steer_text = g_strdup(text);
        w->steer_epoch = w->epoch;
    }
    r->draft = g_strdup(draft); r->text = g_steal_pointer(&text); r->key = g_strdup(w->steer_key);
    w->steering = TRUE;
    composer_state(w);
    g_autoptr(json_t) args = json_object();
    app_surface_call(controller(w), steering_feature(), METIQ_DESKTOP_METHOD_users_self, args, steering_profile, r);
}

static const MetiqDesktopFeatureRule *attachment_feature(void)
{
    return app_surface_feature(METIQ_DESKTOP_FEATURE_attachments);
}

static gboolean draft_current(WorkspaceWindow *w, DraftRequest *r)
{
    return w && w->epoch == r->epoch && same_connection(w, r->fence);
}

static void attachment_sent(SurfaceStatus status, const json_t *reply, gpointer data)
{
    DraftRequest *r = data;
    g_autoptr(GObject) window = g_weak_ref_get(&r->window);
    gboolean accepted = status == SURFACE_OK && !g_strcmp0(app_string(reply, "status"), "accepted") && app_string(reply, "run_id");
    draft_done(r, draft_window(window), accepted ? NULL : "Attachment not confirmed. The draft was kept.", accepted);
}

static void read_attachment(GTask *task, gpointer source, gpointer data, GCancellable *cancel G_GNUC_UNUSED)
{
    DraftRequest *r = data;
    GFile *file = source;
    g_autofree char *path = g_file_is_native(file) ? g_file_get_path(file) : NULL;
    int fd = path ? open(path, O_RDONLY | O_NONBLOCK | O_CLOEXEC) : -1;
    struct stat info;
    if (fd < 0 || fstat(fd, &info) != 0 || !S_ISREG(info.st_mode)) {
        if (fd >= 0) close(fd);
        g_task_return_new_error(task, G_IO_ERROR, G_IO_ERROR_INVALID_ARGUMENT, "Not a local regular file"); return;
    }
    g_autofree guchar *bytes = g_malloc(r->limit + 1);
    gsize length = 0;
    while (length <= r->limit) {
        if (g_task_return_error_if_cancelled(task)) { close(fd); return; }
        ssize_t got = read(fd, bytes + length, r->limit + 1 - length);
        if (got < 0 && errno == EINTR) continue;
        if (got < 0) {
            close(fd);
            g_task_return_new_error(task, G_IO_ERROR, G_IO_ERROR_FAILED, "Could not read attachment"); return;
        }
        if (!got) break;
        length += got;
    }
    close(fd);
    const char *type = NULL;
    if (length >= 8 && !memcmp(bytes, "\211PNG\r\n\032\n", 8) && (r->formats & 1)) type = "image/png";
    if (length >= 3 && bytes[0] == 255 && bytes[1] == 216 && bytes[2] == 255 && (r->formats & 2)) type = "image/jpeg";
    if (!type || length > r->limit) {
        g_task_return_new_error(task, G_IO_ERROR, G_IO_ERROR_INVALID_ARGUMENT, "Invalid attachment type or size"); return;
    }
    g_autofree char *base64 = g_base64_encode(bytes, length);
    g_task_return_pointer(task, json_pack("[{s:s,s:s,s:s}]", "type", "image", "mime_type", type, "base64", base64),
                          (GDestroyNotify)json_decref);
}

static void attachment_read(GObject *file G_GNUC_UNUSED, GAsyncResult *result, gpointer data)
{
    DraftRequest *r = data;
    g_autoptr(GObject) window = g_weak_ref_get(&r->window);
    WorkspaceWindow *w = draft_window(window);
    g_autoptr(json_t) attachments = g_task_propagate_pointer(G_TASK(result), NULL);
    if (!draft_current(w, r) || !attachments || app_controller_busy(controller(w))) {
        draft_done(r, w, "Use a PNG or JPEG within the daemon’s limits. The draft was kept.", FALSE); return;
    }
    g_autoptr(json_t) args = json_pack("{s:s,s:s,s:b,s:O}", "session_id", r->session, "message", r->text,
                                      "deliver", 0, "attachments", attachments);
    if (r->agent) json_object_set_new(args, "agent_id", json_string(r->agent));
    if (json_dumpb(args, NULL, 0, JSON_COMPACT | JSON_ENSURE_ASCII) >= r->cap - 512) {
        draft_done(r, w, "The attachment exceeds the gateway frame limit.", FALSE); return;
    }
    app_surface_call(controller(w), attachment_feature(), METIQ_DESKTOP_METHOD_agent, args, attachment_sent, r);
}

static void attachment_picked(GObject *dialog, GAsyncResult *result, gpointer data)
{
    DraftRequest *r = data;
    g_autoptr(GObject) window = g_weak_ref_get(&r->window);
    WorkspaceWindow *w = draft_window(window);
    g_autoptr(GFile) file = gtk_file_dialog_open_finish(GTK_FILE_DIALOG(dialog), result, NULL);
    if (!file || !draft_current(w, r)) { draft_done(r, w, NULL, FALSE); return; }
    g_autoptr(GTask) task = g_task_new(file, NULL, attachment_read, r);
    g_task_set_task_data(task, r, NULL);
    g_task_run_in_thread(task, read_attachment);
}

static void attachment_policy(SurfaceStatus status, const json_t *reply, gpointer data)
{
    DraftRequest *r = data;
    g_autoptr(GObject) window = g_weak_ref_get(&r->window);
    WorkspaceWindow *w = draft_window(window);
    const json_t *policy = json_object_get(reply, "agentAttachments");
    const json_t *types = json_object_get(policy, "mimeTypes");
    json_int_t bytes = json_integer_value(json_object_get(policy, "maxBytes"));
    if (!draft_current(w, r) || status != SURFACE_OK || !json_is_true(json_object_get(policy, "inlineOnly")) || bytes <= 0) {
        draft_done(r, w, "Attachments are unavailable on this daemon.", FALSE); return;
    }
    json_int_t cap = json_integer_value(json_object_get(json_object_get(app_controller_hello(controller(w)), "policy"), "maxPayload"));
    r->formats = (app_contains(types, "image/png") ? 1 : 0) | (app_contains(types, "image/jpeg") ? 2 : 0);
    if (cap <= 1024 || !r->formats) { draft_done(r, w, "Attachments are unavailable on this daemon.", FALSE); return; }
    r->cap = MIN(cap, 16 << 20);
    r->limit = MIN(bytes, r->cap - 1024);
    g_autoptr(GtkFileFilter) filter = gtk_file_filter_new();
    if (r->formats & 1) gtk_file_filter_add_mime_type(filter, "image/png");
    if (r->formats & 2) gtk_file_filter_add_mime_type(filter, "image/jpeg");
    g_autoptr(GListStore) filters = g_list_store_new(GTK_TYPE_FILE_FILTER);
    g_list_store_append(filters, filter);
    g_autoptr(GtkFileDialog) dialog = gtk_file_dialog_new();
    gtk_file_dialog_set_filters(dialog, G_LIST_MODEL(filters));
    gtk_file_dialog_set_accept_label(dialog, "Attach and Send");
    gtk_file_dialog_open(dialog, w->window, NULL, attachment_picked, r);
}

static void attach_and_send(WorkspaceWindow *w)
{
    const char *draft = gtk_editable_get_text(GTK_EDITABLE(UI(w, "message")));
    g_autofree char *text = g_strdup(draft);
    if (!w->session || w->steering || app_controller_busy(controller(w)) || !*g_strstrip(text) ||
        !allows(w, METIQ_DESKTOP_FEATURE_attachments)) return;
    DraftRequest *r = g_new0(DraftRequest, 1);
    g_weak_ref_init(&r->window, w->window);
    r->fence = window_fence(w); r->epoch = w->epoch;
    r->session = g_strdup(w->session); r->agent = g_strdup(w->session_agent);
    r->draft = g_strdup(draft); r->text = g_steal_pointer(&text);
    w->steering = TRUE;
    composer_state(w);
    g_autoptr(json_t) args = json_object();
    app_surface_call(controller(w), attachment_feature(), METIQ_DESKTOP_METHOD_diagnostics_capabilities, args, attachment_policy, r);
}

static const char *const thinking_levels[] = {"Keep current setting", "inherit", "off", "minimal", "low", "medium", "high", "xhigh", "max", "adaptive", NULL};

static void chat_controls_saved(SurfaceStatus status, const json_t *reply, gpointer data)
{
    DraftRequest *r = data;
    g_autoptr(GObject) window = g_weak_ref_get(&r->window);
    gboolean ok = status == SURFACE_OK && json_is_true(json_object_get(reply, "ok")) &&
        !g_strcmp0(r->session, app_string(json_object_get(reply, "session"), "session_id"));
    draft_done(r, draft_window(window), ok ? "Session settings saved" : "The daemon did not confirm the settings", FALSE);
}

static void chat_controls_apply(AdwAlertDialog *dialog, const char *response, gpointer data)
{
    DraftRequest *r = data;
    g_autoptr(GObject) window = g_weak_ref_get(&r->window);
    WorkspaceWindow *w = draft_window(window);
    if (strcmp(response, "apply") || !draft_current(w, r)) { draft_done(r, w, NULL, FALSE); return; }
    GtkDropDown *models = g_object_get_data(G_OBJECT(dialog), "models");
    GtkDropDown *thinking = g_object_get_data(G_OBJECT(dialog), "thinking");
    guint selected = gtk_drop_down_get_selected(models), level = gtk_drop_down_get_selected(thinking);
    g_autoptr(json_t) meta = json_object();
    if (selected != GTK_INVALID_LIST_POSITION && selected > 0) {
        const char *id = selected == 1 ? "" : gtk_string_object_get_string(GTK_STRING_OBJECT(gtk_drop_down_get_selected_item(models)));
        json_object_set_new(meta, "model", json_string(id));
    }
    if (level > 0 && level < G_N_ELEMENTS(thinking_levels)-1) json_object_set_new(meta, "thinking_level", json_string(thinking_levels[level]));
    if (!json_object_size(meta)) { draft_done(r, w, NULL, FALSE); return; }
    g_autoptr(json_t) args = json_pack("{s:s,s:O}", "key", r->session, "meta", meta);
    app_surface_call(controller(w), app_surface_feature(METIQ_DESKTOP_FEATURE_session_controls),
                     METIQ_DESKTOP_METHOD_sessions_patch, args, chat_controls_saved, r);
}

static void chat_models_loaded(SurfaceStatus status, const json_t *reply, gpointer data)
{
    DraftRequest *r = data;
    g_autoptr(GObject) window = g_weak_ref_get(&r->window);
    WorkspaceWindow *w = draft_window(window);
    const json_t *rows = json_object_get(reply, "models");
    if (status != SURFACE_OK || !draft_current(w, r) || !json_is_array(rows)) {
        draft_done(r, w, "Could not load the model catalog", FALSE); return;
    }
    GtkStringList *models = gtk_string_list_new((const char *const[]){"Keep current setting", "Use agent default", NULL});
    g_autoptr(GHashTable) known = g_hash_table_new(g_str_hash, g_str_equal);
    size_t i; json_t *row;
    json_array_foreach(rows, i, row) {
        const char *id = app_string(row, "id");
        if (id && *id && g_hash_table_add(known, (gpointer)id)) gtk_string_list_append(models, id);
    }
    AdwDialog *dialog = adw_alert_dialog_new("Model and Thinking", "Changes apply to future turns in this session.");
    GtkWidget *box = gtk_box_new(GTK_ORIENTATION_VERTICAL, 8);
    GtkWidget *model_picker = gtk_drop_down_new(G_LIST_MODEL(models), NULL);
    GtkWidget *thinking_picker = gtk_drop_down_new_from_strings(thinking_levels);
    accessible(model_picker, "Model"); accessible(thinking_picker, "Thinking Level");
    gtk_box_append(GTK_BOX(box), label("Model")); gtk_box_append(GTK_BOX(box), model_picker);
    gtk_box_append(GTK_BOX(box), label("Thinking level")); gtk_box_append(GTK_BOX(box), thinking_picker);
    adw_alert_dialog_set_extra_child(ADW_ALERT_DIALOG(dialog), box);
    adw_alert_dialog_add_responses(ADW_ALERT_DIALOG(dialog), "cancel", "Cancel", "apply", "Apply to Session", NULL);
    adw_alert_dialog_set_close_response(ADW_ALERT_DIALOG(dialog), "cancel");
    g_object_set_data(G_OBJECT(dialog), "models", model_picker);
    g_object_set_data(G_OBJECT(dialog), "thinking", thinking_picker);
    g_signal_connect(dialog, "response", G_CALLBACK(chat_controls_apply), r);
    adw_dialog_present(dialog, GTK_WIDGET(w->window));
}

static void chat_controls(WorkspaceWindow *w)
{
    if (!w->session || w->steering || !allows(w, METIQ_DESKTOP_FEATURE_session_controls)) return;
    DraftRequest *r = g_new0(DraftRequest, 1);
    g_weak_ref_init(&r->window, w->window);
    r->fence = window_fence(w); r->epoch = w->epoch; r->session = g_strdup(w->session);
    w->steering = TRUE;
    composer_state(w);
    g_autoptr(json_t) args = json_object();
    app_surface_call(controller(w), app_surface_feature(METIQ_DESKTOP_FEATURE_session_controls),
                     METIQ_DESKTOP_METHOD_models_list, args, chat_models_loaded, r);
}

static void detail_title(WorkspaceWindow *w)
{
    AdwWindowTitle *title = ADW_WINDOW_TITLE(UI(w, "detail_title"));
    gboolean chat = !g_strcmp0(w->route, METIQ_DESKTOP_ROUTE_chat);
    const char *endpoint = app_string(w->profile, "endpoint");
    g_autofree char *subtitle = chat && w->session && endpoint ?
        g_strdup_printf("%s · %s", endpoint, w->session) : NULL;
    adw_window_title_set_title(title, adw_navigation_page_get_title(ADW_NAVIGATION_PAGE(UI(w, "detail"))));
    adw_window_title_set_subtitle(title, subtitle ? subtitle : or_empty(endpoint));
}

typedef struct {
    WorkspaceWindow *window;
    AppController *owner;
    AppFence fence;
    guint64 epoch;
    char *id, *text;
    MetiqOutboxAction action;
    GtkEditable *editor;
} OutboxActionView;

static void outbox_action_free(gpointer data)
{
    OutboxActionView *view = data;
    g_free(view->id);
    g_free(view->text);
    g_free(view);
}

static void outbox_response(AdwAlertDialog *dialog G_GNUC_UNUSED, const char *response, gpointer data)
{
    OutboxActionView *view = data;
    WorkspaceWindow *w = view->window;
    if (strcmp(response, "apply") || w->desktop->quitting || view->owner != controller(w) ||
        view->epoch != w->epoch || !same_connection(w, view->fence) ||
        window_fence(w).selection != view->fence.selection) return;
    if (view->action == METIQ_OUTBOX_COPY) {
        GtkEditable *entry = GTK_EDITABLE(UI(w, "message"));
        g_object_set_data_full(G_OBJECT(entry), "outbox-copy-original",
            g_strdup(gtk_editable_get_text(entry)), g_free);
    }
    app_controller_outbox_action(view->owner, view->id, view->action,
        view->editor ? gtk_editable_get_text(view->editor) : NULL);
}

static void outbox_action_clicked(GtkButton *button, gpointer unused G_GNUC_UNUSED)
{
    OutboxActionView *source = g_object_get_data(G_OBJECT(button), "outbox-action");
    WorkspaceWindow *w = source->window;
    OutboxActionView *view = g_new(OutboxActionView, 1);
    *view = *source;
    view->id = g_strdup(source->id);
    view->text = g_strdup(source->text);
    const char *title = view->action == METIQ_OUTBOX_EDIT ? "Edit Queued Message" :
        view->action == METIQ_OUTBOX_DISMISS ? "Dismiss Outbox Message?" : "Copy to Draft?";
    const char *body = view->action == METIQ_OUTBOX_DISMISS ?
        "This removes the local outbox entry. It cannot undo a message that already reached the daemon." :
        view->action == METIQ_OUTBOX_COPY ? METIQ_OUTBOX_DUPLICATE_WARNING : NULL;
    AdwAlertDialog *dialog = ADW_ALERT_DIALOG(adw_alert_dialog_new(title, body));
    const char *apply = view->action == METIQ_OUTBOX_EDIT ? "_Save Edit" :
        view->action == METIQ_OUTBOX_DISMISS ? "_Dismiss" : "_Copy to Draft";
    adw_alert_dialog_add_responses(dialog, "cancel", "_Cancel", "apply", apply, NULL);
    adw_alert_dialog_set_response_appearance(dialog, "apply", view->action == METIQ_OUTBOX_DISMISS ?
        ADW_RESPONSE_DESTRUCTIVE : ADW_RESPONSE_SUGGESTED);
    if (view->action == METIQ_OUTBOX_EDIT) {
        GtkWidget *entry = gtk_entry_new();
        view->editor = GTK_EDITABLE(entry);
        accessible(entry, "Queued message");
        gtk_editable_set_text(view->editor, or_empty(view->text));
        adw_alert_dialog_set_extra_child(dialog, entry);
    }
    g_object_set_data_full(G_OBJECT(dialog), "outbox-action", view, outbox_action_free);
    g_signal_connect(dialog, "response", G_CALLBACK(outbox_response), view);
    adw_dialog_present(ADW_DIALOG(dialog), GTK_WIDGET(w->window));
}

static void outbox_button(GtkBox *actions, WorkspaceWindow *w, const MetiqOutboxRow *row,
    const char *text, const char *title, MetiqOutboxAction action)
{
    GtkWidget *button = gtk_button_new_with_mnemonic(title);
    OutboxActionView *view = g_new0(OutboxActionView, 1);
    *view = (OutboxActionView){.window = w, .owner = controller(w), .fence = window_fence(w),
        .epoch = w->epoch, .id = g_strdup(row->id), .text = g_strdup(text), .action = action};
    g_object_set_data_full(G_OBJECT(button), "outbox-action", view, outbox_action_free);
    g_signal_connect(button, "clicked", G_CALLBACK(outbox_action_clicked), NULL);
    gtk_widget_set_sensitive(button, !app_controller_outbox_busy(controller(w)));
    gtk_box_append(actions, button);
}

static void render_outbox(WorkspaceWindow *w)
{
    GtkWidget *box = UI(w, "outbox");
    clear_box(box);
    const GPtrArray *rows = app_controller_outbox_rows(controller(w));
    for (guint i = 0; w->session && rows && i < rows->len; i++) {
        const MetiqOutboxRow *row = rows->pdata[i];
        if (g_strcmp0(row->session, w->session)) continue;
        json_auto_t *body = json_loads(row->body, JSON_REJECT_DUPLICATES, NULL);
        const char *text = app_string(body, "text");
        gboolean queued = !strcmp(row->state, "queued");
        gboolean settled = !strcmp(row->state, "failed") || !strcmp(row->state, "ambiguous");
        GtkWidget *item = gtk_box_new(GTK_ORIENTATION_VERTICAL, 4);
        gtk_box_append(GTK_BOX(item), label(queued ? "Queued" :
            !strcmp(row->state, "failed") ? "Failed" : settled ? "Delivery Unconfirmed" : "Sending"));
        if (text) gtk_box_append(GTK_BOX(item), label(text));
        GtkWidget *actions = gtk_box_new(GTK_ORIENTATION_HORIZONTAL, 6);
        if (queued) outbox_button(GTK_BOX(actions), w, row, text, "_Edit", METIQ_OUTBOX_EDIT);
        if (settled) outbox_button(GTK_BOX(actions), w, row, text, "_Copy to Draft", METIQ_OUTBOX_COPY);
        if (queued || settled) outbox_button(GTK_BOX(actions), w, row, text, "_Dismiss", METIQ_OUTBOX_DISMISS);
        gtk_box_append(GTK_BOX(item), actions);
        gtk_box_append(GTK_BOX(box), item);
    }
}

static void older_clicked(GtkButton *button G_GNUC_UNUSED, gpointer data)
{
    WorkspaceWindow *w = data;
    w->follow_chat = FALSE;
    app_controller_load_older(controller(w));
}

static void read_aloud(GtkButton *button, WorkspaceWindow *w)
{
    if (!w->profile || !w->desktop->vault || !allows(w, METIQ_DESKTOP_FEATURE_talk_speak)) return;
    GtkWidget *body = g_object_get_data(G_OBJECT(button), "message-body");
    talk_read_aloud(w->window, w->profile, w->desktop->vault, gtk_label_get_text(GTK_LABEL(body)));
}

static void timeline_setup(GtkSignalListItemFactory *factory G_GNUC_UNUSED, GtkListItem *item,
                           WorkspaceWindow *w)
{
    GtkWidget *box = gtk_box_new(GTK_ORIENTATION_VERTICAL, 4);
    GtkWidget *heading = label(NULL), *body = label(NULL);
    gtk_widget_add_css_class(heading, "heading");
    gtk_label_set_selectable(GTK_LABEL(body), TRUE);
    gtk_box_append(GTK_BOX(box), heading);
    gtk_box_append(GTK_BOX(box), body);
    GtkWidget *tool = gtk_expander_new("Tool Result");
    GtkWidget *tool_detail = label(NULL);
    gtk_label_set_selectable(GTK_LABEL(tool_detail), TRUE);
    gtk_expander_set_child(GTK_EXPANDER(tool), tool_detail);
    gtk_box_append(GTK_BOX(box), tool);
    GtkWidget *read = gtk_button_new_with_label("Read Aloud");
    gtk_widget_set_halign(read, GTK_ALIGN_START);
    g_object_set_data(G_OBJECT(read), "message-body", body);
    g_signal_connect(read, "clicked", G_CALLBACK(read_aloud), w);
    gtk_box_append(GTK_BOX(box), read);
    gtk_list_item_set_child(item, box);
    gtk_list_item_set_activatable(item, FALSE);
}

static void timeline_bind(GtkSignalListItemFactory *factory G_GNUC_UNUSED, GtkListItem *item,
                          WorkspaceWindow *w)
{
    GtkWidget *heading = gtk_widget_get_first_child(gtk_list_item_get_child(item));
    const char *row = gtk_string_object_get_string(GTK_STRING_OBJECT(gtk_list_item_get_item(item)));
    const char *separator = strchr(row, '\n');
    g_autofree char *title = g_strndup(row, separator - row);
    GtkWidget *body = gtk_widget_get_next_sibling(heading);
    GtkExpander *tool = GTK_EXPANDER(gtk_widget_get_next_sibling(body));
    gboolean saved_tool = !strcmp(title, "Tool Result");
    gtk_widget_set_visible(heading, !saved_tool);
    gtk_widget_set_visible(body, !saved_tool);
    gtk_widget_set_visible(GTK_WIDGET(tool), saved_tool);
    gtk_expander_set_expanded(tool, FALSE);
    gtk_widget_set_visible(gtk_widget_get_next_sibling(GTK_WIDGET(tool)), !saved_tool && allows(w, METIQ_DESKTOP_FEATURE_talk_speak));
    gtk_label_set_text(GTK_LABEL(gtk_expander_get_child(tool)), saved_tool ? separator + 1 : "");
    gtk_label_set_text(GTK_LABEL(heading), title);
    gtk_label_set_text(GTK_LABEL(body), saved_tool ? "" : separator + 1);
}

static void update_timeline(WorkspaceWindow *w, const json_t *messages)
{
    g_autoptr(GPtrArray) rows = g_ptr_array_new_with_free_func(g_free);
    size_t i;
    json_t *row;
    json_array_foreach(messages, i, row) {
        const char *role = app_string(row, "role"), *text = app_string(row, "text");
        const char *title = g_strcmp0(role, "assistant") == 0 ? "Assistant" :
                            g_strcmp0(role, "user") == 0 ? "You" :
                            g_strcmp0(role, "tool") == 0 ? "Tool Result" : NULL;
        if (!g_strcmp0(role, "tool")) text = app_string(json_object_get(row, "meta"), "tool_call_id");
        if (title && text && *text) g_ptr_array_add(rows, g_strconcat(title, "\n", text, NULL));
    }
    guint old = g_list_model_get_n_items(G_LIST_MODEL(w->timeline)), count = rows->len;
    guint prefix = 0, suffix = 0;
    if (w->timeline_epoch == w->epoch) {
        // Keep existing list items alive across append and prepend. GTK can
        // then anchor the viewport to the same item, rather than an offset.
        while (suffix < MIN(old, count) &&
               !strcmp(gtk_string_list_get_string(w->timeline, old - suffix - 1),
                       g_ptr_array_index(rows, count - suffix - 1))) suffix++;
        while (prefix < MIN(old, count) - suffix &&
               !strcmp(gtk_string_list_get_string(w->timeline, prefix), g_ptr_array_index(rows, prefix))) prefix++;
    } else {
        w->timeline_epoch = w->epoch;
        w->follow_chat = TRUE;
    }
    if (old != prefix + suffix || count != prefix + suffix) {
        // Splice expects a NULL-terminated range, including when there are
        // only removals. The array owns all the strings after the call.
        g_ptr_array_insert(rows, count - suffix, NULL);
        gtk_string_list_splice(w->timeline, prefix, old - prefix - suffix,
                               (const char *const *)rows->pdata + prefix);
    }
}

static char *tool_card_key(const json_t *row)
{
    const char *turn = app_string(row, "turn");
    return g_strdup_printf("%zu:%s%s", strlen(turn), turn, app_string(row, "call"));
}

static void render_tool_cards(WorkspaceWindow *w, const json_t *rows)
{
    GtkWidget *box = UI(w, "chat_tools");
    g_autoptr(GHashTable) by_key = g_hash_table_new(g_str_hash, g_str_equal);
    for (GtkWidget *child = gtk_widget_get_first_child(box); child; child = gtk_widget_get_next_sibling(child))
        g_hash_table_insert(by_key, g_object_get_data(G_OBJECT(child), "tool-key"), child);
    size_t i;
    json_t *row;
    json_array_foreach(rows, i, row) {
        g_autofree char *key = tool_card_key(row);
        GtkWidget *card = g_hash_table_lookup(by_key, key);
        if (!card) {
            card = gtk_expander_new(NULL);
            GtkWidget *body = label(NULL);
            gtk_label_set_selectable(GTK_LABEL(body), TRUE);
            gtk_expander_set_child(GTK_EXPANDER(card), body);
            gtk_box_append(GTK_BOX(box), card);
            g_object_set_data_full(G_OBJECT(card), "tool-key", g_steal_pointer(&key), g_free);
        } else g_hash_table_remove(by_key, key);
        const char *state = app_string(row, "state");
        const char *detail = app_string(row, "detail");
        g_autofree char *title = g_strdup_printf("%s — %s", app_string(row, "name"), state);
        gtk_expander_set_label(GTK_EXPANDER(card), title);
        gtk_label_set_text(GTK_LABEL(gtk_expander_get_child(GTK_EXPANDER(card))), *detail ? detail : state);
    }
    GHashTableIter iter;
    gpointer item;
    g_hash_table_iter_init(&iter, by_key);
    while (g_hash_table_iter_next(&iter, NULL, &item)) {
        g_hash_table_iter_remove(&iter);
        gtk_box_remove(GTK_BOX(box), item);
    }
}

static void render_chat(WorkspaceWindow *w, gboolean rebuild, const char *error)
{
    AppController *c = controller(w);
    const char *session = w->session;
    detail_title(w);
    render_outbox(w);
    AppState s = c ? app_controller_state(c) : APP_DISCONNECTED;
    gtk_stack_set_visible_child_name(GTK_STACK(UI(w, "body")), session || s == APP_READY || app_controller_saved(c) ? "chat" : "empty");

    if (rebuild) {
        GtkWidget *history = UI(w, "history");
        clear_box(history);
        if (app_controller_saved(c)) gtk_box_append(GTK_BOX(history), label("Saved / Offline"));
        if (app_controller_has_older(c)) {
            GtkWidget *older = gtk_button_new_with_mnemonic("_Load Older Messages");
            gtk_widget_set_halign(older, GTK_ALIGN_START);
            g_signal_connect(older, "clicked", G_CALLBACK(older_clicked), w);
            gtk_box_append(GTK_BOX(history), older);
        }
        if (!session && (s == APP_READY || app_controller_saved(c)))
            gtk_box_append(GTK_BOX(history), label("Select a session or start a new chat"));
        if (error) gtk_box_append(GTK_BOX(history), label(error));
        update_timeline(w, c ? app_controller_messages(c) : NULL);
    }
    const MetiqChatPreview *p = app_controller_preview(c);
    gtk_label_set_text(GTK_LABEL(UI(w, "preview")), or_empty(p->text));
    gtk_widget_set_visible(UI(w, "preview"), p->text && *p->text);
    const char *run = app_controller_run_status(c);
    gtk_label_set_text(GTK_LABEL(UI(w, "activity")), or_empty(run));
    render_tool_cards(w, app_controller_tools(c));
    const char *reasoning = app_controller_reasoning(c);
    GtkWidget *reasoning_card = UI(w, "chat_reasoning");
    if (!reasoning) gtk_expander_set_expanded(GTK_EXPANDER(reasoning_card), FALSE);
    gtk_widget_set_visible(reasoning_card, reasoning != NULL);
    gtk_label_set_text(GTK_LABEL(UI(w, "chat_reasoning_text")), or_empty(reasoning));
    composer_state(w);
}

typedef struct {
    WorkspaceWindow *w;
    AppFence fence;
    guint64 epoch;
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

static PromptAction *prompt_action(WorkspaceWindow *w, const char *id)
{
    PromptAction *a = g_new0(PromptAction, 1);
    a->w = w;
    a->id = g_strdup(id);
    a->fence = window_fence(w);
    a->epoch = w->epoch;
    return a;
}

static void decision_clicked(GtkButton *button G_GNUC_UNUSED, gpointer data)
{
    PromptAction *a = data;
    if (a->w->desktop->quitting || a->epoch != a->w->epoch || !same_connection(a->w, a->fence)) return;
    app_controller_approve(controller(a->w), a->fence, a->id, a->decision);
}

static void answer_clicked(GtkButton *button G_GNUC_UNUSED, gpointer data)
{
    PromptAction *a = data;
    if (a->w->desktop->quitting || a->epoch != a->w->epoch || !same_connection(a->w, a->fence)) return;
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
    app_controller_answer(controller(a->w), a->fence, a->id, answers);
}

static gboolean visible_prompt(WorkspaceWindow *w, const json_t *row)
{
    const char *session = app_string(row, "sessionKey");
    return !session || !*session || !g_strcmp0(session, app_controller_session(controller(w)));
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

static void render_approvals(WorkspaceWindow *w, GtkWidget *parent, gboolean inbox, const char *err)
{
    clear_box(parent);
    if (!controller(w) || (inbox && !app_os_can_open(controller(w), METIQ_DESKTOP_FEATURE_approvals_read))) return;
    if (inbox) {
        GtkWidget *heading = label("Inbox");
        gtk_widget_add_css_class(heading, "heading");
        gtk_box_append(GTK_BOX(parent), heading);
    }
    if (err) gtk_box_append(GTK_BOX(parent), label("Could not refresh approvals"));
    size_t i;
    json_t *row;
    const json_t *rows = app_controller_approvals(controller(w));
    if (inbox && !err && !json_array_size(rows)) gtk_box_append(GTK_BOX(parent), label("No pending approvals"));
    json_array_foreach(rows, i, row) {
        if (!inbox && !visible_prompt(w, row)) continue;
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
        if (!allows(w, METIQ_DESKTOP_FEATURE_approvals_decide)) continue;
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

static void approval_rows(WorkspaceWindow *w, const char *err)
{
    render_approvals(w, UI(w, "approvals"), FALSE, err);
    if (w->approval_inbox) render_approvals(w, w->approval_inbox, TRUE, err);
}

static void question_rows(WorkspaceWindow *w, const char *err)
{
    GtkWidget *parent = UI(w, "questions");
    clear_box(parent);
    if (err) gtk_box_append(GTK_BOX(parent), label("Could not refresh questions"));
    size_t i;
    json_t *row;
    json_array_foreach(app_controller_questions(controller(w)), i, row) {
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
        if (supported && a->fields->len && allows(w, METIQ_DESKTOP_FEATURE_questions_answer)) {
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

/* Labels are presentation; the generated route IDs are the navigation keys. */
static const char *section_title(const char *route)
{
    static const struct { const char *id, *title; } labels[] = {
        {METIQ_DESKTOP_ROUTE_overview, "Overview"}, {METIQ_DESKTOP_ROUTE_chat, "Chat"},
        {METIQ_DESKTOP_ROUTE_tasks, "Tasks"}, {METIQ_DESKTOP_ROUTE_routines, "Routines"},
        {METIQ_DESKTOP_ROUTE_library, "Library"}, {METIQ_DESKTOP_ROUTE_capabilities, "Capabilities"},
        {METIQ_DESKTOP_ROUTE_connections, "Connections"}, {METIQ_DESKTOP_ROUTE_settings, "Settings"},
        {METIQ_DESKTOP_ROUTE_diagnostics, "Diagnostics"}, {METIQ_DESKTOP_ROUTE_workspace, "Workspace"}
    };
    for (guint i = 0; i < G_N_ELEMENTS(labels); i++)
        if (!strcmp(labels[i].id, route)) return labels[i].title;
    return route;
}

static void section_summary(WorkspaceWindow *w)
{
    if (!w->route) return;
    gboolean chat = !strcmp(w->route, METIQ_DESKTOP_ROUTE_chat);
    gboolean available = chat && app_surface_gate(controller(w), app_surface_feature(METIQ_DESKTOP_FEATURE_agents_read)) == SURFACE_OK;
    gtk_widget_set_visible(w->agent_expander, available);
    tenancy_bind(w->agent_picker, available ? controller(w) : NULL, w->epoch);
    tenancy_bind(w->tenancy, !strcmp(w->route, METIQ_DESKTOP_ROUTE_settings) ? controller(w) : NULL, w->epoch);
    if (chat) return;
    GtkStack *pages = GTK_STACK(UI(w, "workspace_pages"));
    GtkWidget *page = gtk_stack_get_child_by_name(pages, w->route);
    if (!strcmp(w->route, METIQ_DESKTOP_ROUTE_connections)) {
        connections_page_update(w->connections, controller(w), NULL);
        return;
    }
    if (!strcmp(w->route, METIQ_DESKTOP_ROUTE_capabilities)) {
        capabilities_bind(w->capabilities, controller(w));
        return;
    }
    GtkLabel *summary = g_object_get_data(G_OBJECT(page), "summary");
    AppController *c = controller(w);
    if (page == w->workspace_tabs) {
        terminal_workspace_bind(w->terminal, w->profile, w->desktop->vault, c);
        return;
    }
    g_autoptr(GString) text = g_string_new(NULL);
    if (w->profile) {
        g_string_append_printf(text, "%s\n%s", app_string(w->profile, "endpoint"),
            app_controller_state(c) == APP_READY ? "Connected" :
            app_controller_state_detail(c) ? app_controller_state_detail(c) : "Not connected");
    } else g_string_append(text, "Select a daemon from Daemon Profiles to get started");
    /* Library tabs own their scrolling. Keep the capability report in Diagnostics
       so it cannot consume the space allocated to the graph and its controls. */
    if (!strcmp(w->route, METIQ_DESKTOP_ROUTE_library)) {
        if (!metiq_web_component_engine_available())
            g_string_append(text, "\n\nHTML content is unavailable in this build");
        gtk_label_set_text(summary, text->str);
        return;
    }
    for (guint i = 0; i < G_N_ELEMENTS(metiq_desktop_features); i++) {
        const MetiqDesktopFeatureRule *rule = &metiq_desktop_features[i];
        if (!strcmp(rule->id, METIQ_DESKTOP_FEATURE_web_component_engine)) {
            if (!strcmp(w->route, METIQ_DESKTOP_ROUTE_diagnostics) ||
                (!metiq_web_component_engine_available() &&
                 (!strcmp(w->route, METIQ_DESKTOP_ROUTE_tasks) || !strcmp(w->route, METIQ_DESKTOP_ROUTE_workspace) ||
                  !strcmp(w->route, METIQ_DESKTOP_ROUTE_capabilities))))
                g_string_append(text, metiq_web_component_engine_available() ? "\n\nHTML engine: Installed" :
                    "\n\nHTML content is unavailable in this build");
            continue;
        }
        if (!strcmp(rule->status, "local") ||
            (strcmp(rule->route, w->route) && strcmp(w->route, METIQ_DESKTOP_ROUTE_diagnostics))) continue;
        g_autofree char *name = g_strdup(rule->id);
        g_strdelimit(name, "-", ' ');
        name[0] = g_ascii_toupper(name[0]);
        const char *status = feature_summary_status(c, rule);
        g_string_append_printf(text, "\n\n%s: %s", name, status);
    }
    gtk_label_set_text(summary, text->str);
}

static void navigate(WorkspaceWindow *w, const char *route, gboolean show_detail)
{
    GtkStack *pages = GTK_STACK(UI(w, "workspace_pages"));
    GtkListBox *sections = GTK_LIST_BOX(UI(w, "sections"));
    for (guint i = 0; metiq_desktop_routes[i]; i++) {
        if (strcmp(route, metiq_desktop_routes[i])) continue;
        if (g_strcmp0(w->route, route)) {
            if (w->route) {
                GtkWidget *old = gtk_stack_get_child_by_name(pages, w->route);
                management_bind(g_object_get_data(G_OBJECT(old), "management"), NULL, APP_STATE);
                tasks_page_bind(g_object_get_data(G_OBJECT(old), "tasks-page"), NULL, APP_STATE);
                if (old == w->capabilities) capabilities_bind(old, NULL);
            }
            w->epoch++;
        }
        w->route = metiq_desktop_routes[i];
        gtk_list_box_select_row(sections, gtk_list_box_get_row_at_index(sections, i));
        gtk_stack_set_visible_child_name(pages, w->route);
        adw_navigation_page_set_title(ADW_NAVIGATION_PAGE(UI(w, "detail")), section_title(w->route));
        detail_title(w);
        gboolean chat = !strcmp(w->route, METIQ_DESKTOP_ROUTE_chat);
        gtk_widget_set_visible(UI(w, "sessions"), chat);
        gtk_widget_set_visible(UI(w, "sessions_heading"), chat);
        composer_state(w);
        if (controller(w) && (chat || !strcmp(w->route, METIQ_DESKTOP_ROUTE_overview))) approval_rows(w, NULL);
        if (chat && controller(w)) question_rows(w, NULL);
        section_summary(w);
        GtkWidget *page = gtk_stack_get_child_by_name(pages, w->route);
        management_bind(g_object_get_data(G_OBJECT(page), "management"), controller(w), APP_STATE);
        tasks_page_bind(g_object_get_data(G_OBJECT(page), "tasks-page"), controller(w), APP_STATE);
        settings_bind(g_object_get_data(G_OBJECT(page), "settings-page"), controller(w), FALSE);
        if (show_detail)
            adw_navigation_split_view_set_show_content(ADW_NAVIGATION_SPLIT_VIEW(UI(w, "split")), TRUE);
        return;
    }
}

static void section_activated(GtkListBox *list G_GNUC_UNUSED, GtkListBoxRow *row, gpointer data)
{
    navigate(data, g_object_get_data(G_OBJECT(row), "route"), TRUE);
}

static void created_session(const char *key, const char *agent, gpointer data);

static void make_sections(WorkspaceWindow *w)
{
    GtkStack *pages = GTK_STACK(UI(w, "workspace_pages"));
    GtkListBox *sections = GTK_LIST_BOX(UI(w, "sections"));
    accessible(GTK_WIDGET(sections), "Workspace Sections");
    for (guint i = 0; metiq_desktop_routes[i]; i++) {
        const char *route = metiq_desktop_routes[i];
        const char *title = section_title(route);
        GtkWidget *row = gtk_list_box_row_new();
        GtkWidget *name = label(title);
        gtk_widget_set_margin_start(name, 12);
        gtk_widget_set_margin_end(name, 12);
        gtk_widget_set_margin_top(name, 8);
        gtk_widget_set_margin_bottom(name, 8);
        gtk_list_box_row_set_child(GTK_LIST_BOX_ROW(row), name);
        accessible(row, title);
        g_object_set_data(G_OBJECT(row), "route", (gpointer)route);
        gtk_list_box_append(sections, row);

        if (!strcmp(route, METIQ_DESKTOP_ROUTE_chat)) {
            w->agent_picker = tenancy_page_new(created_session, w);
            w->agent_expander = gtk_expander_new_with_mnemonic("_New Session");
            GtkWidget *catalog = gtk_scrolled_window_new();
            gtk_scrolled_window_set_policy(GTK_SCROLLED_WINDOW(catalog), GTK_POLICY_NEVER, GTK_POLICY_AUTOMATIC);
            gtk_scrolled_window_set_min_content_height(GTK_SCROLLED_WINDOW(catalog), 180);
            gtk_scrolled_window_set_child(GTK_SCROLLED_WINDOW(catalog), w->agent_picker);
            gtk_expander_set_child(GTK_EXPANDER(w->agent_expander), catalog);
            adw_toolbar_view_add_top_bar(ADW_TOOLBAR_VIEW(UI(w, "chat_page")), w->agent_expander);
            GtkWidget *chat_tabs = gtk_notebook_new();
            w->changes = review_page_new(TRUE);
            gtk_notebook_append_page(GTK_NOTEBOOK(chat_tabs), UI(w, "chat_page"), gtk_label_new("Conversation"));
            gtk_notebook_append_page(GTK_NOTEBOOK(chat_tabs), w->changes, gtk_label_new("Changes"));
            gtk_widget_set_visible(w->changes, FALSE);
            gtk_stack_add_named(pages, chat_tabs, route);
        } else if (!strcmp(route, METIQ_DESKTOP_ROUTE_capabilities)) {
            w->capabilities = capabilities_page_new();
            gtk_stack_add_named(pages, w->capabilities, route);
        } else if (!strcmp(route, METIQ_DESKTOP_ROUTE_connections)) {
            w->connections = connections_page_new();
            gtk_stack_add_named(pages, w->connections, route);
        } else if (!strcmp(route, METIQ_DESKTOP_ROUTE_workspace)) {
            w->terminal = terminal_workspace_new();
            w->workspace_tabs = gtk_notebook_new();
            w->worktrees = review_page_new(FALSE);
            gtk_notebook_append_page(GTK_NOTEBOOK(w->workspace_tabs), w->worktrees, gtk_label_new("Worktrees"));
            gtk_notebook_append_page(GTK_NOTEBOOK(w->workspace_tabs), w->terminal, gtk_label_new("Terminal"));
            gtk_stack_add_named(pages, w->workspace_tabs, route);
        } else {
            gboolean library = !strcmp(route, METIQ_DESKTOP_ROUTE_library);
            GtkWidget *scroll = library ? gtk_box_new(GTK_ORIENTATION_VERTICAL, 0) : gtk_scrolled_window_new();
            if (!library) gtk_scrolled_window_set_policy(GTK_SCROLLED_WINDOW(scroll), GTK_POLICY_NEVER, GTK_POLICY_AUTOMATIC);
            GtkWidget *box = gtk_box_new(GTK_ORIENTATION_VERTICAL, 12);
            gtk_widget_set_vexpand(box, TRUE);
            gtk_widget_set_margin_start(box, 18);
            gtk_widget_set_margin_end(box, 18);
            gtk_widget_set_margin_top(box, 16);
            gtk_widget_set_margin_bottom(box, 16);
            GtkWidget *summary = label(NULL);
            gtk_label_set_selectable(GTK_LABEL(summary), TRUE);
            gtk_box_append(GTK_BOX(box), summary);
            if (!strcmp(route, METIQ_DESKTOP_ROUTE_overview)) {
                w->approval_inbox = gtk_box_new(GTK_ORIENTATION_VERTICAL, 8);
                gtk_box_append(GTK_BOX(box), w->approval_inbox);
            }
            g_object_set_data(G_OBJECT(scroll), "summary", summary);
            if (!strcmp(route, METIQ_DESKTOP_ROUTE_tasks)) {
                gtk_widget_set_visible(summary, FALSE);
                GtkWidget *tasks = tasks_page_new();
                gtk_box_append(GTK_BOX(box), tasks);
                g_object_set_data(G_OBJECT(scroll), "tasks-page", tasks);
            }
            GtkWidget *management = management_page(route);
            if (management) {
                gtk_box_append(GTK_BOX(box), management);
                g_object_set_data(G_OBJECT(scroll), "management", management);
            }
            if (!strcmp(route, METIQ_DESKTOP_ROUTE_settings)) {
                GtkWidget *settings = settings_page_new();
                gtk_box_append(GTK_BOX(box), settings);
                g_object_set_data(G_OBJECT(scroll), "settings-page", settings);
            }
            if (!strcmp(route, METIQ_DESKTOP_ROUTE_settings) || !strcmp(route, METIQ_DESKTOP_ROUTE_connections)) {
                gboolean settings = !strcmp(route, METIQ_DESKTOP_ROUTE_settings);
                if (settings) {
                    w->tenancy = tenancy_page_new(NULL, NULL);
                    gtk_box_append(GTK_BOX(box), w->tenancy);
                }
                GtkWidget *button = gtk_button_new_with_mnemonic(settings ? "_Preferences" : "_Add Daemon…");
                gtk_actionable_set_action_name(GTK_ACTIONABLE(button), settings ? "app.preferences" : "app.add");
                gtk_widget_set_halign(button, GTK_ALIGN_START);
                gtk_box_prepend(GTK_BOX(box), button);
            }
            if (library) gtk_box_append(GTK_BOX(scroll), box);
            else gtk_scrolled_window_set_child(GTK_SCROLLED_WINDOW(scroll), box);
            gtk_stack_add_named(pages, scroll, route);
        }
    }
    g_signal_connect(sections, "row-activated", G_CALLBACK(section_activated), w);
    navigate(w, METIQ_DESKTOP_ROUTE_overview, FALSE);
}

static void render_sessions(WorkspaceWindow *w)
{
    guint selected = GTK_INVALID_LIST_POSITION;
    gtk_string_list_splice(w->sessions, 0, g_list_model_get_n_items(G_LIST_MODEL(w->sessions)), NULL);
    const json_t *rows = (allows(w, METIQ_DESKTOP_FEATURE_sessions) || app_controller_saved(controller(w))) ?
        json_object_get(app_controller_sessions(controller(w)), "sessions") : NULL;
    const char *session = w->session;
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

static void select_session(WorkspaceWindow *w, const char *key, const char *agent)
{
    if (!controller(w)) return;
    if (g_strcmp0(w->session, key)) {
        w->epoch++;
        g_free(w->session);
        w->session = g_strdup(key);
        g_clear_pointer(&w->session_agent, g_free);
        if (agent) w->session_agent = g_strdup(agent);
        else {
            size_t i; json_t *row;
            const json_t *list = json_object_get(app_controller_sessions(controller(w)), "sessions");
            json_array_foreach(list, i, row)
                if (!g_strcmp0(app_string(row, "key"), key)) {
                    w->session_agent = g_strdup(app_string(row, "agentId"));
                    break;
                }
        }
        gtk_editable_set_text(GTK_EDITABLE(UI(w, "message")), "");
    }
    navigate(w, METIQ_DESKTOP_ROUTE_chat, TRUE);
    app_controller_select(controller(w), w->session);
    render_sessions(w);
    adw_navigation_split_view_set_show_content(ADW_NAVIGATION_SPLIT_VIEW(UI(w, "split")), TRUE);
}

static void created_session(const char *key, const char *agent, gpointer data)
{
    WorkspaceWindow *w = data;
    gtk_expander_set_expanded(GTK_EXPANDER(w->agent_expander), FALSE);
    select_session(w, key, agent);
    gtk_widget_grab_focus(UI(w, "message"));
}

static void session_activated(GtkListView *list G_GNUC_UNUSED, guint pos, gpointer data)
{
    WorkspaceWindow *w = data;
    const char *key = gtk_string_list_get_string(w->sessions, pos);
    if (key) select_session(w, key, NULL);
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

static void profile_menu_button(GtkBox *box, GtkPopover *popover, const char *title,
                                const char *action, const char *target)
{
    GtkWidget *button = gtk_button_new_with_label(title);
    gtk_widget_add_css_class(button, "flat");
    GtkLabel *text = GTK_LABEL(gtk_button_get_child(GTK_BUTTON(button)));
    gtk_label_set_xalign(text, 0);
    gtk_label_set_max_width_chars(text, 38);
    gtk_label_set_ellipsize(text, PANGO_ELLIPSIZE_END);
    gtk_accessible_update_property(GTK_ACCESSIBLE(button), GTK_ACCESSIBLE_PROPERTY_LABEL, title, -1);
    if (target) gtk_actionable_set_action_target(GTK_ACTIONABLE(button), "s", target);
    gtk_actionable_set_action_name(GTK_ACTIONABLE(button), action);
    g_signal_connect_object(button, "clicked", G_CALLBACK(gtk_popover_popdown), popover, G_CONNECT_SWAPPED);
    gtk_box_append(box, button);
}

static void profile_menu(WorkspaceWindow *w)
{
    // GTK 4.14 exposes the model-menu rows without accessible names.
    GtkPopover *popover = GTK_POPOVER(gtk_popover_new());
    GtkBox *box = GTK_BOX(gtk_box_new(GTK_ORIENTATION_VERTICAL, 0));
    gtk_popover_set_child(popover, GTK_WIDGET(box));
    if (w->desktop->rows->len) {
        GtkWidget *scroll = gtk_scrolled_window_new();
        GtkBox *profiles = GTK_BOX(gtk_box_new(GTK_ORIENTATION_VERTICAL, 0));
        gtk_scrolled_window_set_policy(GTK_SCROLLED_WINDOW(scroll), GTK_POLICY_NEVER, GTK_POLICY_AUTOMATIC);
        gtk_scrolled_window_set_max_content_height(GTK_SCROLLED_WINDOW(scroll), 120);
        gtk_scrolled_window_set_propagate_natural_height(GTK_SCROLLED_WINDOW(scroll), TRUE);
        gtk_scrolled_window_set_child(GTK_SCROLLED_WINDOW(scroll), GTK_WIDGET(profiles));
        for (guint i = 0; i < w->desktop->rows->len; i++) {
            json_t *row = w->desktop->rows->pdata[i];
            profile_menu_button(profiles, popover, app_string(row, "endpoint"), "app.profile", app_string(row, "id"));
        }
        gtk_box_append(box, scroll);
        gtk_box_append(box, gtk_separator_new(GTK_ORIENTATION_HORIZONTAL));
    }
    profile_menu_button(box, popover, "Add Daemon…", "app.add", NULL);
    profile_menu_button(box, popover, "Pair Selected Daemon…", "app.pair", NULL);
    profile_menu_button(box, popover, "Reconnect", "app.reconnect", NULL);
    profile_menu_button(box, popover, "Refresh Outbox", "app.refresh-outbox", NULL);
    profile_menu_button(box, popover, "Disconnect", "app.disconnect", NULL);
    gtk_menu_button_set_popover(GTK_MENU_BUTTON(UI(w, "profiles")), GTK_WIDGET(popover));
}

static gboolean listed_profile(WorkspaceWindow *w, const json_t *row)
{
    for (guint i = 0; row && i < w->desktop->rows->len; i++)
        if (json_equal(row, w->desktop->rows->pdata[i])) return TRUE;
    return FALSE;
}

static void remember_selection(WorkspaceWindow *w, const json_t *row)
{
    if (w->desktop->selected_path &&
        !g_file_set_contents_full(w->desktop->selected_path, app_string(row, "id"), -1,
                                  G_FILE_SET_CONTENTS_CONSISTENT | G_FILE_SET_CONTENTS_DURABLE, 0600, NULL))
        toast(w, "Could not remember the selected daemon");
}

static void bind_profile(WorkspaceWindow *w, json_t *row, json_t *auth, gboolean force, gboolean remember)
{
    gboolean created;
    DaemonContext *next = daemon_contexts_get(w->desktop->contexts, row, &created);
    if (!next) { toast(w, "The daemon profile could not be activated"); return; }
    if (next != w->context || force || auth) {
        pending_edit_close(GTK_WIDGET(w->window));
        terminal_workspace_stop(w->terminal);
        w->epoch++;
        AppController *previous = controller(w);
        w->context = next;
        g_clear_pointer(&w->session, g_free);
        g_clear_pointer(&w->session_agent, g_free);
        if (previous) app_controller_select(previous, NULL);
    }
#ifdef METIQ_HAVE_SIGNER
    if (w->profile != daemon_context_profile(next)) app_signer_reset(w->window);
#endif
    w->profile = daemon_context_profile(next);
    if (remember && (!auth || listed_profile(w, row))) remember_selection(w, row);
    gboolean supported = app_transport(row) != APP_TRANSPORT_UNSUPPORTED;
    set_action(w, "pair", supported);
    set_action(w, "device-key", supported);
#ifdef METIQ_HAVE_SIGNER
    set_action(w, "nostr-signer", TRUE);
#endif
    gtk_editable_set_text(GTK_EDITABLE(UI(w, "message")), "");
    if (auth && w->desktop->store)
        app_controller_pair(controller(w), row, auth, w->desktop->store);
    else if (created || force || auth)
        app_controller_connect(controller(w), row, auth, auth != NULL);
    else change(controller(w), APP_STATE, app_controller_state_detail(controller(w)), w);
}

static void connect_profile(WorkspaceWindow *w, json_t *row, json_t *auth, gboolean force)
{
    bind_profile(w, row, auth, force, TRUE);
}

typedef struct {
    WorkspaceWindow *w;
    AdwAlertDialog *dialog;
    AdwComboRow *transport;
    AdwEntryRow *endpoint, *path;
    AdwPasswordEntryRow *code;
    AdwSwitchRow *offline;
    AdwSwitchRow *administrator;
    json_t *existing;
    guint64 epoch;
    AppFence fence;
    gboolean rotate;
} Setup;

static void setup_free(gpointer data)
{
    Setup *s = data;
    json_decref(s->existing);
    g_free(s);
}

static AppTransport setup_transport(const Setup *s)
{
    return s->existing ? app_transport(s->existing) :
        adw_combo_row_get_selected(s->transport) == 0 ? APP_TRANSPORT_LOCAL : APP_TRANSPORT_WSS;
}

static void setup_transport_changed(GObject *source G_GNUC_UNUSED, GParamSpec *spec G_GNUC_UNUSED, Setup *s)
{
    gboolean local = setup_transport(s) == APP_TRANSPORT_LOCAL;
    gboolean available = local || (setup_transport(s) == APP_TRANSPORT_WSS && metiq_client_wss_supported());
    adw_alert_dialog_set_response_enabled(s->dialog, "pair", available);
    if (s->existing && !g_strcmp0(app_string(s->existing, "transport"), "fips"))
        adw_alert_dialog_set_body(s->dialog, APP_FIPS_UNAVAILABLE);
    else if (!s->rotate) adw_alert_dialog_set_body(s->dialog, !available ?
        "Remote connections need a libsoup build with aggregate WebSocket message limits." : local ?
        "Confirm the loopback address. Use the daemon’s private bootstrap file or a setup code from an authorized operator." :
        "Confirm the address. Remote daemons require a trusted TLS certificate and a setup code from an authorized operator.");
    gtk_widget_set_visible(GTK_WIDGET(s->path), local);
    adw_preferences_row_set_title(ADW_PREFERENCES_ROW(s->code), local ? "_Setup code (optional)" : "_Setup code");
    if (!s->existing)
        gtk_editable_set_text(GTK_EDITABLE(s->endpoint), local ? "ws://127.0.0.1:18789/ws" : "");
    gtk_editable_set_text(GTK_EDITABLE(s->code), "");
}

static void setup_response(AdwAlertDialog *dialog, const char *response, gpointer data)
{
    Setup *s = data;
    WorkspaceWindow *w = s->w;
    if (strcmp(response, "pair") || w->desktop->quitting || g_object_get_data(G_OBJECT(w->window), "deleting-device") ||
        s->epoch != w->epoch || !same_connection(w, s->fence)) return;
    g_autoptr(GError) error = NULL;
    const char *ep = gtk_editable_get_text(GTK_EDITABLE(s->endpoint));
    AppTransport transport = setup_transport(s);
    g_autoptr(json_t) row = s->existing && !s->rotate ? json_incref(s->existing) : app_gateway_profile(transport, ep);
    g_autofree char *code = g_strdup(gtk_editable_get_text(GTK_EDITABLE(s->code)));
    gtk_editable_set_text(GTK_EDITABLE(s->code), "");
    g_autoptr(json_t) auth = row ? app_pairing_auth(row, transport == APP_TRANSPORT_LOCAL ?
        gtk_editable_get_text(GTK_EDITABLE(s->path)) : NULL, code, &error) : NULL;
    if (auth) {
        if (adw_switch_row_get_active(s->administrator)) json_object_set_new(auth, "requestAdmin", json_true());
        connect_profile(w, row, auth, TRUE);
        if (!g_strcmp0(app_string(w->profile, "id"), app_string(row, "id")))
            app_controller_pair_storage_choice(controller(w), adw_switch_row_get_active(s->offline));
    }
    else {
        const char *body = error ? error->message : transport == APP_TRANSPORT_WSS ?
            "Enter a wss:// address with no credentials, query or fragment." :
            "Enter a literal loopback WebSocket address.";
        AdwDialog *notice = adw_alert_dialog_new("Could Not Pair Daemon", body);
        adw_alert_dialog_add_response(ADW_ALERT_DIALOG(notice), "close", "Close");
        adw_dialog_present(notice, GTK_WIDGET(w->window));
    }
    app_wipe_entry_copy(code);
    (void)dialog;
}

static void present_setup_full(WorkspaceWindow *w, json_t *existing, gboolean rotate)
{
    if (!w->desktop->store) { toast(w, "The profile store is not available"); return; }
    Setup *s = g_new0(Setup, 1);
    s->w = w;
    s->existing = json_incref(existing);
    s->rotate = rotate;
    s->epoch = w->epoch;
    s->fence = window_fence(w);
    AdwDialog *dialog = adw_alert_dialog_new(rotate ? "Rotate and Pair Device Key?" : "Trust This Daemon?",
        rotate ? "A new device key and profile will be paired with this daemon. This does not revoke the old device; remove its pairing separately when the new connection is ready." :
        "Confirm the address before pairing. Remote daemons require a setup code from an authorized operator and a trusted TLS certificate.");
    AdwAlertDialog *alert = s->dialog = ADW_ALERT_DIALOG(dialog);
    AdwPreferencesGroup *fields = ADW_PREFERENCES_GROUP(adw_preferences_group_new());
    if (!existing) {
        adw_preferences_group_set_description(fields, APP_FIPS_UNAVAILABLE);
        const char *choices[] = {"Local (loopback)", "Remote (WSS)", NULL};
        g_autoptr(GtkStringList) options = gtk_string_list_new(choices);
        s->transport = ADW_COMBO_ROW(adw_combo_row_new());
        adw_preferences_row_set_title(ADW_PREFERENCES_ROW(s->transport), "Connection");
        adw_combo_row_set_model(s->transport, G_LIST_MODEL(options));
        adw_preferences_group_add(fields, GTK_WIDGET(s->transport));
    }
    s->endpoint = ADW_ENTRY_ROW(adw_entry_row_new());
    s->path = ADW_ENTRY_ROW(adw_entry_row_new());
    s->code = ADW_PASSWORD_ENTRY_ROW(adw_password_entry_row_new());
    adw_preferences_row_set_title(ADW_PREFERENCES_ROW(s->endpoint), "Daemon _address");
    adw_preferences_row_set_title(ADW_PREFERENCES_ROW(s->path), "_Bootstrap file");
    adw_preferences_row_set_use_underline(ADW_PREFERENCES_ROW(s->endpoint), TRUE);
    adw_preferences_row_set_use_underline(ADW_PREFERENCES_ROW(s->path), TRUE);
    adw_preferences_row_set_use_underline(ADW_PREFERENCES_ROW(s->code), TRUE);
    if (existing) gtk_editable_set_text(GTK_EDITABLE(s->endpoint), app_string(existing, "endpoint"));
    gtk_editable_set_editable(GTK_EDITABLE(s->endpoint), !existing);
    if (setup_transport(s) == APP_TRANSPORT_LOCAL) {
        g_autofree char *path = g_build_filename(g_get_home_dir(), ".metiq", "bootstrap.json", NULL);
        gtk_editable_set_text(GTK_EDITABLE(s->path), path);
    }
    adw_preferences_group_add(fields, GTK_WIDGET(s->endpoint));
    adw_preferences_group_add(fields, GTK_WIDGET(s->path));
    adw_preferences_group_add(fields, GTK_WIDGET(s->code));
    s->offline = ADW_SWITCH_ROW(adw_switch_row_new());
    adw_preferences_row_set_title(ADW_PREFERENCES_ROW(s->offline), "_Offline Storage");
    adw_preferences_row_set_use_underline(ADW_PREFERENCES_ROW(s->offline), TRUE);
    adw_action_row_set_subtitle(ADW_ACTION_ROW(s->offline), METIQ_OFFLINE_NOTICE);
    adw_switch_row_set_active(s->offline, existing && !rotate && metiq_storage_enabled(existing));
    adw_preferences_group_add(fields, GTK_WIDGET(s->offline));
    s->administrator = ADW_SWITCH_ROW(adw_switch_row_new());
    adw_preferences_row_set_title(ADW_PREFERENCES_ROW(s->administrator), "Request administrator access");
    adw_action_row_set_subtitle(ADW_ACTION_ROW(s->administrator), "Permits unconfined shells on the daemon host");
    adw_preferences_group_add(fields, GTK_WIDGET(s->administrator));
    adw_alert_dialog_set_extra_child(alert, GTK_WIDGET(fields));
    adw_alert_dialog_add_responses(alert, "cancel", "_Cancel", "pair", "_Trust and Pair", NULL);
    setup_transport_changed(NULL, NULL, s);
    if (s->transport) g_signal_connect(s->transport, "notify::selected", G_CALLBACK(setup_transport_changed), s);
    adw_alert_dialog_set_close_response(alert, "cancel");
    adw_alert_dialog_set_response_appearance(alert, "pair", ADW_RESPONSE_SUGGESTED);
    /* No adw_dialog_set_content_width(): AdwAlertDialog sizes itself, and on
     * libadwaita 1.5.0 (Ubuntu 24.04) setting it segfaults in measure. */
    g_object_set_data_full(G_OBJECT(dialog), "setup", s, setup_free);
    g_signal_connect(alert, "response", G_CALLBACK(setup_response), s);
    adw_dialog_present(dialog, GTK_WIDGET(w->window));
}

static void present_setup(WorkspaceWindow *w, json_t *existing) { present_setup_full(w, existing, FALSE); }
static void onboarding_choose(gpointer data, json_t *profile)
{
    WorkspaceWindow *w = data;
    if (!profile) { present_setup(w, NULL); return; }
    if (!listed_profile(w, profile)) {
        g_ptr_array_add(w->desktop->rows, json_incref(profile));
        profile_menu(w);
    }
    connect_profile(w, profile, NULL, FALSE);
}

static void add_profile(WorkspaceWindow *w)
{
    if (w->desktop->store && w->desktop->vault)
        metiq_onboarding_present(GTK_WIDGET(w->window), w->desktop, onboarding_choose, w);
}

typedef struct { WorkspaceWindow *window; json_t *profile; AppFence fence; guint64 epoch; } DeviceDialog;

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
    WorkspaceWindow *w = d->window;
    if (w->desktop->quitting || d->epoch != w->epoch || d->profile != w->profile || !same_connection(w, d->fence)) return;
    if (!strcmp(response, "rotate")) present_setup_full(w, d->profile, TRUE);
    else if (!strcmp(response, "delete-confirmed")) {
        g_object_set_data(G_OBJECT(w->window), "deleting-device", GINT_TO_POINTER(1));
        app_controller_delete_device(controller(w), d->profile, device_deleted, g_object_ref(w->window));
    }
    else if (!strcmp(response, "delete")) {
        AdwAlertDialog *confirm = ADW_ALERT_DIALOG(adw_alert_dialog_new("Delete Device Key?",
            "Metiq will disconnect and remove this profile’s local device key and token. You must pair again. This does not revoke the old device on the daemon."));
        adw_alert_dialog_add_responses(confirm, "cancel", "_Cancel", "delete-confirmed", "_Delete Key", NULL);
        adw_alert_dialog_set_response_appearance(confirm, "delete-confirmed", ADW_RESPONSE_DESTRUCTIVE);
        adw_alert_dialog_set_close_response(confirm, "cancel");
        DeviceDialog *next = g_new(DeviceDialog, 1);
        *next = (DeviceDialog){w, json_incref(d->profile), d->fence, d->epoch};
        g_object_set_data_full(G_OBJECT(confirm), "device", next, device_dialog_free);
        g_signal_connect(confirm, "response", G_CALLBACK(device_response), next);
        adw_dialog_present(ADW_DIALOG(confirm), GTK_WIDGET(w->window));
    }
}

static void present_device_key(WorkspaceWindow *w)
{
    DeviceDialog *d = g_new(DeviceDialog, 1);
    *d = (DeviceDialog){w, json_incref(w->profile), window_fence(w), w->epoch};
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
    g_object_set_data_full(G_OBJECT(task), "vault", metiq_vault_ref(w->desktop->vault), (GDestroyNotify)metiq_vault_unref);
    g_task_run_in_thread(task, fingerprint_work);
    adw_dialog_present(ADW_DIALOG(dialog), GTK_WIDGET(w->window));
}

static void preview_setting(AdwSwitchRow *row, GParamSpec *pspec G_GNUC_UNUSED, WorkspaceWindow *w)
{
    gtk_label_set_selectable(GTK_LABEL(UI(w, "preview")), adw_switch_row_get_active(row));
}

static void finish_quit(WorkspaceWindow *w)
{
    if (!daemon_contexts_stopped(w->desktop->contexts)) return;
#ifdef METIQ_HAVE_SIGNER
    if (app_signer_busy(w->window)) return;
#endif
#ifdef METIQ_HAVE_PORTAL
    if (w->desktop->portal_pending) return;
#endif
    if (w->desktop->held) { g_application_release(G_APPLICATION(w->desktop->app)); w->desktop->held = FALSE; }
    g_application_quit(G_APPLICATION(w->desktop->app));
}

#ifdef METIQ_HAVE_PORTAL
static void portal_done(GObject *source, GAsyncResult *result, gpointer data)
{
    WorkspaceWindow *w = data;
    g_autoptr(GError) error = NULL;
    gboolean granted = xdp_portal_request_background_finish(XDP_PORTAL(source), result, &error);
    w->desktop->portal_pending = FALSE;
    if (w->desktop->quitting) { finish_quit(w); return; }
    toast(w, granted ? "Background settings updated" : "The desktop did not grant the background request");
}

static void portal_clicked(GtkButton *button, WorkspaceWindow *w)
{
    if (w->desktop->portal_pending || w->desktop->quitting || !app_os_local(METIQ_DESKTOP_FEATURE_app_autostart)) return;
    if (!w->desktop->portal) w->desktop->portal = xdp_portal_initable_new(NULL);
    if (!w->desktop->portal) { toast(w, "The background portal is not available"); return; }
    gboolean enable = g_object_get_data(G_OBJECT(button), "enable-login") != NULL;
    g_autoptr(GPtrArray) command = NULL;
    if (enable) {
        command = g_ptr_array_new();
        g_ptr_array_add(command, "metiq-desktop");
        g_ptr_array_add(command, "--background");
    }
    w->desktop->portal_pending = TRUE;
    xdp_portal_request_background(w->desktop->portal, NULL,
        "Open the Metiq desktop app when signing in", command,
        enable ? XDP_BACKGROUND_FLAG_AUTOSTART : XDP_BACKGROUND_FLAG_NONE,
        w->desktop->portal_cancel, portal_done, w);
}

static void add_portal_preference(AdwPreferencesGroup *group, WorkspaceWindow *w, gboolean enable)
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

static void offline_setting(AdwSwitchRow *row, GParamSpec *pspec G_GNUC_UNUSED, gpointer data)
{
    app_controller_set_offline_storage(data, adw_switch_row_get_active(row));
}

#include "workspace-entry.inc"

static void wake_setting(AdwSwitchRow *row, GParamSpec *pspec G_GNUC_UNUSED, WorkspaceWindow *w)
{
    gboolean enabled = adw_switch_row_get_active(row);
    if (enabled == w->wake_enabled) return;
    if (!(g_application_get_flags(G_APPLICATION(w->desktop->app)) & G_APPLICATION_NON_UNIQUE)) {
        g_autofree char *dir = g_build_filename(g_get_user_config_dir(), "metiq", NULL);
        g_autofree char *path = g_build_filename(dir, "desktop-wake-word", NULL);
        if (g_mkdir_with_parents(dir, 0700) ||
            !g_file_set_contents_full(path, enabled ? "1" : "0", 1, G_FILE_SET_CONTENTS_CONSISTENT, 0600, NULL)) {
            toast(w, "Could not save the wake word preference.");
            if (enabled) { adw_switch_row_set_active(row, FALSE); return; }
        }
    }
    w->wake_enabled = enabled;
    wake_capture_enable(w->wake, enabled);
}

static void settings(WorkspaceWindow *w)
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
    if (controller(w)) {
        AdwPreferencesGroup *storage = ADW_PREFERENCES_GROUP(adw_preferences_group_new());
        adw_preferences_group_set_title(storage, "Offline Storage");
        AdwSwitchRow *row = ADW_SWITCH_ROW(adw_switch_row_new());
        adw_preferences_row_set_title(ADW_PREFERENCES_ROW(row), "_Offline Storage");
        adw_preferences_row_set_use_underline(ADW_PREFERENCES_ROW(row), TRUE);
        adw_action_row_set_subtitle(ADW_ACTION_ROW(row), METIQ_OFFLINE_NOTICE);
        adw_switch_row_set_active(row, app_controller_offline_storage(controller(w)));
        g_signal_connect(row, "notify::active", G_CALLBACK(offline_setting), controller(w));
        adw_preferences_group_add(storage, GTK_WIDGET(row));
        adw_preferences_page_add(page, storage);
    }
#ifdef METIQ_HAVE_PORTAL
    if (app_os_local(METIQ_DESKTOP_FEATURE_app_autostart)) {
        AdwPreferencesGroup *background = ADW_PREFERENCES_GROUP(adw_preferences_group_new());
        adw_preferences_group_set_title(background, "Background");
        adw_preferences_group_set_description(background, "Open the desktop app at login. This does not start or change the local daemon service.");
        add_portal_preference(background, w, TRUE);
        add_portal_preference(background, w, FALSE);
        adw_preferences_page_add(page, background);
    }
#endif
    if (w->desktop->shortcut) {
        AdwPreferencesGroup *entry = ADW_PREFERENCES_GROUP(adw_preferences_group_new());
        adw_preferences_group_set_title(entry, "Quick Entry");
        AdwComboRow *row = ADW_COMBO_ROW(adw_combo_row_new());
        adw_preferences_row_set_title(ADW_PREFERENCES_ROW(row), "Global Shortcut");
        g_autoptr(GtkStringList) choices = gtk_string_list_new((const char *[]){"Off", "Ctrl+Alt+Shift+1", "Ctrl+Alt+Shift+2",
            "Ctrl+Alt+Shift+3", "Ctrl+Alt+Shift+4", "Ctrl+Alt+Shift+5", "Ctrl+Alt+Shift+6",
            "Ctrl+Alt+Shift+7", "Ctrl+Alt+Shift+8", "Ctrl+Alt+Shift+9", NULL});
        adw_combo_row_set_model(row, G_LIST_MODEL(choices));
        adw_combo_row_set_selected(row, global_shortcut_digit(w->desktop->shortcut));
        adw_action_row_set_subtitle(ADW_ACTION_ROW(row), global_shortcut_status(w->desktop->shortcut));
        g_signal_connect(row, "notify::selected", G_CALLBACK(hotkey_changed), w);
        adw_preferences_group_add(entry, GTK_WIDGET(row));
        adw_preferences_page_add(page, entry);
    }
    AdwPreferencesGroup *wake = ADW_PREFERENCES_GROUP(adw_preferences_group_new());
    adw_preferences_group_set_title(wake, "Wake Word");
    AdwSwitchRow *wake_row = ADW_SWITCH_ROW(adw_switch_row_new());
    adw_preferences_row_set_title(ADW_PREFERENCES_ROW(wake_row), "_Listen for Hey Metiq");
    adw_preferences_row_set_use_underline(ADW_PREFERENCES_ROW(wake_row), TRUE);
    adw_action_row_set_subtitle(ADW_ACTION_ROW(wake_row), wake_capture_available() ?
        "Uses the microphone on this device. Opens Talk for the selected daemon and pauses when locked." :
        "The local detector or microphone capture is unavailable.");
    adw_switch_row_set_active(wake_row, w->wake_enabled);
    gtk_widget_set_sensitive(GTK_WIDGET(wake_row), w->wake_enabled || wake_capture_available());
    g_signal_connect(wake_row, "notify::active", G_CALLBACK(wake_setting), w);
    adw_preferences_group_add(wake, GTK_WIDGET(wake_row));
    adw_preferences_page_add(page, wake);
    if (w->desktop->talk_shortcut) {
        AdwPreferencesGroup *talk = ADW_PREFERENCES_GROUP(adw_preferences_group_new());
        adw_preferences_group_set_title(talk, "Talk");
        AdwComboRow *row = ADW_COMBO_ROW(adw_combo_row_new());
        adw_preferences_row_set_title(ADW_PREFERENCES_ROW(row), "Global Push-to-Talk");
        g_autoptr(GtkStringList) choices = gtk_string_list_new((const char *[]){"Off", "Ctrl+Alt+1", "Ctrl+Alt+2",
            "Ctrl+Alt+3", "Ctrl+Alt+4", "Ctrl+Alt+5", "Ctrl+Alt+6", "Ctrl+Alt+7", "Ctrl+Alt+8", "Ctrl+Alt+9", NULL});
        adw_combo_row_set_model(row, G_LIST_MODEL(choices));
        adw_combo_row_set_selected(row, global_shortcut_digit(w->desktop->talk_shortcut));
        adw_action_row_set_subtitle(ADW_ACTION_ROW(row), global_shortcut_status(w->desktop->talk_shortcut));
        g_signal_connect(row, "notify::selected", G_CALLBACK(talk_hotkey_changed), w);
        adw_preferences_group_add(talk, GTK_WIDGET(row));
        adw_preferences_page_add(page, talk);
    }
    adw_preferences_dialog_add(dialog, page);
    adw_dialog_present(ADW_DIALOG(dialog), GTK_WIDGET(w->window));
}

static void review_pending(AdwBanner *banner G_GNUC_UNUSED, WorkspaceWindow *w)
{
    pending_edit_prompt(GTK_WIDGET(w->window), controller(w));
}

static void change(AppController *c, AppChange which, const char *detail, gpointer data)
{
    WorkspaceWindow *w = data;
    if (w->desktop->quitting) return;
    if (which == APP_MCP_APPS && w->route && !strcmp(w->route, METIQ_DESKTOP_ROUTE_capabilities))
        capabilities_bind(w->capabilities, c);
    if (which == APP_STATE || which == APP_SESSIONS || which == APP_HISTORY || which == APP_CHAT || which == APP_APPROVALS)
        app_os_update(w->desktop->os, c, app_string(w->profile, "id"), which,
                      gtk_window_is_active(w->window), detail != NULL && which == APP_APPROVALS);
    if (which == APP_STATE) wake_refresh(w);
    if (which == APP_STATE || which == APP_PENDING_EDITS) {
        GtkWidget *window = GTK_WIDGET(w->window);
        gboolean ready = c && app_controller_state(c) == APP_READY;
        if (!ready) pending_edit_close(window);
        adw_banner_set_revealed(ADW_BANNER(UI(w, "pending_edits_banner")),
            ready && json_array_size(app_controller_pending_rows(c)) != 0);
        if (ready && app_controller_claim_pending_review(c)) pending_edit_prompt(window, c);
    }
    if (which == APP_PENDING_EDITS) {
        GtkWidget *settings = gtk_stack_get_child_by_name(GTK_STACK(UI(w, "workspace_pages")), METIQ_DESKTOP_ROUTE_settings);
        if (settings) settings_pending_changed(g_object_get_data(G_OBJECT(settings), "settings-page"));
    }
    if (which == APP_STATE || which == APP_INBOX_CHANGED) inbox_extras_bind(UI(w, "inbox_extras"), c, which);
    if (w->route && (which == APP_STATE || which == APP_ROUTINES_CHANGED || which == APP_HEALTH_CHANGED || which == APP_TASKS_CHANGED || which == APP_PENDING_EDITS || which == APP_CANVAS_CHANGED || which == APP_MEMORY_CHANGED || which == APP_MEMORY_SYNC_PAIRING)) {
        GtkWidget *page = gtk_stack_get_child_by_name(GTK_STACK(UI(w, "workspace_pages")), w->route);
        management_bind(g_object_get_data(G_OBJECT(page), "management"), c, which);
        tasks_page_bind(g_object_get_data(G_OBJECT(page), "tasks-page"), c, which);
    }
    if (which == APP_STATE || which == APP_CONFIG_CHANGED) {
        GtkWidget *settings = gtk_stack_get_child_by_name(GTK_STACK(UI(w, "workspace_pages")), METIQ_DESKTOP_ROUTE_settings);
        if (settings) settings_bind(g_object_get_data(G_OBJECT(settings), "settings-page"), c, which == APP_CONFIG_CHANGED);
    }
    if (which == APP_STATE) {
        AppState s = c ? app_controller_state(c) : APP_DISCONNECTED;
        if (s == APP_DISCONNECTED || s == APP_PAIRING || s == APP_DENIED ||
            s == APP_LOCKED || s == APP_UNSUPPORTED || s == APP_STOPPED)
            terminal_workspace_stop(w->terminal);
        GtkWidget *banner = UI(w, "banner");
        adw_banner_set_revealed(ADW_BANNER(banner), s != APP_READY && w->profile != NULL);
        adw_banner_set_title(ADW_BANNER(banner), detail ? detail :
                            s == APP_PAIRING ? "Pairing the device…" : "Connecting to the daemon…");
        gboolean retry = listed_profile(w, w->profile) &&
            (s == APP_DENIED || s == APP_LOCKED || s == APP_FAILED || s == APP_DISCONNECTED);
        set_action(w, "pair", w->profile && app_transport(w->profile) != APP_TRANSPORT_UNSUPPORTED && s != APP_PAIRING);
        adw_banner_set_button_label(ADW_BANNER(banner), retry ? "Reconnect" : NULL);
        set_action(w, "reconnect", retry && w->profile);
        set_action(w, "disconnect", w->profile && s != APP_DISCONNECTED);
        if (s != APP_READY) {
            adw_status_page_set_title(ADW_STATUS_PAGE(UI(w, "empty")), w->profile ? "Daemon Profile" : "Add a Daemon");
            adw_status_page_set_description(ADW_STATUS_PAGE(UI(w, "empty")),
                w->profile ? "Use Daemon Profiles to pair or select a daemon" : "Pair Metiq with a daemon to start a chat");
            gtk_widget_set_visible(UI(w, "add"), !w->profile);
        } else {
            if (!w->desktop->held) { g_application_hold(G_APPLICATION(w->desktop->app)); w->desktop->held = TRUE; }
        }
        if (c) {
            render_sessions(w);
            render_chat(w, TRUE, NULL);
            approval_rows(w, NULL);
            question_rows(w, NULL);
        } else { approval_rows(w, NULL); composer_state(w); }
        section_summary(w);
        if (w->connections && g_strcmp0(w->route, METIQ_DESKTOP_ROUTE_connections))
            connections_page_update(w->connections, c, NULL);
    } else if (which == APP_CONNECTIONS && w->connections) connections_page_update(w->connections, c, detail);
    else if (which == APP_CHAT || which == APP_HISTORY) render_chat(w, which == APP_HISTORY, detail);
    else if (which == APP_OUTBOX_COPY) {
        GtkEditable *entry = GTK_EDITABLE(UI(w, "message"));
        g_autofree char *original = g_object_steal_data(G_OBJECT(entry), "outbox-copy-original");
        if (original && !g_strcmp0(original, gtk_editable_get_text(entry))) {
            gtk_editable_set_text(entry, or_empty(detail));
            gtk_widget_grab_focus(UI(w, "message"));
        }
    }
    else if (which == APP_OUTBOX_COMMITTED) {
        GtkEditable *entry = GTK_EDITABLE(UI(w, "message"));
        g_autofree char *draft = g_strdup(gtk_editable_get_text(entry));
        if (!g_strcmp0(g_strstrip(draft), detail)) gtk_editable_set_text(entry, "");
        toast(w, "Message queued");
    }
    else if (which == APP_SESSIONS) { render_sessions(w); render_chat(w, TRUE, NULL); }
    else if (which == APP_APPROVALS) approval_rows(w, detail);
    else if (which == APP_QUESTIONS) question_rows(w, detail);
    else if (which == APP_NOTICE) toast(w, detail);
#ifdef METIQ_SMOKE
    if (c) smoke_changed(w, which);
#endif
}

static void context_changed(DaemonContext *context, AppChange which, const char *detail, gpointer data)
{
    WorkspaceWindow *w = data;
    if (w->desktop->quitting) {
        if (which == APP_STATE) finish_quit(w);
        return;
    }
    if (which == APP_PAIRED) {
        json_t *row = daemon_context_profile(context);
        if (!listed_profile(w, row)) {
            g_ptr_array_add(w->desktop->rows, json_incref(row));
            profile_menu(w);
        }
        if (context == w->context) remember_selection(w, row);
    } else if (context == w->context) change(controller(w), which, detail, w);
    if (context == w->link_context && (which == APP_STATE || which == APP_SESSIONS)) {
        if (which == APP_SESSIONS && detail) w->link_sessions_failed = TRUE;
        resolve_link(w);
    }
}

#ifdef METIQ_HAVE_SIGNER
static gboolean signer_idle(gpointer data)
{
    finish_quit(data);
    return G_SOURCE_REMOVE;
}
#endif

static void quit(WorkspaceWindow *w)
{
    if (w->desktop->quitting) return;
    w->desktop->quitting = TRUE;
    wake_refresh(w);
#ifdef METIQ_HAVE_SIGNER
    app_signer_on_idle(w->window, signer_idle, w);
    app_signer_reset(w->window);
    if (app_signer_busy(w->window) && !w->desktop->held) {
        g_application_hold(G_APPLICATION(w->desktop->app));
        w->desktop->held = TRUE;
    }
#endif
#ifdef METIQ_HAVE_PORTAL
    g_cancellable_cancel(w->desktop->portal_cancel);
#endif
    gtk_widget_set_visible(GTK_WIDGET(w->window), FALSE);
    terminal_workspace_stop(w->terminal);
    daemon_contexts_quit(w->desktop->contexts);
    finish_quit(w);
}

static gboolean close_window(GtkWindow *window, WorkspaceWindow *w)
{
    if (!w->profile && !w->desktop->held) quit(w);
    else {
        w->epoch++;
        if (!w->desktop->held) { g_application_hold(G_APPLICATION(w->desktop->app)); w->desktop->held = TRUE; }
        if (app_os_has_tray(w->desktop->os)) gtk_widget_set_visible(GTK_WIDGET(window), FALSE);
        else gtk_window_minimize(window);
    }
    return TRUE;
}

static void action(GSimpleAction *action, GVariant *target, gpointer data)
{
    Desktop *desktop = data;
    WorkspaceWindow *w = desktop->workspace;
    if (desktop->quitting) return;
    const char *name = g_action_get_name(G_ACTION(action));
    if (!strcmp(name, "wake-talk-state")) { if (w) wake_refresh(w); return; }
    if (!w && !strcmp(name, "notification-route")) { workspace_open(desktop); w = desktop->workspace; }
    if (!w) return;
    if (g_object_get_data(G_OBJECT(w->window), "deleting-device") && strcmp(name, "quit") && strcmp(name, "close")) {
        toast(w, "Wait for the device key deletion to finish");
        return;
    }
    if (!strcmp(name, "os-open")) workspace_open(desktop);
    else if (!strcmp(name, "os-quick-entry")) {
        if (app_os_local(METIQ_DESKTOP_FEATURE_quick_entry)) quick_entry(w);
    } else if (!strcmp(name, "palette")) {
        if (app_os_local(METIQ_DESKTOP_FEATURE_command_palette)) palette_open(w);
    } else if (!strcmp(name, "hotkey-status")) {
        if (gtk_widget_get_visible(GTK_WIDGET(w->window))) toast(w, g_variant_get_string(target, NULL));
    } else if (!strcmp(name, "os-service-status")) {
        if (app_os_local(METIQ_DESKTOP_FEATURE_daemon_service)) {
            workspace_open(desktop);
            navigate(w, METIQ_DESKTOP_ROUTE_connections, TRUE);
        }
    } else if (!strcmp(name, "notification-route")) {
        const char *profile, *section, *key;
        if (!app_os_local(METIQ_DESKTOP_FEATURE_notification_routing) ||
            !app_os_route(target, &profile, &section, &key)) return;
        workspace_open(desktop);
        if (g_strcmp0(profile, app_string(w->profile, "id"))) { navigate(w, METIQ_DESKTOP_ROUTE_overview, TRUE); return; }
        if (!strcmp(section, "inbox") && app_os_can_open(controller(w), METIQ_DESKTOP_FEATURE_approvals_read))
            navigate(w, METIQ_DESKTOP_ROUTE_overview, TRUE);
        else if (!strcmp(section, "session") && app_os_can_open(controller(w), METIQ_DESKTOP_FEATURE_history) &&
                 app_os_can_open(controller(w), METIQ_DESKTOP_FEATURE_sessions)) {
            const json_t *rows = json_object_get(app_controller_sessions(controller(w)), "sessions");
            size_t i; json_t *row;
            json_array_foreach(rows, i, row) {
                if (!g_strcmp0(key, app_string(row, "key"))) { select_session(w, key, NULL); return; }
            }
            navigate(w, METIQ_DESKTOP_ROUTE_overview, TRUE);
        } else navigate(w, METIQ_DESKTOP_ROUTE_overview, TRUE);
    } else if (!strcmp(name, "quit")) quit(w);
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
    else if (!strcmp(name, "disconnect") && controller(w)) {
        w->epoch++;
        terminal_workspace_stop(w->terminal);
        app_controller_disconnect(controller(w));
    }
    else if (!strcmp(name, "reconnect") && listed_profile(w, w->profile)) connect_profile(w, w->profile, NULL, TRUE);
    else if (!strcmp(name, "profile")) {
        const char *id = g_variant_get_string(target, NULL);
        for (guint i = 0; i < w->desktop->rows->len; i++) {
            json_t *row = w->desktop->rows->pdata[i];
            if (!g_strcmp0(id, app_string(row, "id"))) {
                connect_profile(w, row, NULL, FALSE);
                if (controller(w)) app_controller_navigation_only(controller(w), FALSE);
                break;
            }
        }
    } else if (!strcmp(name, "new")) {
        if (app_surface_gate(controller(w), app_surface_feature(METIQ_DESKTOP_FEATURE_agents_read)) == SURFACE_OK) {
            navigate(w, METIQ_DESKTOP_ROUTE_chat, TRUE);
            gtk_expander_set_expanded(GTK_EXPANDER(w->agent_expander), TRUE);
            return;
        }
        g_autofree char *key = g_uuid_string_random();
        select_session(w, key, NULL);
        gtk_widget_grab_focus(UI(w, "message"));
    } else if (!strcmp(name, "send")) {
        GtkEditable *entry = GTK_EDITABLE(UI(w, "message"));
        g_autofree char *text = g_strdup(gtk_editable_get_text(entry));
        gboolean durable = app_controller_durable_target(controller(w));
        app_controller_send(controller(w), g_strstrip(text), w->session_agent);
        if (!durable) gtk_editable_set_text(entry, "");
    } else if (!strcmp(name, "steer")) steer_run(w);
    else if (!strcmp(name, "attach")) attach_and_send(w);
    else if (!strcmp(name, "chat-controls")) chat_controls(w);
    else if (!strcmp(name, "stop")) app_controller_abort(controller(w));
    else if (!strcmp(name, "refresh-outbox")) app_controller_refresh_outbox(controller(w));
    else if (!strcmp(name, "diagnostics")) navigate(w, METIQ_DESKTOP_ROUTE_diagnostics, TRUE);
    else if (!strcmp(name, "preferences")) settings(w);
    else if (!strcmp(name, "about")) {
        AdwDialog *dialog = adw_about_dialog_new();
        adw_about_dialog_set_application_name(ADW_ABOUT_DIALOG(dialog), "Metiq");
        adw_about_dialog_set_application_icon(ADW_ABOUT_DIALOG(dialog), METIQ_APP_ID);
        adw_dialog_present(dialog, GTK_WIDGET(w->window));
    }
}

static void send_enter(GtkEntry *entry G_GNUC_UNUSED, WorkspaceWindow *w)
{
    g_action_group_activate_action(G_ACTION_GROUP(w->desktop->app), "send", NULL);
}

static void message_changed(GtkEditable *entry G_GNUC_UNUSED, WorkspaceWindow *w) { composer_state(w); }

static void scroll_position(GtkAdjustment *a, WorkspaceWindow *w)
{
    w->follow_chat = gtk_adjustment_get_upper(a) - gtk_adjustment_get_page_size(a) -
                      gtk_adjustment_get_value(a) < 24;
}

static void scroll_extent(GtkAdjustment *a, WorkspaceWindow *w)
{
    if (w->follow_chat)
        gtk_adjustment_set_value(a, gtk_adjustment_get_upper(a) - gtk_adjustment_get_page_size(a));
}

#ifndef METIQ_SMOKE
static void load_profiles(WorkspaceWindow *w)
{
    g_autofree char *dir = g_build_filename(g_get_user_config_dir(), "metiq-desktop", "profiles", NULL);
    g_autoptr(GError) error = NULL;
    w->desktop->store = metiq_profile_store_new_directory(dir, &error);
    if (!w->desktop->store) { toast(w, "Could not open the daemon profile store"); return; }
    w->desktop->selected_path = g_build_filename(dir, "selected", NULL);
    g_autoptr(GFile) selected = g_file_new_for_path(w->desktop->selected_path);
    g_autoptr(GFileInputStream) saved = g_file_read(selected, NULL, NULL);
    if (saved) {
        char id[37] = {0};
        gsize n = 0;
        if (g_input_stream_read_all(G_INPUT_STREAM(saved), id, sizeof id, &n, NULL, NULL) &&
            n == sizeof id - 1 && g_uuid_string_is_valid(id))
            w->desktop->selected_id = g_strdup(id);
    }
    g_autoptr(json_t) profiles = metiq_profile_store_list(w->desktop->store, &error);
    if (!profiles) { toast(w, "Could not load daemon profiles. Existing files were not changed"); return; }
    size_t i;
    json_t *row;
    json_array_foreach(profiles, i, row) g_ptr_array_add(w->desktop->rows, json_incref(row));
}

#endif

#ifndef METIQ_SMOKE
static void restore_without_tray(gpointer data)
{
    Desktop *desktop = data;
    if (desktop->workspace && !desktop->quitting) workspace_open(desktop);
}

#endif

void workspace_open(Desktop *desktop)
{
    if (desktop->quitting) return;
    GApplication *app = G_APPLICATION(desktop->app);
    WorkspaceWindow *w = desktop->workspace;
    if (w) {
        if (!w->desktop->launch_hidden || !app_os_has_tray(desktop->os)) {
            navigate(w, w->route, FALSE);
            gtk_window_present(w->window);
        }
        return;
    }
    w = desktop->workspace = g_new0(WorkspaceWindow, 1);
#ifndef METIQ_SMOKE
    if (!(g_application_get_flags(app) & G_APPLICATION_NON_UNIQUE))
        desktop->os = app_os_new(app, restore_without_tray, desktop);
    if (!(g_application_get_flags(app) & G_APPLICATION_NON_UNIQUE) && app_os_local(METIQ_DESKTOP_FEATURE_quick_entry))
        desktop->shortcut = global_shortcut_new(app, NULL);
    if (desktop->shortcut) desktop->talk_shortcut = global_talk_shortcut_new(app, NULL, talk_global_ptt, app);
#endif
    w->desktop = desktop;
    w->ui = gtk_builder_new_from_resource("/org/metiq/Desktop/window.ui");
    g_signal_connect(UI(w, "pending_edits_banner"), "button-clicked", G_CALLBACK(review_pending), w);
    w->window = GTK_WINDOW(UI(w, "window"));
    g_object_set_data(G_OBJECT(w->window), "metiq-workspace", w);
    gtk_window_set_application(w->window, GTK_APPLICATION(app));
    g_signal_connect(w->window, "close-request", G_CALLBACK(close_window), w);
    g_signal_connect(w->window, "realize", G_CALLBACK(wake_realized), w);
    g_signal_connect(w->window, "map", G_CALLBACK(wake_visibility), w);
    g_signal_connect(w->window, "unmap", G_CALLBACK(wake_visibility), w);
    w->wake = wake_capture_new(wake_state, wake_activate, w);
#ifndef METIQ_SMOKE
    if (!(g_application_get_flags(app) & G_APPLICATION_NON_UNIQUE)) {
        g_autofree char *path = g_build_filename(g_get_user_config_dir(), "metiq", "desktop-wake-word", NULL);
        g_autofree char *value = NULL;
        w->wake_enabled = g_file_get_contents(path, &value, NULL, NULL) && !g_strcmp0(value, "1");
        if (w->wake_enabled) wake_capture_enable(w->wake, TRUE);
    }
#endif
    w->desktop->rows = g_ptr_array_new_with_free_func((GDestroyNotify)json_decref);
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
    g_signal_connect(UI(w, "talk_button"), "clicked", G_CALLBACK(open_talk), w);
    w->timeline = gtk_string_list_new(NULL);
    GtkListView *timeline = GTK_LIST_VIEW(UI(w, "chat_timeline"));
    g_autoptr(GtkNoSelection) timeline_selection = gtk_no_selection_new(G_LIST_MODEL(g_object_ref(w->timeline)));
    g_autoptr(GtkListItemFactory) timeline_factory = gtk_signal_list_item_factory_new();
    g_signal_connect(timeline_factory, "setup", G_CALLBACK(timeline_setup), w);
    g_signal_connect(timeline_factory, "bind", G_CALLBACK(timeline_bind), w);
    gtk_list_view_set_factory(timeline, timeline_factory);
    gtk_list_view_set_model(timeline, GTK_SELECTION_MODEL(timeline_selection));
    accessible(GTK_WIDGET(timeline), "Session History");
    g_signal_connect(scroll, "value-changed", G_CALLBACK(scroll_position), w);
    g_signal_connect(scroll, "changed", G_CALLBACK(scroll_extent), w);
    accessible(UI(w, "message"), "Message");
    accessible(UI(w, "profiles"), "Daemon Profiles");
    accessible(UI(w, "menu"), "Main Menu");
    accessible(UI(w, "stop"), "Stop Reply");
    accessible(UI(w, "sessions"), "Sessions");

    g_autoptr(GMenu) menu = g_menu_new();
    g_menu_append(menu, "New Chat", "app.new");
    g_menu_append(menu, "Quick Entry…", "app.os-quick-entry");
    g_menu_append(menu, "Command Palette…", "app.palette");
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
    g_menu_append(end, "Quit", "app.quit");
    g_menu_append_section(menu, NULL, G_MENU_MODEL(end));
    gtk_menu_button_set_menu_model(GTK_MENU_BUTTON(UI(w, "menu")), G_MENU_MODEL(menu));

#ifdef METIQ_SMOKE
    desktop->vault = smoke_vault();
#endif
    if (desktop->vault) desktop->store = metiq_profile_store_new_memory();
#ifndef METIQ_SMOKE
    else {
        desktop->vault = metiq_vault_new_secret_service();
        load_profiles(w);
    }
#endif
    desktop->contexts = daemon_contexts_new(desktop->vault, g_network_monitor_get_default(), context_changed, w);
    make_sections(w);
    profile_menu(w);
    set_action(w, "pair", FALSE);
    change(NULL, APP_STATE, NULL, w);
    for (guint i = 0; i < w->desktop->rows->len; i++) {
        json_t *row = w->desktop->rows->pdata[i];
        if (!desktop->launch_link && !g_strcmp0(w->desktop->selected_id, app_string(row, "id"))) {
            connect_profile(w, row, NULL, FALSE);
            break;
        }
    }
    if (!w->desktop->launch_hidden || !app_os_has_tray(desktop->os)) gtk_window_present(w->window);
    else if (w->profile) {
        if (!w->desktop->held) { g_application_hold(app); w->desktop->held = TRUE; }
    } else quit(w);
#ifdef METIQ_SMOKE
    smoke_start(w);
#endif
}


void workspace_free(WorkspaceWindow *w)
{
    if (!w) return;
    terminal_workspace_stop(w->terminal);
    g_signal_handlers_disconnect_by_func(w->window, G_CALLBACK(wake_visibility), w);
    g_clear_pointer(&w->wake, wake_capture_free);
    g_object_set_data(G_OBJECT(w->window), "metiq-workspace", NULL);
    gtk_window_destroy(w->window);
    g_clear_object(&w->ui);
    g_clear_object(&w->selection);
    g_clear_object(&w->sessions);
    g_clear_object(&w->timeline);
    g_free(w->session);
    g_free(w->session_agent);
    desktop_link_free(w->link);
    g_free(w->steer_key); g_free(w->steer_run); g_free(w->steer_text);
    g_free(w);
}

#define ACTION(n, p) {.name = n, .activate = action, .parameter_type = p}
void workspace_install_actions(Desktop *desktop)
{
    AdwApplication *app = desktop->app;
    const GActionEntry actions[] = {
        ACTION("wake-talk-state", NULL), ACTION("palette", NULL), ACTION("hotkey-status", "s"),
        ACTION("os-open", NULL), ACTION("os-quick-entry", NULL), ACTION("os-service-status", NULL),
        ACTION("notification-route", "(sss)"), ACTION("add", NULL), ACTION("pair", NULL), ACTION("profile", "s"), ACTION("reconnect", NULL),
        ACTION("disconnect", NULL), ACTION("new", NULL), ACTION("send", NULL), ACTION("steer", NULL), ACTION("attach", NULL), ACTION("chat-controls", NULL), ACTION("stop", NULL), ACTION("close", NULL),
        ACTION("quit", NULL), ACTION("about", NULL), ACTION("diagnostics", NULL), ACTION("preferences", NULL),
        ACTION("device-key", NULL), ACTION("refresh-outbox", NULL),
#ifdef METIQ_HAVE_SIGNER
        ACTION("nostr-signer", NULL),
#endif
    };
    g_action_map_add_action_entries(G_ACTION_MAP(app), actions, G_N_ELEMENTS(actions), desktop);
    gtk_application_set_accels_for_action(GTK_APPLICATION(app), "app.os-quick-entry", (const char *[]){"<Primary><Shift>j", NULL});
    gtk_application_set_accels_for_action(GTK_APPLICATION(app), "app.palette", (const char *[]){"<Primary>k", NULL});
    gtk_application_set_accels_for_action(GTK_APPLICATION(app), "app.new", (const char *[]){"<Primary>n", NULL});
    gtk_application_set_accels_for_action(GTK_APPLICATION(app), "app.preferences", (const char *[]){"<Primary>comma", NULL});
    gtk_application_set_accels_for_action(GTK_APPLICATION(app), "app.close", (const char *[]){"<Primary>w", NULL});
    gtk_application_set_accels_for_action(GTK_APPLICATION(app), "app.quit", (const char *[]){"<Primary>q", NULL});
}
#ifdef METIQ_SMOKE
#include "../../tests/smoke.h"
#endif
