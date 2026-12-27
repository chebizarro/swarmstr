#include "desktop-outbox.h"
#include "desktop-pending-edits.h"
#include "desktop-storage-lifecycle.h"
#include "desktop-snapshots.h"
#include <sqlite3.h>
#include "controller.h"
#include "desktop-features.generated.h"

typedef enum { SESSIONS, HISTORY, APPROVALS, QUESTIONS, STATUS, CHANNELS, MEMBERSHIPS, SENDERS, DEVICES, NODES, N_READS, SEND = N_READS, ABORT,
               DECIDE, ANSWER, ISSUE, CONNECTION_ACTION } Operation;

static const char * const methods[] = {
    METIQ_DESKTOP_METHOD_sessions_list, METIQ_DESKTOP_METHOD_chat_history,
    METIQ_DESKTOP_METHOD_exec_approval_list, METIQ_DESKTOP_METHOD_question_list,
    METIQ_DESKTOP_METHOD_diagnostics_capabilities,
    METIQ_DESKTOP_METHOD_channels_status, METIQ_DESKTOP_METHOD_channels_list,
    METIQ_DESKTOP_METHOD_channels_pairing_list, METIQ_DESKTOP_METHOD_device_pair_list,
    METIQ_DESKTOP_METHOD_node_pair_list, METIQ_DESKTOP_METHOD_agent,
    METIQ_DESKTOP_METHOD_chat_abort, METIQ_DESKTOP_METHOD_exec_approval_resolve,
    METIQ_DESKTOP_METHOD_question_resolve, METIQ_DESKTOP_METHOD_device_pair_code
};
static const AppChange changes[] = {APP_SESSIONS, APP_HISTORY, APP_APPROVALS, APP_QUESTIONS, APP_STATUS, APP_CONNECTIONS, APP_CONNECTIONS, APP_CONNECTIONS, APP_CONNECTIONS, APP_CONNECTIONS};
static const char * const events[] = {
    "chat", "sessions.changed",
    "exec.approval.requested", "exec.approval.resolved", "question.requested", "question.resolved",
    "channels.status.changed", "channel.pairing.requested", "channel.pairing.resolved",
    "device.pair.changed", "node.pair.requested", "node.pair.resolved", NULL
};
static const char * const surface_event_features[] = {
    METIQ_DESKTOP_FEATURE_routine_read, METIQ_DESKTOP_FEATURE_daemon_health, METIQ_DESKTOP_FEATURE_typed_settings_read,
    METIQ_DESKTOP_FEATURE_tool_activity, METIQ_DESKTOP_FEATURE_reasoning,
    METIQ_DESKTOP_FEATURE_plugin_approvals, METIQ_DESKTOP_FEATURE_operator_input,
    METIQ_DESKTOP_FEATURE_mcp_app_read, METIQ_DESKTOP_FEATURE_task_read, METIQ_DESKTOP_FEATURE_plan_read,
    METIQ_DESKTOP_FEATURE_board_read, METIQ_DESKTOP_FEATURE_task_suggestions, METIQ_DESKTOP_FEATURE_subagent_read,
    METIQ_DESKTOP_FEATURE_canvas_read, METIQ_DESKTOP_FEATURE_canvas_delete_refresh, NULL
};
static const char * const scopes[] = {"operator.read", "operator.write", "operator.approvals", "operator.questions", NULL};
static const char * const issuer_scopes[] = {"operator.read", "operator.write", "operator.approvals",
                                             "operator.questions", "operator.admin", NULL};

typedef struct {
    json_t *value;
    gboolean pending, dirty, refetch;
} Read;
struct AppController {
    MetiqVault *vault;
    MetiqClient *client;
    MetiqSubscription *subscription;
    GCancellable *connection, *selection;
    AppChanged changed;
    const json_t *memory_sync_event;
    gpointer user;
    AppCall fake_call;
    gpointer fake;
    AppFence fence;
    AppState state;
    char *state_detail;
    guint pending;
    GTask *device_delete;
    gboolean deleting;
    gboolean administrator, quitting, pairing, issuing, submitting, aborting, draining;
    gboolean deciding[2], routine_running;
    gboolean navigation_only;
    gboolean outbox_running, outbox_dirty, outbox_reconcile, sessions_reconciled;
    gboolean restart_pending;
    AppRestartBarrier restart_barrier;
    AppFence restart_fence;
    SurfaceReply restart_reply;
    gpointer restart_data;
    gboolean storage_choice_pending, storage_choice;
    GPtrArray *outbox_rows;
    json_t *profile, *hello, *messages, *saved_sessions, *mcp_apps, *pending_rows;
    gboolean pending_rows_online, pending_review_prompted;
    guint64 offline_edit_epoch;
    DesktopHistory history;
    GQueue cache_jobs;
    gboolean cache_running, restoring_history, sessions_saved, history_saved;
    MetiqProfileStore *pairing_store; /* borrowed until the fenced pairing completes */
    Read reads[N_READS];
    char *session, *run_status, *accepted, *offline_device, *offline_session;
    json_t *tools;
    char *reasoning, *reasoning_run, *reasoning_turn;
    gboolean reasoning_truncated, daemon_busy;
    GQueue terminal_runs;
    MetiqChatPreview preview;
};
typedef struct {
    AppController *app;
    AppFence fence;
    Operation op;
    gboolean reopen, memory_subscription;
    json_t *bootstrap, *request;
    AppReply callback;
    gpointer callback_data;
    Operation refresh;
} Ticket;

static void read_model(AppController *, Operation);
static void start_outbox(AppController *, const char *, const char *, gboolean, gboolean);
static void open_client(AppController *, const json_t *);
static void subscribed(GObject *, GAsyncResult *, gpointer);
static gboolean make_client(AppController *, gboolean);
static void load_views(AppController *);
static void restore_history(AppController *);
static void save_projection(AppController *, Operation, json_t *);
static void restore_then_open(AppController *);
static void run_storage(AppController *);
static void queue_storage(AppController *, GTask *, GTaskThreadFunc);
static void delete_when_drained(AppController *);

static void change(AppController *c, AppChange which, const char *detail)
{
    if (!c->quitting || which == APP_STATE)
        c->changed(c, which, detail, c->user);
}

static void state(AppController *c, AppState value, const char *detail)
{
    c->state = value;
    g_free(c->state_detail);
    c->state_detail = g_strdup(detail);
    change(c, APP_STATE, c->state_detail);
}

static void finished(AppController *c)
{
    if (c->quitting && !c->pending && c->state != APP_STOPPED)
        state(c, APP_STOPPED, NULL);
}

static Ticket *ticket(AppController *c, Operation op)
{
    Ticket *t = g_new(Ticket, 1);
    *t = (Ticket){.app = c, .fence = c->fence, .op = op};
    c->pending++;
    return t;
}

static void done(Ticket *t)
{
    AppController *c = t->app;
    if (t->callback) t->callback(NULL, NULL, t->callback_data);
    json_decref(t->bootstrap);
    json_decref(t->request);
    g_free(t);
    c->pending--;
    delete_when_drained(c);
    finished(c);
}

static gboolean current(AppController *c, AppFence f, gboolean selection)
{
    return !c->quitting && f.owner == c->fence.owner &&
           f.generation == c->fence.generation &&
           (!selection || f.selection == c->fence.selection);
}

static gboolean selected_op(Operation op)
{
    return op != SESSIONS && op != ISSUE && op != CONNECTION_ACTION && !(op >= CHANNELS && op <= NODES);
}

static void clear_reasoning(AppController *c)
{
    g_clear_pointer(&c->reasoning, g_free);
    g_clear_pointer(&c->reasoning_run, g_free);
    g_clear_pointer(&c->reasoning_turn, g_free);
    c->reasoning_truncated = FALSE;
}

static void clear_selection(AppController *c)
{
    c->fence.selection++;
    if (c->selection) g_cancellable_cancel(c->selection);
    g_clear_object(&c->selection);
    c->selection = g_cancellable_new();
    g_clear_pointer(&c->reads[HISTORY].value, json_decref);
    c->reads[HISTORY] = (Read){0};
    g_clear_pointer(&c->messages, json_decref);
    desktop_history_clear(&c->history);
    c->history_saved = c->restoring_history = FALSE;
    g_clear_pointer(&c->tools, json_decref);
    clear_reasoning(c);
    g_clear_pointer(&c->run_status, g_free);
    g_clear_pointer(&c->accepted, g_free);
    g_queue_clear_full(&c->terminal_runs, g_free);
    c->daemon_busy = FALSE;
    metiq_chat_preview_clear(&c->preview);
    c->submitting = c->aborting = FALSE;
}

static void reset_wire(AppController *c, gboolean preserve_interrupted)
{
    gboolean interrupted = app_controller_busy(c);
    c->fence.owner++;
    c->fence.generation = 0;
    c->pending_rows_online = c->pending_review_prompted = FALSE;
    c->routine_running = FALSE;
    c->restart_barrier.paused = c->restart_barrier.confirmed = FALSE;
    c->sessions_reconciled = c->sessions_saved = FALSE;
    g_clear_pointer(&c->saved_sessions, json_decref);
    g_clear_pointer(&c->outbox_rows, g_ptr_array_unref);
    if (!preserve_interrupted) {
        c->offline_edit_epoch++;
        g_clear_pointer(&c->offline_device, g_free);
        g_clear_pointer(&c->offline_session, g_free);
    }
    clear_selection(c);
    if (preserve_interrupted && interrupted) c->run_status = g_strdup("Reply interrupted; checking history");
    if (c->connection) g_cancellable_cancel(c->connection);
    g_clear_object(&c->connection);
    c->connection = g_cancellable_new();
    if (c->subscription) g_signal_handlers_disconnect_by_data(c->subscription, c);
    g_clear_object(&c->subscription);
    g_clear_pointer(&c->hello, json_decref);
    g_clear_pointer(&c->mcp_apps, json_decref);
    for (guint i = 0; i < N_READS; i++) {
        g_clear_pointer(&c->reads[i].value, json_decref);
        c->reads[i] = (Read){0};
    }
    c->deciding[0] = c->deciding[1] = FALSE;
}

static void drained(GObject *source, GAsyncResult *res, gpointer data)
{
    Ticket *t = data;
    AppController *c = t->app;
    g_autoptr(GError) error = NULL;
    gboolean ok = metiq_client_close_finish(METIQ_CLIENT(source), res, &error);
    if (t->reopen && current(c, t->fence, FALSE)) {
        if (!ok) state(c, APP_FAILED, "Could not close the pairing connection");
        else if (make_client(c, FALSE)) open_client(c, t->bootstrap);
    }
    done(t);
}

static void retire_client(AppController *c, gboolean reopen, json_t *bootstrap)
{
    if (!c->client) return;
    g_autoptr(MetiqClient) old = g_steal_pointer(&c->client);
    g_signal_handlers_disconnect_by_data(old, c);
    Ticket *t = ticket(c, 0);
    t->reopen = reopen;
    t->bootstrap = json_incref(bootstrap);
    metiq_client_close_async(old, drained, t);
}

static void drop_client(AppController *c) { retire_client(c, FALSE, NULL); }

AppController *app_controller_new(MetiqVault *vault, AppChanged cb, gpointer user)
{
    AppController *c = g_new0(AppController, 1);
    c->vault = vault ? metiq_vault_ref(vault) : NULL;
    c->changed = cb;
    c->user = user;
    reset_wire(c, FALSE);
    return c;
}

AppController *app_controller_new_fake(AppCall call, gpointer fake, AppChanged cb, gpointer user)
{
    AppController *c = app_controller_new(NULL, cb, user);
    c->fake_call = call;
    c->fake = fake;
    return c;
}

void app_controller_quit(AppController *c)
{
    if (c->quitting) return;
    c->quitting = TRUE;
    reset_wire(c, FALSE);
    /* No node runtime in 7.1. Operator runs and pending decisions are daemon-owned. */
    drop_client(c);
    finished(c);
}

void app_controller_free(AppController *c)
{
    if (!c) return;
    g_assert(c->quitting && !c->pending);
    g_clear_object(&c->selection);
    g_clear_object(&c->connection);
    g_clear_pointer(&c->pending_rows, json_decref);
    g_clear_pointer(&c->profile, json_decref);
    g_clear_pointer(&c->vault, metiq_vault_unref);
    g_free(c->session);
    g_free(c->offline_device);
    g_free(c->offline_session);
    g_free(c->state_detail);
    g_free(c);
}

static gboolean hello_allows(const json_t *hello, const char *method)
{
    const json_t *features = json_object_get(hello, "features");
    const json_t *auth = json_object_get(hello, "auth");
    const json_t *grants = json_object_get(auth, "scopes");
    if (g_strcmp0(app_string(auth, "role"), "operator") ||
        !app_contains(json_object_get(features, "methods"), method)) return FALSE;
    size_t i;
    json_t *d;
    json_array_foreach(json_object_get(features, "methodDescriptors"), i, d) {
        const char *scope = app_string(d, "scope");
        if (!scope || g_strcmp0(app_string(d, "name"), method)) continue;
        return !strcmp(scope, "dynamic") || app_contains(grants, scope) || app_contains(grants, "operator.admin") ||
               (!strcmp(scope, "operator.read") && app_contains(grants, "operator.write"));
    }
    return FALSE;
}

gboolean app_controller_allows(AppController *c, const char *method)
{
    return c && hello_allows(c->hello, method);
}

gboolean app_outbox_supported(gboolean enabled, gboolean submit, gboolean status)
{
    return enabled && submit && status;
}

gboolean app_controller_offline_storage(AppController *c)
{
    return c && metiq_storage_enabled(c->profile);
}

gboolean app_controller_uses_outbox(AppController *c)
{
    return c && app_outbox_supported(app_controller_offline_storage(c),
        app_controller_allows(c, "chat.submit"), app_controller_allows(c, "chat.submitStatus"));
}

gboolean app_controller_durable_target(AppController *c)
{
    return c && c->session && ((app_controller_uses_outbox(c) &&
        !g_strcmp0(app_string(c->reads[HISTORY].value, "cachePolicy"), "allowed")) ||
        ((c->state == APP_RECONNECTING || c->state == APP_LOADING) && app_controller_offline_storage(c) &&
        c->offline_device && !g_strcmp0(c->session, c->offline_session)));
}

gboolean app_controller_can_queue(AppController *c)
{
    return app_controller_durable_target(c) && !c->outbox_running &&
        (c->state == APP_RECONNECTING || c->state == APP_LOADING || (c->client && metiq_client_paired_device_id(c->client) && c->sessions_reconciled));
}

void app_controller_pair_storage_choice(AppController *c, gboolean enabled)
{
    if (!c) return;
    c->storage_choice_pending = TRUE;
    c->storage_choice = enabled;
}

typedef struct {
    AppController *controller;
    AppFence fence;
    json_t *profile;
    GMainContext *main;
    char *device, *session, *text, *agent, *row_id, *draft;
    MetiqOutboxAction action;
    GPtrArray *rows;
    gboolean applied;
    gboolean reconcile, purge, committed, authenticated;
} OutboxJob;

typedef struct {
    OutboxJob *job;
    const char *method;
    json_t *params, *reply;
    gboolean done, not_written, edit;
    GMutex mutex;
    GCond ready;
} OutboxRPC;

static void outbox_job_free(gpointer data)
{
    OutboxJob *job = data;
    g_main_context_unref(job->main);
    json_decref(job->profile);
    g_free(job->device);
    g_free(job->session);
    g_free(job->text);
    g_free(job->agent);
    g_free(job->row_id);
    g_free(job->draft);
    g_clear_pointer(&job->rows, g_ptr_array_unref);
    g_free(job);
}

static void outbox_rpc_settle(OutboxRPC *rpc, json_t *reply, gboolean not_written)
{
    g_mutex_lock(&rpc->mutex);
    rpc->reply = reply;
    rpc->not_written = not_written;
    rpc->done = TRUE;
    g_cond_signal(&rpc->ready);
    g_mutex_unlock(&rpc->mutex);
}

static void outbox_rpc_result(GObject *source, GAsyncResult *res, gpointer data)
{
    OutboxRPC *rpc = data;
    g_autoptr(GError) error = NULL;
    g_autoptr(json_t) envelope = metiq_client_call_finish(METIQ_CLIENT(source), res, &error);
    json_t *reply = error ? NULL : (rpc->edit || g_str_has_prefix(rpc->method, "chat.submit")) ? envelope :
        json_is_true(json_object_get(envelope, "ok")) ?
        json_object_get(envelope, "payload") : NULL;
    outbox_rpc_settle(rpc, json_incref(reply), FALSE);
}

static gboolean outbox_rpc_main(gpointer data)
{
    OutboxRPC *rpc = data;
    AppController *c = rpc->job->controller;
    const char *feature = !strcmp(rpc->method, "tasks.update") ? METIQ_DESKTOP_FEATURE_task_edit :
        !strcmp(rpc->method, "tasks.get") ? METIQ_DESKTOP_FEATURE_task_read :
        !strcmp(rpc->method, "config.desktopPatch") ? METIQ_DESKTOP_FEATURE_typed_settings_edit :
        METIQ_DESKTOP_FEATURE_typed_settings_read;
    if (!current(c, rpc->job->fence, FALSE) || !c->client || c->state != APP_READY ||
        (rpc->edit ? !app_controller_offline_storage(c) || !app_controller_allows(c, rpc->method) ||
            app_surface_gate(c, app_surface_feature(feature)) != SURFACE_OK :
            !app_controller_uses_outbox(c)) || c->restart_barrier.paused) {
        outbox_rpc_settle(rpc, NULL, TRUE);
        return G_SOURCE_REMOVE;
    }
    metiq_client_call_async(c->client, rpc->job->fence.generation, rpc->method, rpc->params,
        c->connection, outbox_rpc_result, rpc);
    return G_SOURCE_REMOVE;
}

static json_t *storage_rpc(OutboxJob *job, const char *method, json_t *params, gboolean *not_written, gboolean edit)
{
    OutboxRPC rpc = {.job = job, .method = method, .params = params, .edit = edit};
    g_mutex_init(&rpc.mutex);
    g_cond_init(&rpc.ready);
    GSource *source = g_idle_source_new();
    g_source_set_callback(source, outbox_rpc_main, &rpc, NULL);
    g_source_attach(source, job->main);
    g_source_unref(source);
    g_mutex_lock(&rpc.mutex);
    while (!rpc.done) g_cond_wait(&rpc.ready, &rpc.mutex);
    g_mutex_unlock(&rpc.mutex);
    g_cond_clear(&rpc.ready);
    g_mutex_clear(&rpc.mutex);
    *not_written = rpc.not_written;
    return rpc.reply;
}

static json_t *outbox_rpc(const char *method, json_t *params, gboolean *not_written, gpointer data)
{
    return storage_rpc(data, method, params, not_written, FALSE);
}

static json_t *task_edit_rpc(const char *method, const json_t *params, gpointer data)
{
    gboolean not_written = FALSE;
    return storage_rpc(data, method, (json_t *)params, &not_written, TRUE);
}

typedef struct {
    OutboxJob *binding;
    json_t *args, *result, *rows;
    SurfaceReply reply;
    gpointer user;
    AppEditAction action;
    gboolean online, restart_pending, config_applied, task_applied;
    guint64 offline_epoch;
} TaskEditJob;

static void task_edit_free(gpointer data)
{
    TaskEditJob *job = data;
    outbox_job_free(job->binding);
    json_decref(job->args);
    json_decref(job->result);
    json_decref(job->rows);
    g_free(job);
}

static void task_edit_worker(GTask *task, gpointer source G_GNUC_UNUSED, gpointer data, GCancellable *cancel G_GNUC_UNUSED)
{
    TaskEditJob *job = data;
    OutboxJob *owner = job->binding;
    MetiqDesktopStore *store = NULL;
    if (!owner->device) owner->device = metiq_storage_saved_device(owner->profile);
    int rc = metiq_storage_open(owner->profile, owner->device, job->online, NULL, &store);
    MetiqCacheBinding binding = {app_string(owner->profile, "id"), app_string(owner->profile, "credential_ref"),
        owner->device, "operator"};
    gint64 now = g_get_real_time() / 1000;
    json_t *args = job->args;
    if (rc) goto done;
    switch (job->action) {
    case EDIT_STAGE: {
        g_autoptr(MetiqPendingEdit) saved = NULL;
        rc = metiq_pending_edit_save(store, &binding, app_string(args, "task_id"), json_object_get(args, "base"),
            json_object_get(args, "originals"), json_object_get(args, "changes"), json_object_get(args, "schema"), now, &saved);
        if (!rc) job->result = json_pack("{s:b}", "pending", TRUE);
        break;
    }
    case EDIT_SNAPSHOT_READ: case EDIT_SNAPSHOT_SAVE: {
        json_int_t kind = json_integer_value(json_object_get(args, "kind"));
        if (kind < METIQ_CACHE_TASKS || kind > METIQ_CACHE_AGENTS) { rc = SQLITE_MISMATCH; break; }
        if (job->action == EDIT_SNAPSHOT_SAVE)
            rc = metiq_desktop_store_edit_snapshot(store, &binding, kind, now, json_object_get(args, "projection"), NULL);
        else
            rc = metiq_desktop_store_edit_snapshot(store, &binding, kind, now, NULL, &job->result);
        break;
    }
    case EDIT_REVISE: {
        json_t *row = json_object_get(args, "row");
        MetiqPendingEdit reviewed = {(char *)app_string(row, "id"), (char *)app_string(row, "task_id"),
            (char *)app_string(row, "state"), NULL, json_object_get(row, "body")};
        rc = metiq_pending_edit_revise(store, &binding, &reviewed, json_object_get(args, "keep"),
            json_object_get(args, "base"), json_object_get(args, "current"), now);
        break;
    }
    case EDIT_APPLY: {
        size_t i; json_t *row;
        json_array_foreach(args, i, row) {
            MetiqPendingEdit reviewed = {(char *)app_string(row, "id"), (char *)app_string(row, "task_id"),
                (char *)app_string(row, "state"), NULL, json_object_get(row, "body")};
            MetiqPendingEditState outcome;
            gboolean restart = FALSE;
            rc = metiq_pending_edit_submit(store, &binding, &reviewed, now, task_edit_rpc, owner, &outcome, &restart);
            if (rc) break;
            job->restart_pending |= restart;
            if (outcome == METIQ_EDIT_APPLIED) {
                if (reviewed.task_id) job->task_applied = TRUE; else job->config_applied = TRUE;
            }
        }
        break;
    }
    case EDIT_REVIEW: break;
    }
    if (job->action <= EDIT_REVISE) {
        int review = metiq_pending_edit_review(store, &binding, now, job->online ? task_edit_rpc : NULL, owner, &job->rows);
        if (!rc) rc = review;
    }
 done:
    metiq_desktop_store_close(&store);
    g_task_return_int(task, rc);
}

static void task_edit_done(GObject *source G_GNUC_UNUSED, GAsyncResult *result, gpointer data)
{
    AppController *c = data;
    TaskEditJob *job = g_task_get_task_data(G_TASK(result));
    int rc = g_task_propagate_int(G_TASK(result), NULL);
    // Dial attempts advance the wire generation while a cached editor is open.
    // Offline jobs belong to the surviving profile/device, not to the dial.
    gboolean active = app_controller_offline_storage(c) && (job->online ?
        current(c, job->binding->fence, FALSE) && c->state == APP_READY :
        !c->quitting && c->state != APP_READY && job->offline_epoch == c->offline_edit_epoch &&
        !g_strcmp0(job->binding->device, c->offline_device));
    SurfaceStatus status = !active ? SURFACE_STALE : rc ? SURFACE_FAILED : SURFACE_OK;
    c->cache_running = FALSE;
    if (active && job->rows) {
        if (job->online && !c->offline_device) c->offline_device = g_strdup(job->binding->device);
        g_clear_pointer(&c->pending_rows, json_decref);
        c->pending_rows = g_steal_pointer(&job->rows);
        c->pending_rows_online = job->online;
        change(c, APP_PENDING_EDITS, NULL);
    }
    if (active && job->restart_pending) app_controller_mark_restart_pending(c);
    if (active && job->config_applied) change(c, APP_CONFIG_CHANGED, NULL);
    if (active && job->task_applied) change(c, APP_TASKS_CHANGED, NULL);
    if (job->reply) job->reply(status, job->result, job->user);
    else if (active && rc && (job->action == EDIT_APPLY || job->action == EDIT_REVISE))
        change(c, APP_NOTICE, "Pending edit operation could not be confirmed");
    c->pending--;
    run_storage(c);
    delete_when_drained(c);
    finished(c);
}

void app_controller_save_task(AppController *c, json_t *task, json_t *changes, SurfaceReply reply, gpointer user)
{
    const MetiqDesktopFeatureRule *feature = app_surface_feature(METIQ_DESKTOP_FEATURE_task_edit);
    SurfaceStatus gate = app_surface_gate(c, feature);
    const char *id = app_string(task, "task_id");
    json_t *revision = json_object_get(task, "revision");
    if ((!app_controller_offline_editor(c) && (gate != SURFACE_OK || c->state != APP_READY)) || !id || !json_is_integer(revision)) {
        reply(gate == SURFACE_OK ? SURFACE_UNAVAILABLE : gate, NULL, user);
        return;
    }
    if (!app_controller_offline_storage(c)) {
        g_autoptr(json_t) params = json_pack("{s:s,s:O,s:O}", "task_id", id, "expected_revision", revision, "changes", changes);
        app_surface_call(c, feature, METIQ_DESKTOP_METHOD_tasks_update, params, reply, user);
        return;
    }
    g_autoptr(json_t) args = json_pack("{s:s,s:O,s:O,s:O}", "task_id", id, "base", revision, "originals", task, "changes", changes);
    app_controller_edit(c, EDIT_STAGE, args, reply, user);
}

const json_t *app_controller_pending_rows(AppController *c)
{
    return app_controller_offline_storage(c) && (c->state != APP_READY || c->pending_rows_online) ? c->pending_rows : NULL;
}

gboolean app_controller_claim_pending_review(AppController *c)
{
    if (c->state != APP_READY || c->pending_review_prompted || !json_array_size(app_controller_pending_rows(c)))
        return FALSE;
    c->pending_review_prompted = TRUE;
    return TRUE;
}

gboolean app_controller_offline_editor(AppController *c)
{
    return c && c->state != APP_READY && c->offline_device && app_controller_offline_storage(c);
}

guint64 app_controller_offline_edit_epoch(AppController *c) { return c->offline_edit_epoch; }

void app_controller_edit(AppController *c, AppEditAction action, json_t *args, SurfaceReply reply, gpointer user)
{
    gboolean online = c && c->state == APP_READY;
    const char *device = online && c->client ? metiq_client_paired_device_id(c->client) : c ? c->offline_device : NULL;
    if (!device || !app_controller_offline_storage(c) || (!online && (action == EDIT_APPLY || action == EDIT_SNAPSHOT_SAVE))) {
        if (reply) reply(SURFACE_UNAVAILABLE, NULL, user);
        return;
    }
    OutboxJob *owner = g_new0(OutboxJob, 1);
    *owner = (OutboxJob){.controller = c, .fence = c->fence, .profile = json_incref(c->profile),
        .main = g_main_context_ref_thread_default(), .device = g_strdup(device)};
    TaskEditJob *job = g_new0(TaskEditJob, 1);
    *job = (TaskEditJob){.binding = owner, .args = args ? json_deep_copy(args) : NULL, .reply = reply, .user = user, .action = action, .online = online,
        .offline_epoch = c->offline_edit_epoch};
    c->pending++;
    g_autoptr(GTask) pending = g_task_new(NULL, NULL, task_edit_done, c);
    g_task_set_task_data(pending, job, task_edit_free);
    queue_storage(c, pending, task_edit_worker);
}

static void outbox_worker(GTask *task, gpointer source G_GNUC_UNUSED, gpointer data, GCancellable *cancel G_GNUC_UNUSED)
{
    OutboxJob *job = data;
    if (job->purge) {
        g_task_return_int(task, metiq_storage_purge(job->profile, NULL));
        return;
    }
    MetiqDesktopStore *store = NULL;
    int rc = metiq_storage_open(job->profile, job->device, job->authenticated, NULL, &store);
    MetiqCacheBinding binding = {app_string(job->profile, "id"), app_string(job->profile, "credential_ref"),
        job->device, "operator"};
    if (!rc && job->row_id) {
        rc = metiq_desktop_store_outbox_action(store, &binding, job->session, job->row_id,
            job->action, job->text, g_get_real_time() / 1000, &job->applied, &job->draft);
    } else if (!rc && job->text) {
        g_autofree char *id = NULL;
        g_autoptr(json_t) body = json_pack("{s:s,s:s}", "sessionKey", job->session, "text", job->text);
        if (body && job->agent) json_object_set_new(body, "agentId", json_string(job->agent));
        g_autofree char *payload = body ? json_dumps(body, JSON_COMPACT) : NULL;
        rc = metiq_desktop_store_enqueue_text(store, &binding, job->session, FALSE, TRUE,
            g_get_real_time() / 1000, payload, &id);
        job->committed = rc == SQLITE_OK;
    }
    if (job->row_id || job->text) {
        if (store) metiq_desktop_store_outbox_rows(store, &binding, &job->rows);
        metiq_desktop_store_close(&store);
        g_task_return_int(task, rc);
        return;
    }
    g_autoptr(GPtrArray) sessions = NULL;
    if (!rc) rc = metiq_desktop_store_outbox_sessions(store, &binding, &sessions);
    if (!rc) {
        g_autoptr(GHashTable) idle = g_hash_table_new(g_str_hash, g_str_equal);
        for (guint i = 0; i < sessions->len && !rc; i++) {
            const char *session = sessions->pdata[i];
            gboolean not_written = FALSE;
            g_autoptr(json_t) params = json_pack("{s:s}", "sessionKey", session);
            g_autoptr(json_t) history = outbox_rpc("chat.history", params, &not_written, job);
            if (g_strcmp0(app_string(history, "cachePolicy"), "allowed") ||
                g_strcmp0(app_string(history, "sessionKey"), session)) continue;
            if (!json_is_object(json_object_get(history, "inFlightRun"))) g_hash_table_add(idle, (gpointer)session);
            size_t j;
            json_t *message;
            json_array_foreach(json_object_get(history, "messages"), j, message) {
                const char *id = app_string(message, "clientMessageId");
                if (!g_strcmp0(app_string(message, "role"), "user") && id && g_uuid_string_is_valid(id)) {
                    rc = metiq_desktop_store_outbox_transcript(store, &binding, session, id, g_get_real_time() / 1000);
                    if (rc) break;
                }
            }
        }
        if (!rc) rc = metiq_outbox_drain(store, &binding, idle, job->reconcile, outbox_rpc, job);
    }
    if (store) metiq_desktop_store_outbox_rows(store, &binding, &job->rows);
    metiq_desktop_store_close(&store);
    g_task_return_int(task, rc);
}

static void outbox_done(GObject *source G_GNUC_UNUSED, GAsyncResult *res, gpointer data)
{
    AppController *c = data;
    OutboxJob *job = g_task_get_task_data(G_TASK(res));
    int rc = g_task_propagate_int(G_TASK(res), NULL);
    c->cache_running = c->outbox_running = FALSE;
    app_restart_barrier_drained(&c->restart_barrier);
    if (current(c, job->fence, FALSE)) {
        g_clear_pointer(&c->outbox_rows, g_ptr_array_unref);
        c->outbox_rows = g_steal_pointer(&job->rows);
    }
    if (job->row_id && current(c, job->fence, TRUE)) {
        if (job->draft) change(c, APP_OUTBOX_COPY, job->draft);
        if (rc || !job->applied) change(c, APP_NOTICE, rc ?
            "Could not update the outbox message" : "This action no longer applies to the message");
    }
    if (job->committed && current(c, job->fence, TRUE)) change(c, APP_OUTBOX_COMMITTED, job->text);
    if (rc && !job->row_id && !c->quitting) change(c, APP_NOTICE, job->committed ?
        "Message saved, but delivery was not confirmed" : job->purge ?
        "Could not finish clearing offline storage" : "Could not update offline storage");
    if (!c->quitting) change(c, APP_CHAT, NULL);
    if (c->outbox_dirty || job->committed || (job->applied && job->action != METIQ_OUTBOX_COPY)) {
        gboolean reconcile = c->outbox_reconcile;
        c->outbox_dirty = c->outbox_reconcile = FALSE;
        start_outbox(c, NULL, NULL, reconcile, FALSE);
    }
    c->pending--;
    run_storage(c);
    delete_when_drained(c);
    finished(c);
}

static void run_outbox(AppController *c, OutboxJob *job)
{
    c->outbox_running = TRUE;
    c->pending++;
    g_autoptr(GTask) task = g_task_new(NULL, NULL, outbox_done, c);
    g_task_set_task_data(task, job, outbox_job_free);
    queue_storage(c, task, outbox_worker);
    change(c, APP_CHAT, NULL);
}

static void start_outbox(AppController *c, const char *text, const char *agent, gboolean reconcile, gboolean purge)
{
    gboolean offline = text && (c->state == APP_RECONNECTING || c->state == APP_LOADING) && app_controller_can_queue(c);
    if (c->quitting || (c->navigation_only && !text && !purge) || (c->restart_barrier.paused && !text && !purge) || (!purge && !offline && (c->state != APP_READY || !c->sessions_reconciled ||
        !app_controller_uses_outbox(c) || !c->client))) return;
    if (c->outbox_running) {
        if (!text) { c->outbox_dirty = TRUE; c->outbox_reconcile |= reconcile; }
        return;
    }
    const char *device = offline ? c->offline_device : c->client ? metiq_client_paired_device_id(c->client) : NULL;
    if (!purge && !device) return;
    OutboxJob *job = g_new0(OutboxJob, 1);
    *job = (OutboxJob){.controller = c, .fence = c->fence, .profile = json_incref(c->profile),
        .main = g_main_context_ref_thread_default(), .device = g_strdup(device),
        .session = g_strdup(c->session), .text = g_strdup(text), .agent = g_strdup(agent), .reconcile = reconcile, .purge = purge, .authenticated = !offline};
    run_outbox(c, job);
}

const GPtrArray *app_controller_outbox_rows(AppController *c)
{
    return c && app_controller_offline_storage(c) ? c->outbox_rows : NULL;
}

gboolean app_controller_outbox_busy(AppController *c)
{
    return c && c->outbox_running;
}

void app_controller_outbox_action(AppController *c, const char *id, MetiqOutboxAction action, const char *text)
{
    if (!c || c->quitting || !c->session || !app_controller_offline_storage(c)) return;
    if (c->outbox_running) {
        change(c, APP_NOTICE, "Wait for the outbox operation to finish");
        return;
    }
    const char *device = c->state == APP_READY && c->client ?
        metiq_client_paired_device_id(c->client) : c->state == APP_RECONNECTING ? c->offline_device : NULL;
    if (!device) return;
    OutboxJob *job = g_new0(OutboxJob, 1);
    *job = (OutboxJob){.controller = c, .fence = c->fence, .profile = json_incref(c->profile),
        .main = g_main_context_ref_thread_default(), .device = g_strdup(device),
        .session = g_strdup(c->session), .text = g_strdup(text), .row_id = g_strdup(id), .action = action};
    run_outbox(c, job);
}

void app_controller_refresh_outbox(AppController *c)
{
    if (c) start_outbox(c, NULL, NULL, TRUE, FALSE);
}

void app_controller_set_offline_storage(AppController *c, gboolean enabled)
{
    if (!c || c->quitting) return;
    if (c->outbox_running) {
        change(c, APP_NOTICE, "Wait for the outbox operation to finish");
        return;
    }
    if (!metiq_storage_set_choice(c->profile, enabled)) {
        change(c, APP_NOTICE, "Could not save the offline storage setting");
        return;
    }
    start_outbox(c, NULL, NULL, enabled, !enabled);
    if (!enabled) {
        g_clear_pointer(&c->saved_sessions, json_decref);
        g_clear_pointer(&c->offline_session, g_free);
        if (c->sessions_saved) g_clear_pointer(&c->reads[SESSIONS].value, json_decref);
        if (c->history_saved) g_clear_pointer(&c->messages, json_decref);
        c->sessions_saved = c->history_saved = FALSE;
        change(c, APP_SESSIONS, NULL);
        change(c, APP_HISTORY, NULL);
    }
    if (!enabled) g_clear_pointer(&c->pending_rows, json_decref);
    else app_controller_edit(c, EDIT_REVIEW, NULL, NULL, NULL);
    change(c, APP_PENDING_EDITS, NULL);
    change(c, APP_CHAT, NULL);
}

typedef enum { CACHE_COLD, CACHE_SELECTED, CACHE_SAVE, CACHE_PURGE } CacheAction;
typedef struct {
    AppFence fence;
    CacheAction action;
    json_t *profile, *projection;
    char *device, *session;
    GPtrArray *rows;
    GCancellable *cancel;
} CacheJob;

static void cache_job_free(gpointer data)
{
    CacheJob *job = data;
    json_decref(job->profile);
    json_decref(job->projection);
    g_free(job->device);
    g_free(job->session);
    g_clear_pointer(&job->rows, g_ptr_array_unref);
    g_object_unref(job->cancel);
    g_free(job);
}

static void cache_worker(GTask *task, gpointer source G_GNUC_UNUSED, gpointer data, GCancellable *cancel)
{
    CacheJob *job = data;
    if (g_task_return_error_if_cancelled(task)) return;
    if (job->action == CACHE_PURGE) {
        g_task_return_int(task, metiq_storage_purge(job->profile, NULL));
        return;
    }
    gboolean write = job->action == CACHE_SAVE;
    if (!job->device) job->device = metiq_storage_saved_device(job->profile);
    MetiqDesktopStore *store = NULL;
    int rc = metiq_storage_open(job->profile, job->device, write, NULL, &store);
    MetiqCacheBinding binding = {app_string(job->profile, "id"), app_string(job->profile, "credential_ref"),
        job->device, "operator"};
    if (!rc && !g_cancellable_is_cancelled(cancel)) {
        const char *session = job->session ? job->session : "";
        MetiqSnapshotKind kind = job->session ? METIQ_CACHE_HISTORY : METIQ_CACHE_SESSIONS;
        g_autofree char *body = NULL;
        if (write && job->session && json_is_null(job->projection)) {
            rc = metiq_desktop_store_remove_history(store, &binding, job->session);
        } else if (write) {
            g_autoptr(json_t) record = json_pack("{s:s,s:O}", "source", session, "projection", job->projection);
            body = json_dumps(record, JSON_COMPACT);
            rc = metiq_desktop_store_snapshot(store, &binding, kind, session, FALSE, TRUE,
                g_get_real_time() / 1000, body, NULL);
        } else {
            rc = metiq_desktop_store_snapshot(store, &binding, kind, session, FALSE, TRUE,
                g_get_real_time() / 1000, NULL, &body);
            g_autoptr(json_t) record = body ? json_loads(body, JSON_REJECT_DUPLICATES, NULL) : NULL;
            if (!g_strcmp0(app_string(record, "source"), session))
                job->projection = json_incref(json_object_get(record, "projection"));
            if (!rc && job->action == CACHE_COLD) metiq_desktop_store_outbox_rows(store, &binding, &job->rows);
        }
    }
    metiq_desktop_store_close(&store);
    g_task_return_int(task, rc);
}

static void cache_done(GObject *source G_GNUC_UNUSED, GAsyncResult *result, gpointer data)
{
    AppController *c = data;
    CacheJob *job = g_task_get_task_data(G_TASK(result));
    int rc = g_task_propagate_int(G_TASK(result), NULL);
    c->cache_running = FALSE;
    if (job->action == CACHE_COLD && current(c, job->fence, FALSE)) {
        if (!rc && metiq_storage_enabled(c->profile)) {
            g_free(c->offline_device);
            c->offline_device = g_strdup(job->device);
            app_controller_edit(c, EDIT_REVIEW, NULL, NULL, NULL);
            g_clear_pointer(&c->outbox_rows, g_ptr_array_unref);
            c->outbox_rows = g_steal_pointer(&job->rows);
            if (json_is_array(job->projection)) {
                g_clear_pointer(&c->saved_sessions, json_decref);
                g_clear_pointer(&c->reads[SESSIONS].value, json_decref);
                c->saved_sessions = json_pack("{s:O}", "sessions", job->projection);
                c->reads[SESSIONS].value = json_incref(c->saved_sessions);
                c->sessions_saved = TRUE;
                change(c, APP_SESSIONS, NULL);
            }
        }
        if (current(c, job->fence, FALSE) && c->client) {
            open_client(c, NULL);
            restore_history(c);
        }
    } else if (job->action == CACHE_SELECTED && current(c, job->fence, TRUE)) {
        c->restoring_history = FALSE;
        if (!rc && metiq_storage_enabled(c->profile) && !g_strcmp0(c->offline_device, job->device) &&
            json_is_array(job->projection)) {
            g_clear_pointer(&c->messages, json_decref);
            c->messages = json_incref(job->projection);
            c->history_saved = TRUE;
            g_free(c->offline_session);
            c->offline_session = g_strdup(c->session);
            change(c, APP_HISTORY, NULL);
        }
        load_views(c);
    }
    c->pending--;
    run_storage(c);
    delete_when_drained(c);
    finished(c);
}

typedef struct { GTask *task; GTaskThreadFunc worker; } StorageWork;

static void run_storage(AppController *c)
{
    if (c->cache_running || g_queue_is_empty(&c->cache_jobs)) return;
    StorageWork *work = g_queue_pop_head(&c->cache_jobs);
    c->cache_running = TRUE;
    g_task_run_in_thread(work->task, work->worker);
    g_object_unref(work->task);
    g_free(work);
}

static void queue_storage(AppController *c, GTask *task, GTaskThreadFunc worker)
{
    StorageWork *work = g_new(StorageWork, 1);
    *work = (StorageWork){g_object_ref(task), worker};
    g_queue_push_tail(&c->cache_jobs, work);
    run_storage(c);
}

static void cache_job(AppController *c, CacheAction action, const char *device, const char *session, json_t *projection)
{
    CacheJob *job = g_new0(CacheJob, 1);
    *job = (CacheJob){.fence = c->fence, .action = action, .device = g_strdup(device), .session = g_strdup(session),
        .profile = json_incref(c->profile), .projection = json_incref(projection),
        .cancel = action == CACHE_PURGE ? g_cancellable_new() : g_object_ref(action == CACHE_SELECTED ? c->selection : c->connection)};
    c->pending++;
    g_autoptr(GTask) task = g_task_new(NULL, job->cancel, cache_done, c);
    g_task_set_task_data(task, job, cache_job_free);
    queue_storage(c, task, cache_worker);
}

static void restore_history(AppController *c)
{
    if (!c->fence.generation || c->restoring_history || !c->offline_device || !c->session ||
        !desktop_saved_session(c->saved_sessions, c->session)) return;
    c->restoring_history = TRUE;
    cache_job(c, CACHE_SELECTED, c->offline_device, c->session, NULL);
}

static void restore_then_open(AppController *c)
{
    if (app_controller_offline_storage(c)) cache_job(c, CACHE_COLD, NULL, NULL, NULL);
    else open_client(c, NULL);
}

static void save_projection(AppController *c, Operation op, json_t *projection)
{
    const char *device = c->client ? metiq_client_paired_device_id(c->client) : NULL;
    if (device && app_controller_offline_storage(c))
        cache_job(c, CACHE_SAVE, device, op == HISTORY ? c->session : NULL, projection);
}

static void error_state(AppController *c, const GError *e)
{
    if (g_error_matches(e, METIQ_ERROR, METIQ_ERROR_UNPAIRED))
        state(c, APP_UNPAIRED, "Pair this profile before connecting");
    else if (g_error_matches(e, METIQ_ERROR, METIQ_ERROR_VAULT))
        state(c, APP_LOCKED, c->pairing && !c->issuing ?
            "Pairing did not confirm token storage. Check the vault and device status; request a fresh setup code." :
            "Unlock the credential vault or pair this profile again");
    else if (g_error_matches(e, METIQ_ERROR, METIQ_ERROR_TRUST))
        state(c, APP_FAILED, "Gateway transport could not be trusted. Check its address and certificate.");
    else if (g_error_matches(e, METIQ_ERROR, METIQ_ERROR_REQUESTS_DENIED))
        state(c, APP_DENIED, "The daemon closed the connection after repeated denied requests.");
    else if (g_error_matches(e, METIQ_ERROR, METIQ_ERROR_SCOPE) ||
             g_error_matches(e, METIQ_ERROR, METIQ_ERROR_AUTH))
        state(c, APP_DENIED, "The daemon did not grant access");
    else if (g_error_matches(e, METIQ_ERROR, METIQ_ERROR_UNSUPPORTED) ||
             g_error_matches(e, METIQ_ERROR, METIQ_ERROR_PROTOCOL))
        state(c, APP_UNSUPPORTED, "A compatible gateway v4 daemon is required");
    else
        state(c, APP_FAILED, c->pairing ? "Pairing did not complete" : "Could not connect to the daemon");
}

static void history_result(AppController *c, json_t *payload)
{
    const char *session = app_string(payload, "sessionKey");
    if (!session) session = app_string(payload, "session_id");
    if (session && g_strcmp0(session, c->session)) return;
    json_t *entries = json_object_get(payload, "messages");
    if (!json_is_array(entries)) entries = json_object_get(payload, "entries");
    if (!json_is_array(entries)) return;
    g_clear_pointer(&c->messages, json_decref);
    c->messages = desktop_history_display(&c->history);
    const json_t *in_flight = json_object_get(payload, "inFlightRun");
    if (in_flight || g_strcmp0(app_string(payload, "kind"), "delta"))
        c->daemon_busy = json_is_object(in_flight);
    if (c->daemon_busy && !c->preview.run && !c->accepted)
        c->accepted = g_strdup(app_string(in_flight, "runId"));
    if (c->preview.terminal) {
        size_t i;
        json_t *e;
        json_array_foreach(entries, i, e) {
            if (!g_strcmp0(app_string(json_object_get(e, "meta"), "run_id"), c->preview.run) &&
                !g_strcmp0(app_string(e, "role"), "assistant")) {
                /* Keep the terminal fence; hide the preview now in history. */
                g_clear_pointer(&c->preview.text, g_free);
                break;
            }
        }
    }
}

static json_t *prompt_rows(json_t *array)
{
    g_autoptr(GHashTable) seen = g_hash_table_new(g_str_hash, g_str_equal);
    json_t *rows = json_array();
    size_t i;
    json_t *row;
    json_array_foreach(array, i, row) {
        const char *id = app_string(row, "id");
        if (id && *id && !g_strcmp0(app_string(row, "status"), "pending") &&
            json_integer_value(json_object_get(row, "expiresAtMs")) > g_get_real_time()/1000 &&
            g_hash_table_add(seen, (gpointer)id))
            json_array_append(rows, row);
    }
    return rows;
}

static gboolean control_acl_required(const json_t *reply)
{
    return !g_strcmp0(app_string(json_object_get(json_object_get(reply, "error"), "details"), "code"),
                     "CONTROL_ADMIN_ACL_REQUIRED");
}

static const char control_acl_notice[] =
    "This action needs administrator authorization. Ask the daemon administrator to allow it for the fingerprint under Gateway Device Key.";

static void wire_reply(json_t *reply, const GError *error, gpointer data)
{
    Ticket *t = data;
    AppController *c = t->app;
    Operation op = t->op;
    if (!current(c, t->fence, selected_op(op))) {
        done(t);
        return;
    }
    json_t *payload = json_is_true(json_object_get(reply, "ok")) ? json_object_get(reply, "payload") : NULL;
    gboolean acl_denied = !payload && control_acl_required(reply);
    if (acl_denied) change(c, APP_NOTICE, control_acl_notice);
    if (op == CONNECTION_ACTION) {
        AppReply cb = t->callback;
        t->callback = NULL;
        cb(reply, error, t->callback_data);
        if (t->refresh >= CHANNELS && t->refresh <= NODES) read_model(c, t->refresh);
    } else if (op < N_READS) {
        Read *r = &c->reads[op];
        r->pending = FALSE;
        if (op == HISTORY) {
            const char *before = app_string(t->request, "beforeCursor");
            gboolean accepted = before ? desktop_history_prepend(&c->history, c->session, payload, before) :
                desktop_history_apply(&c->history, c->session, payload, t->request);
            if (accepted) {
                r->refetch = FALSE;
                if (before) {
                    g_clear_pointer(&c->messages, json_decref);
                    c->messages = desktop_history_display(&c->history);
                } else {
                    c->history_saved = FALSE;
                    history_result(c, payload);
                    g_clear_pointer(&r->value, json_decref);
                    r->value = json_incref(c->history.latest);
                    g_clear_pointer(&c->offline_session, g_free);
                    if (c->client && app_controller_uses_outbox(c) &&
                        !g_strcmp0(app_string(r->value, "cachePolicy"), "allowed")) {
                        c->offline_session = g_strdup(c->session);
                        g_free(c->offline_device);
                        c->offline_device = g_strdup(metiq_client_paired_device_id(c->client));
                    }
                    g_autoptr(json_t) projection = desktop_history_save(&c->history);
                    save_projection(c, HISTORY, projection);
                }
            } else if (!r->refetch && (before || !g_strcmp0(app_string(payload, "kind"), "delta"))) {
                desktop_history_clear(&c->history);
                r->refetch = r->dirty = TRUE;
            } else if (reply && !payload) {
                desktop_history_clear(&c->history);
                g_clear_pointer(&r->value, json_decref);
                g_clear_pointer(&c->messages, json_decref);
                g_clear_pointer(&c->offline_session, g_free);
                c->history_saved = FALSE;
                save_projection(c, HISTORY, json_null());
            }
            change(c, APP_HISTORY, accepted ? NULL : "Could not refresh this view");
        } else if (!r->dirty) {
            if (payload || (op != SESSIONS)) {
                g_clear_pointer(&r->value, json_decref);
                if (op == APPROVALS || op == QUESTIONS)
                    r->value = payload ? prompt_rows(op == APPROVALS ? payload : json_object_get(payload, "questions")) : NULL;
                else r->value = json_incref(payload);
            }
            if (op == SESSIONS && payload && json_is_array(json_object_get(payload, "sessions"))) {
                c->sessions_reconciled = TRUE;
                c->sessions_saved = FALSE;
                g_clear_pointer(&c->saved_sessions, json_decref);
                c->saved_sessions = desktop_sessions_save(payload);
                save_projection(c, SESSIONS, json_object_get(c->saved_sessions, "sessions"));
                start_outbox(c, NULL, NULL, TRUE, FALSE);
            }
            change(c, changes[op], payload ? NULL : "Could not refresh this view");
        }
        if (r->dirty) read_model(c, op);
    } else if (op == ISSUE) {
        const char *code = app_string(payload, "code");
        if (code && *code) {
            g_autoptr(json_t) bootstrap = json_pack("{s:s}", "bootstrapToken", code);
            c->issuing = FALSE;
            reset_wire(c, FALSE);
            /* End the shared-token generation before redeeming the bound code. */
            retire_client(c, TRUE, bootstrap);
        } else {
            drop_client(c);
            if (error) error_state(c, error);
            else state(c, APP_DENIED, "The daemon did not issue a setup code");
        }
    } else if (op == SEND || op == ABORT) {
        if (op == SEND) c->submitting = FALSE;
        else c->aborting = FALSE;
        if (!payload || (op == SEND && !app_string(payload, "run_id"))) {
            if (!acl_denied) change(c, APP_NOTICE, "The daemon did not confirm the request; checking history");
        }
        else if (op == SEND) {
            const char *run = app_string(payload, "run_id");
            if (!g_queue_find_custom(&c->terminal_runs, run, (GCompareFunc)g_strcmp0)) {
                g_free(c->accepted);
                c->accepted = g_strdup(run);
                if (!c->preview.run) {
                    g_free(c->run_status);
                    c->run_status = g_strdup("Waiting for a reply…");
                }
            }
        }
        read_model(c, HISTORY);
        change(c, APP_CHAT, NULL);
    } else {
        Operation read = op == DECIDE ? APPROVALS : QUESTIONS;
        c->deciding[op == ANSWER] = FALSE;
        if (!payload && !acl_denied) change(c, APP_NOTICE, "Decision not confirmed; refreshing pending requests");
        read_model(c, read);
    }
    done(t);
}

static void real_reply(GObject *source, GAsyncResult *result, gpointer data)
{
    g_autoptr(GError) error = NULL;
    g_autoptr(json_t) reply = metiq_client_call_finish(METIQ_CLIENT(source), result, &error);
    Ticket *t = data;
    if (source != G_OBJECT(t->app->client) ||
        !metiq_client_is_current(METIQ_CLIENT(source), t->fence.generation)) {
        done(t);
        return;
    }
    wire_reply(reply, error, t);
}

static void call(AppController *c, Operation op, json_t *params)
{
    Ticket *t = ticket(c, op);
    t->request = json_incref(params);
    GCancellable *cancel = selected_op(op) ? c->selection : c->connection;
    if (c->fake_call)
        c->fake_call(c->fake, c->fence.generation, methods[op], params, cancel, wire_reply, t);
    else
        metiq_client_call_async(c->client, c->fence.generation, methods[op], params, cancel, real_reply, t);
}

gboolean app_controller_connection_feature(AppController *c, const char *id)
{
    if (!c) return FALSE;
    const json_t *auth = json_object_get(c->hello, "auth");
    const json_t *scopes = json_object_get(auth, "scopes");
    const json_t *advertised = json_object_get(json_object_get(c->hello, "features"), "events");
    for (guint i = 0; i < G_N_ELEMENTS(metiq_desktop_features); i++) {
        const MetiqDesktopFeatureRule *r = &metiq_desktop_features[i];
        if (g_strcmp0(r->id, id)) continue;
        if (g_strcmp0(r->route, "connections") || r->linux_exception || !r->minimum_daemon_build ||
            g_strcmp0(r->grant_predicate, "operator") || g_strcmp0(app_string(auth, "role"), "operator"))
            return FALSE;
        if (g_strcmp0(r->minimum_daemon_build, METIQ_DESKTOP_PRIOR_BASELINE) &&
            g_strcmp0(r->minimum_daemon_build, app_string(json_object_get(c->hello, "server"), "version"))) return FALSE;
        for (guint j = 0; r->methods[j]; j++)
            if (!app_controller_allows(c, r->methods[j])) return FALSE;
        for (guint j = 0; r->events[j]; j++)
            if (!app_contains(advertised, r->events[j])) return FALSE;
        for (guint j = 0; r->all_scopes[j]; j++)
            if (!app_contains(scopes, r->all_scopes[j]) && !app_contains(scopes, "operator.admin") &&
                (g_strcmp0(r->all_scopes[j], "operator.read") || !app_contains(scopes, "operator.write"))) return FALSE;
        return TRUE;
    }
    return FALSE;
}

static Operation connection_read(const char *method)
{
    for (Operation op = CHANNELS; op <= NODES; op++)
        if (!g_strcmp0(method, methods[op])) return op;
    return N_READS;
}

const json_t *app_controller_connection_snapshot(AppController *c, const char *method)
{
    Operation op = connection_read(method);
    return c && op != N_READS ? c->reads[op].value : NULL;
}

gboolean app_connection_destructive(const char *method)
{
    const char *names[] = {"channels.stop", "channels.leave", "channels.logout", "channels.pairing.dismiss",
        "whatsappweb.logout", "device.pair.reject", "device.pair.remove", "device.token.rotate",
        "device.token.revoke", "node.pair.reject", "node.pair.remove", NULL};
    for (guint i = 0; names[i]; i++)
        if (!g_strcmp0(method, names[i])) return TRUE;
    return FALSE;
}

gboolean app_controller_connection_action(AppController *c, AppFence origin, const char *feature,
    const char *method, json_t *params, gboolean confirmed, const char *refresh, AppReply cb, gpointer data)
{
    if (!c || !cb || !current(c, origin, FALSE) || c->state != APP_READY ||
        (app_connection_destructive(method) && !confirmed) || !app_controller_connection_feature(c, feature)) return FALSE;
    gboolean allowed = FALSE;
    for (guint i = 0; i < G_N_ELEMENTS(metiq_desktop_features); i++) {
        const MetiqDesktopFeatureRule *rule = &metiq_desktop_features[i];
        if (g_strcmp0(rule->id, feature)) continue;
        for (guint j = 0; rule->methods[j]; j++)
            allowed |= !g_strcmp0(rule->methods[j], method);
        break;
    }
    if (!allowed) return FALSE;
    Ticket *t = ticket(c, CONNECTION_ACTION);
    t->callback = cb;
    t->callback_data = data;
    t->refresh = connection_read(refresh);
    if (c->fake_call) c->fake_call(c->fake, c->fence.generation, method, params, c->connection, wire_reply, t);
    else metiq_client_call_async(c->client, c->fence.generation, method, params, c->connection, real_reply, t);
    return TRUE;
}

static gboolean can_read_connection(AppController *c, Operation op)
{
    const char *features[] = {"channels-read", "channels-read", "sender-pairing", "device-management", "node-management"};
    return app_controller_connection_feature(c, features[op - CHANNELS]) ||
        (op == CHANNELS && app_controller_connection_feature(c, "channels-live-status"));
}

static void read_model(AppController *c, Operation op)
{
    if (c->state != APP_READY || !app_controller_allows(c, methods[op]) ||
        (op == HISTORY && (!c->session || c->restoring_history)) || (op >= CHANNELS && op <= NODES && !can_read_connection(c, op))) return;
    Read *r = &c->reads[op];
    if (r->pending) { r->dirty = TRUE; return; }
    r->dirty = FALSE;
    r->pending = TRUE;
    g_autoptr(json_t) params = json_object();
    if (op == HISTORY) {
        g_clear_pointer(&params, json_decref);
        params = c->client ? metiq_history_params(c->client, c->session, c->history.latest) :
                            json_pack("{s:s}", "sessionKey", c->session);
        if (!c->client && json_is_true(json_object_get(json_object_get(c->hello, "features"), "chatHistoryDelta")) &&
            app_string(c->history.latest, "deltaCursor")) {
            json_object_set(params, "cursor", json_object_get(c->history.latest, "deltaCursor"));
            if (json_object_get(c->history.latest, "stateRevision"))
                json_object_set(params, "knownState", json_object_get(c->history.latest, "stateRevision"));
        }
        json_object_set_new(params, "limit", json_integer(100));
    } else if (op == SESSIONS) json_object_set_new(params, "limit", json_integer(100));
    call(c, op, params);
}

static void invalidate(AppController *c, Operation op)
{
    if (op == APPROVALS || op == QUESTIONS) {
        g_clear_pointer(&c->reads[op].value, json_decref);
        change(c, changes[op], NULL);
    }
    c->reads[op].dirty = TRUE;
    if (!c->draining) read_model(c, op);
}

gboolean app_controller_memory_sync_pairing_allowed(AppController *c)
{
    const json_t *features = json_object_get(c->hello, "features");
    const MetiqDesktopFeatureRule *rule = app_surface_feature(METIQ_DESKTOP_FEATURE_memory_sync_pairing);
    if (!rule || !app_contains(json_object_get(features, "events"), METIQ_DESKTOP_EVENT_memory_sync_pairing)) return FALSE;
    for (guint i = 0; rule->methods[i]; i++)
        if (!app_controller_allows(c, rule->methods[i])) return FALSE;
    return TRUE;
}

const json_t *app_controller_memory_sync_event(AppController *c) { return c->memory_sync_event; }

void app_controller_event(AppController *c, guint64 generation, const json_t *event)
{
    if (c->quitting || c->state != APP_READY || generation != c->fence.generation) return;
    const char *name = app_string(event, "event");
    const json_t *p = json_object_get(event, "payload");
    if (!name) return;
    if (!strcmp(name, METIQ_DESKTOP_EVENT_memory_sync_pairing)) {
        c->memory_sync_event = p;
        change(c, APP_MEMORY_SYNC_PAIRING, NULL);
        c->memory_sync_event = NULL;
        return;
    }
    if (!strcmp(name, METIQ_DESKTOP_EVENT_mcp_app_viewCreated)) {
        if (app_surface_gate(c, app_surface_feature(METIQ_DESKTOP_FEATURE_mcp_app_read)) != SURFACE_OK) return;
        const char *id = app_string(p, "viewId"), *session = app_string(p, "sessionKey");
        json_int_t expiry = json_integer_value(json_object_get(p, "expiresAtMs"));
        if (!id || !*id || !session || !*session || expiry <= g_get_real_time() / 1000) return;
        if (!c->mcp_apps) c->mcp_apps = json_array();
        for (size_t i = 0; i < json_array_size(c->mcp_apps); i++)
            if (!g_strcmp0(id, app_string(json_array_get(c->mcp_apps, i), "viewId"))) return;
        if (json_array_size(c->mcp_apps) >= 256) json_array_remove(c->mcp_apps, 0);
        json_array_append(c->mcp_apps, (json_t *)p);
        change(c, APP_MCP_APPS, NULL);
        return;
    }
    if (!strcmp(name, "chat")) {
        const char *terminal = app_string(p, "state");
        if (!g_strcmp0(terminal, "final") || !g_strcmp0(terminal, "aborted") || !g_strcmp0(terminal, "error"))
            start_outbox(c, NULL, NULL, FALSE, FALSE);
    }
    if (!strcmp(name, "chat") && c->session && !g_strcmp0(c->session, app_string(p, "sessionKey"))) {
        const char *run = app_string(p, "runId");
        if (!run || (c->accepted && g_strcmp0(c->accepted, run)) ||
            g_queue_find_custom(&c->terminal_runs, run, (GCompareFunc)g_strcmp0))
            return;
        if (c->preview.terminal) metiq_chat_preview_clear(&c->preview);
        if (metiq_chat_preview_apply(&c->preview, generation, p)) {
            const char *s = c->preview.state;
            if (c->preview.terminal || g_strcmp0(c->reasoning_run, c->preview.run)) clear_reasoning(c);
            if (c->preview.terminal) {
                g_queue_push_tail(&c->terminal_runs, g_strdup(run));
                if (c->terminal_runs.length > 64) g_free(g_queue_pop_head(&c->terminal_runs));
                g_clear_pointer(&c->accepted, g_free);
                c->daemon_busy = FALSE;
                const char *text = app_string(json_object_get(p, "message"), "text");
                if (text && !strcmp(s, "final")) {
                    g_free(c->preview.text);
                    c->preview.text = g_strdup(text);
                }
                invalidate(c, HISTORY);
                invalidate(c, SESSIONS);
            }
            g_free(c->run_status);
            c->run_status = g_strdup(!strcmp(s, "final") ? "Reply complete" :
                !strcmp(s, "aborted") ? "Reply cancelled" : !strcmp(s, "error") ? "Reply failed" :
                json_is_object(json_object_get(p, "retry")) ? "Retrying reply…" :
                "Reply in progress…");
            change(c, APP_CHAT, NULL);
        }
    } else if (!strcmp(name, METIQ_DESKTOP_EVENT_thinking_delta) && c->session &&
               !g_strcmp0(c->session, app_string(p, "session_key")) && c->preview.run && !c->preview.terminal &&
               !g_strcmp0(c->preview.run, app_string(p, "run_id")) &&
               app_surface_gate(c, app_surface_feature(METIQ_DESKTOP_FEATURE_reasoning)) == SURFACE_OK) {
        const char *turn = app_string(p, "turn_id"), *delta = app_string(p, "text");
        if (!turn || !*turn || !delta || !*delta) return;
        if (g_strcmp0(c->reasoning_turn, turn)) clear_reasoning(c);
        if (c->reasoning_truncated) return;
        const char *prior = c->reasoning ? c->reasoning : "";
        c->reasoning_truncated = strlen(delta) > 32768 - strlen(prior);
        char *updated = g_strconcat(prior, c->reasoning_truncated ? "\n[Reasoning truncated]" : delta, NULL);
        g_free(c->reasoning);
        c->reasoning = updated;
        if (!c->reasoning_turn) c->reasoning_turn = g_strdup(turn);
        if (!c->reasoning_run) c->reasoning_run = g_strdup(c->preview.run);
        change(c, APP_CHAT, NULL);
    } else if (g_str_has_prefix(name, "tool.") && c->session &&
               !g_strcmp0(c->session, app_string(p, "session_id")) &&
               app_surface_gate(c, app_surface_feature(METIQ_DESKTOP_FEATURE_tool_activity)) == SURFACE_OK) {
        const char *turn = app_string(p, "turn_id"), *call_id = app_string(p, "tool_call_id");
        const char *tool = app_string(p, "tool_name");
        if (!turn || !*turn || !call_id || !*call_id || !tool || !*tool) return;
        if (!c->tools) c->tools = json_array();
        size_t i;
        json_t *row;
        json_array_foreach(c->tools, i, row)
            if (!strcmp(turn, app_string(row, "turn")) && !strcmp(call_id, app_string(row, "call"))) break;
        row = json_array_get(c->tools, i);
        if (json_is_true(json_object_get(row, "terminal"))) return;
        const char *state, *detail = app_string(row, "detail");
        gboolean terminal = FALSE;
        if (!strcmp(name, "tool.start")) state = "Running";
        else if (!strcmp(name, "tool.progress")) {
            state = row ? app_string(row, "state") : "Preparing";
            const char *progress = app_string(json_object_get(p, "data"), "message");
            if (progress) detail = progress;
        } else if (!strcmp(name, "tool.result")) {
            state = "Finished"; detail = app_string(p, "result"); terminal = TRUE;
        } else if (!strcmp(name, "tool.error")) {
            state = "Failed"; detail = app_string(p, "error"); terminal = TRUE;
        } else return;
        if (detail && strlen(detail) > 65536) detail = NULL;
        json_t *next = json_pack("{s:s,s:s,s:s,s:s,s:s,s:b}", "turn", turn, "call", call_id,
                                "name", tool, "state", state, "detail", detail ? detail : "", "terminal", terminal);
        if (row) json_array_set_new(c->tools, i, next);
        else {
            if (json_array_size(c->tools) == 128) json_array_remove(c->tools, 0);
            json_array_append_new(c->tools, next);
        }
        change(c, APP_CHAT, NULL);
    } else if (g_str_has_prefix(name, "exec.approval.")) invalidate(c, APPROVALS);
    else if (g_str_has_prefix(name, "question.")) invalidate(c, QUESTIONS);
    else if (!strcmp(name, METIQ_DESKTOP_EVENT_plugin_approval_requested) || !strcmp(name, METIQ_DESKTOP_EVENT_plugin_approval_resolved) ||
             !strcmp(name, METIQ_DESKTOP_EVENT_operator_input_requested) || !strcmp(name, METIQ_DESKTOP_EVENT_operator_input_resolved))
        change(c, APP_INBOX_CHANGED, NULL);
    else if (!strcmp(name, "sessions.changed")) { invalidate(c, SESSIONS); invalidate(c, HISTORY); }
    else if (!strcmp(name, "channels.status.changed") && app_controller_connection_feature(c, "channels-live-status"))
        invalidate(c, CHANNELS);
    else if (g_str_has_prefix(name, "channel.pairing.")) invalidate(c, SENDERS);
    else if (!strcmp(name, "device.pair.changed")) invalidate(c, DEVICES);
    else if (g_str_has_prefix(name, "node.pair.")) invalidate(c, NODES);
    else if (!strcmp(name, METIQ_DESKTOP_EVENT_task) || !strcmp(name, METIQ_DESKTOP_EVENT_task_suggestion) ||
             !strcmp(name, METIQ_DESKTOP_EVENT_board_changed)) change(c, APP_TASKS_CHANGED, name);
    else if (!strcmp(name, METIQ_DESKTOP_EVENT_memory_changed)) change(c, APP_MEMORY_CHANGED, NULL);
    else if (!strcmp(name, METIQ_DESKTOP_EVENT_canvas_update) || !strcmp(name, METIQ_DESKTOP_EVENT_canvas_deleted))
        change(c, APP_CANVAS_CHANGED, name);
    else if (!strcmp(name, METIQ_DESKTOP_EVENT_config_updated)) change(c, APP_CONFIG_CHANGED, NULL);
    else if (!strcmp(name, METIQ_DESKTOP_EVENT_cron_tick) || !strcmp(name, METIQ_DESKTOP_EVENT_cron_result))
        change(c, APP_ROUTINES_CHANGED, NULL);
    else if (!strcmp(name, METIQ_DESKTOP_EVENT_health) || !strcmp(name, METIQ_DESKTOP_EVENT_shutdown))
        change(c, APP_HEALTH_CHANGED, NULL);
}

static void drain(MetiqSubscription *sub, AppController *c)
{
    guint64 generation = metiq_subscription_generation(sub);
    if (sub != c->subscription || generation != c->fence.generation || c->quitting) return;
    c->draining = TRUE;
    json_t *e;
    while ((e = metiq_subscription_pop(sub))) {
        app_controller_event(c, generation, e);
        json_decref(e);
    }
    c->draining = FALSE;
    for (guint i = 0; i < N_READS; i++)
        if (c->reads[i].dirty && !c->reads[i].pending) read_model(c, i);
}

static void load_views(AppController *c)
{
    for (guint i = 0; i < STATUS; i++)
        if (!c->reads[i].pending && (!c->reads[i].value || (i == SESSIONS && c->sessions_saved))) read_model(c, i);
    for (Operation op = CHANNELS; op <= NODES; op++)
        if (!c->reads[op].pending && !c->reads[op].value) read_model(c, op);
}

static void start_subscription(AppController *, gboolean);

static void subscribed(GObject *source, GAsyncResult *res, gpointer data)
{
    Ticket *t = data;
    AppController *c = t->app;
    g_autoptr(GError) error = NULL;
    g_autoptr(MetiqSubscription) sub = metiq_client_subscribe_finish(METIQ_CLIENT(source), res, &error);
    if (current(c, t->fence, FALSE) && source == G_OBJECT(c->client)) {
        if (!sub) {
            if (t->memory_subscription && g_error_matches(error, METIQ_ERROR, METIQ_ERROR_SCOPE)) {
                /* The gateway explicitly declined the optional memory event
                   without installing the subscription. Keep normal live views. */
                start_subscription(c, FALSE);
                done(t);
                return;
            }
            if (!g_error_matches(error, METIQ_ERROR, METIQ_ERROR_TRANSPORT) &&
                !g_error_matches(error, METIQ_ERROR, METIQ_ERROR_OVERFLOW)) {
                reset_wire(c, FALSE);
                if (g_error_matches(error, METIQ_ERROR, METIQ_ERROR_AUTH)) cache_job(c, CACHE_PURGE, NULL, NULL, NULL);
            }
            error_state(c, error);
        } else {
            c->subscription = g_steal_pointer(&sub);
            g_signal_connect(c->subscription, "available", G_CALLBACK(drain), c);
            state(c, APP_READY, NULL);
            app_controller_edit(c, EDIT_REVIEW, NULL, NULL, NULL);
            drain(c->subscription, c);
            load_views(c);
        }
    }
    done(t);
}

static void start_subscription(AppController *c, gboolean try_memory)
{
    const json_t *available = json_object_get(json_object_get(c->hello, "features"), "events");
    g_autoptr(GPtrArray) names = g_ptr_array_new_null_terminated(G_N_ELEMENTS(events), NULL, TRUE);
    for (guint i = 0; events[i]; i++)
        if (app_contains(available, events[i])) {
            const char *name = events[i];
            const char *feature = !strcmp(name, "channels.status.changed") ? "channels-live-status" :
                g_str_has_prefix(name, "channel.pairing.") ? "sender-pairing" :
                !strcmp(name, "device.pair.changed") ? "device-management" :
                g_str_has_prefix(name, "node.pair.") ? "node-management" : NULL;
            if (!feature || app_controller_connection_feature(c, feature)) g_ptr_array_add(names, (gpointer)name);
        }
    if (app_controller_memory_sync_pairing_allowed(c))
        g_ptr_array_add(names, (gpointer)METIQ_DESKTOP_EVENT_memory_sync_pairing);
    gboolean memory = try_memory && app_contains(available, METIQ_DESKTOP_EVENT_memory_changed) &&
        app_controller_allows(c, METIQ_DESKTOP_METHOD_memory_list);
    if (memory) g_ptr_array_add(names, (gpointer)METIQ_DESKTOP_EVENT_memory_changed);
    for (guint i = 0; surface_event_features[i]; i++) {
        const MetiqDesktopFeatureRule *rule = app_surface_feature(surface_event_features[i]);
        if (app_surface_gate(c, rule) == SURFACE_OK)
            for (guint j = 0; rule->events[j]; j++)
                if (!g_ptr_array_find_with_equal_func(names, rule->events[j], g_str_equal, NULL))
                    g_ptr_array_add(names, (gpointer)rule->events[j]);
    }
    const json_t *advertised = json_object_get(json_object_get(c->hello, "features"), "methods");
    if (!app_contains(advertised, "events.subscribe") || !app_contains(available, "chat")) {
        state(c, APP_UNSUPPORTED, "Update the daemon to enable desktop chat");
        return;
    }
    if (!app_controller_allows(c, "events.subscribe")) {
        state(c, APP_DENIED, "Event subscription is not available for this device");
        return;
    }
    Ticket *t = ticket(c, 0);
    t->memory_subscription = memory;
    metiq_client_subscribe_async(c->client, c->fence.generation, (const char *const *)names->pdata, 32, c->connection,
                                 subscribed, t);
}

static void opened(GObject *source, GAsyncResult *res, gpointer data)
{
    Ticket *t = data;
    AppController *c = t->app;
    g_autoptr(GError) error = NULL;
    gboolean ok = metiq_client_open_finish(METIQ_CLIENT(source), res, &error);
    if (source == G_OBJECT(c->client) && current(c, t->fence, FALSE)) {
        if (!ok) {
            if (!g_error_matches(error, METIQ_ERROR, METIQ_ERROR_TRANSPORT) &&
                !g_error_matches(error, METIQ_ERROR, METIQ_ERROR_OVERFLOW)) {
                reset_wire(c, FALSE);
                if (g_error_matches(error, METIQ_ERROR, METIQ_ERROR_AUTH)) cache_job(c, CACHE_PURGE, NULL, NULL, NULL);
            }
            error_state(c, error);
        } else if (c->pairing && !c->issuing) {
            c->pairing = FALSE;
            reset_wire(c, FALSE);
            // open_finish succeeds only after the redeemed token is stored.
            if (c->pairing_store && !metiq_profile_store_save(c->pairing_store, c->profile, NULL)) {
                c->pairing_store = NULL;
                retire_client(c, FALSE, NULL);
                state(c, APP_FAILED, "Device token stored, but the profile could not be saved. Check profile storage and revoke the unused device on the daemon before pairing again.");
            } else {
                if (c->storage_choice_pending) {
                    if (!metiq_storage_set_choice(c->profile, c->storage_choice))
                        change(c, APP_NOTICE, "Could not save the offline storage setting");
                    else if (!c->storage_choice) start_outbox(c, NULL, NULL, FALSE, TRUE);
                    c->storage_choice_pending = FALSE;
                }
                if (c->pairing_store) change(c, APP_PAIRED, NULL);
                c->pairing_store = NULL;
                retire_client(c, TRUE, NULL);
            }
        } else {
            const char *device = metiq_client_paired_device_id(c->client);
            if (c->offline_device && g_strcmp0(c->offline_device, device)) {
                cache_job(c, CACHE_PURGE, NULL, NULL, NULL);
                clear_selection(c);
                g_clear_pointer(&c->offline_device, g_free);
                g_clear_pointer(&c->pending_rows, json_decref);
                c->offline_edit_epoch++;
                g_clear_pointer(&c->offline_session, g_free);
                g_clear_pointer(&c->outbox_rows, g_ptr_array_unref);
                g_clear_pointer(&c->saved_sessions, json_decref);
                g_clear_pointer(&c->reads[SESSIONS].value, json_decref);
                c->sessions_saved = FALSE;
                change(c, APP_SESSIONS, NULL);
                change(c, APP_HISTORY, NULL);
            }
            c->hello = json_incref((json_t *)metiq_client_hello(c->client));
            if (c->issuing) {
                g_autoptr(json_t) requested = json_array();
                const char * const *requested_scopes = c->administrator ? issuer_scopes : scopes;
                for (guint i = 0; requested_scopes[i]; i++) json_array_append_new(requested, json_string(requested_scopes[i]));
                g_autoptr(json_t) params = json_pack("{s:O}", "scopes", requested);
                call(c, ISSUE, params);
            } else start_subscription(c, TRUE);
        }
    }
    done(t);
}

static void open_client(AppController *c, const json_t *auth)
{
    Ticket *t = ticket(c, 0);
    metiq_client_open_async(c->client, auth, c->connection, opened, t);
    c->fence.generation = t->fence.generation = metiq_client_generation(c->client);
}

static void closed(MetiqClient *client, guint64 generation, GError *error, AppController *c)
{
    if (c->quitting || client != c->client || generation != c->fence.generation) return;
    gboolean retry = !c->pairing && (g_error_matches(error, METIQ_ERROR, METIQ_ERROR_TRANSPORT) ||
        g_error_matches(error, METIQ_ERROR, METIQ_ERROR_OVERFLOW));
    reset_wire(c, retry);
    if (retry) {
        state(c, APP_RECONNECTING, "Connection lost. Reconnecting…");
        restore_then_open(c); /* Client owns the backoff source. */
    } else {
        if (g_error_matches(error, METIQ_ERROR, METIQ_ERROR_AUTH) ||
            g_error_matches(error, METIQ_ERROR, METIQ_ERROR_REQUESTS_DENIED))
            cache_job(c, CACHE_PURGE, NULL, NULL, NULL);
        error_state(c, error);
    }
}

static gboolean make_client(AppController *c, gboolean create)
{
    g_autofree char *slot = app_profile_slot(c->profile);
    MetiqClientOptions options = {
        .endpoint = app_string(c->profile, "endpoint"), .profile = slot,
        .client_id = "metiq-gtk", .version = "0.1.0", .platform = "linux", .mode = "ui",
        .device_family = "desktop", .scopes = c->issuing || (c->pairing && c->administrator) ? issuer_scopes : c->pairing ? scopes : NULL, .create_device = create,
        .require_device_token = TRUE
    };
    g_autoptr(GError) error = NULL;
    c->client = metiq_client_new(&options, c->vault, &error);
    if (!c->client) {
        if (g_error_matches(error, METIQ_ERROR, METIQ_ERROR_UNSUPPORTED)) state(c, APP_UNSUPPORTED, error->message);
        else error_state(c, error);
        return FALSE;
    }
    g_signal_connect(c->client, "closed", G_CALLBACK(closed), c);
    return TRUE;
}

static void delete_device_worker(GTask *task, gpointer source G_GNUC_UNUSED,
                                 gpointer data, GCancellable *cancel)
{
    AppController *c = g_object_get_data(G_OBJECT(task), "controller");
    g_autoptr(GError) error = NULL;
    if (metiq_vault_delete_device(c->vault, data, cancel, &error)) g_task_return_boolean(task, TRUE);
    else if (error) g_task_return_error(task, g_steal_pointer(&error));
    else g_task_return_new_error(task, METIQ_ERROR, METIQ_ERROR_VAULT, "Could not delete device credentials");
}

static void delete_device_done(GObject *source G_GNUC_UNUSED, GAsyncResult *result, gpointer data)
{
    AppController *c = data;
    g_autoptr(GTask) reply = g_steal_pointer(&c->device_delete);
    g_autoptr(GError) error = NULL;
    c->deleting = FALSE;
    c->pending--;
    if (g_task_propagate_boolean(G_TASK(result), &error)) g_task_return_boolean(reply, TRUE);
    else g_task_return_error(reply, g_steal_pointer(&error));
    finished(c);
}

static void delete_when_drained(AppController *c)
{
    if (!c->device_delete || c->pending || c->deleting) return;
    c->deleting = TRUE;
    c->pending++;
    g_autoptr(GTask) task = g_task_new(NULL, NULL, delete_device_done, c);
    g_object_set_data(G_OBJECT(task), "controller", c);
    g_task_set_task_data(task, g_strdup(g_task_get_task_data(c->device_delete)), g_free);
    g_task_run_in_thread(task, delete_device_worker);
}

void app_controller_delete_device(AppController *c, const json_t *profile, GAsyncReadyCallback cb, gpointer data)
{
    g_autoptr(GTask) task = g_task_new(NULL, NULL, cb, data);
    if (c->quitting || c->device_delete || !c->vault ||
        g_strcmp0(app_string(c->profile, "id"), app_string(profile, "id"))) {
        g_task_return_new_error(task, METIQ_ERROR, METIQ_ERROR_BUSY, "Selected device changed or deletion is busy");
        return;
    }
    g_task_set_task_data(task, app_profile_slot(profile), g_free);
    c->device_delete = g_steal_pointer(&task);
    reset_wire(c, FALSE);
    drop_client(c);
    state(c, APP_UNPAIRED, "Disconnected from the daemon");
    delete_when_drained(c);
}

static void connect_profile(AppController *c, const json_t *profile, json_t *auth, gboolean create,
                            MetiqProfileStore *pairing_store)
{
    if (c->quitting || c->device_delete) return;
    reset_wire(c, FALSE);
    drop_client(c);
    g_clear_pointer(&c->session, g_free);
    g_clear_pointer(&c->pending_rows, json_decref);
    g_clear_pointer(&c->profile, json_decref);
    c->profile = json_deep_copy(profile);
    c->administrator = json_is_true(json_object_get(auth, "requestAdmin"));
    g_autoptr(json_t) wire_auth = json_copy(auth);
    if (c->administrator) json_object_del(wire_auth, "requestAdmin");
    auth = wire_auth;
    c->pairing = auth != NULL;
    c->issuing = json_object_get(auth, "token") != NULL;
    c->pairing_store = pairing_store;
    g_autoptr(GError) fips_error = NULL;
    if (app_reject_unqualified_fips(profile, &fips_error)) {
        state(c, g_error_matches(fips_error, METIQ_ERROR, METIQ_ERROR_UNSUPPORTED) ? APP_UNSUPPORTED : APP_FAILED,
              fips_error->message);
        return;
    }
    switch (app_transport(profile)) {
    case APP_TRANSPORT_LOCAL:
        break;
    case APP_TRANSPORT_WSS:
        if (auth && (json_object_size(auth) != 1 || !app_string(auth, "bootstrapToken") ||
                     !*app_string(auth, "bootstrapToken"))) {
            state(c, APP_DENIED, "Remote pairing requires an authorized setup code");
            return;
        }
        break;
    default:
        state(c, APP_UNSUPPORTED, "This transport is not supported by the desktop client");
        return;
    }
    if (!metiq_profile_validate(profile, NULL)) {
        state(c, APP_FAILED, "Invalid daemon profile");
        return;
    }
    if (!make_client(c, create && c->pairing)) return;
    state(c, c->pairing ? APP_PAIRING : APP_LOADING, NULL);
    if (auth) open_client(c, auth);
    else restore_then_open(c);
}

void app_controller_connect(AppController *c, const json_t *profile, json_t *auth, gboolean create)
{
    connect_profile(c, profile, auth, create, NULL);
}

void app_controller_pair(AppController *c, const json_t *profile, json_t *auth, MetiqProfileStore *store)
{
    g_return_if_fail(auth && store);
    connect_profile(c, profile, auth, TRUE, store);
}

void app_controller_fake_ready(AppController *c, guint64 generation, json_t *hello)
{
    g_assert(c->fake_call);
    reset_wire(c, TRUE);
    c->hello = json_deep_copy(hello);
    c->fence.generation = generation;
    state(c, APP_READY, NULL);
    load_views(c);
}

void app_controller_select(AppController *c, const char *session)
{
    if (c->quitting || !g_strcmp0(c->session, session)) return;
    g_autofree char *key = g_strdup(session);
    gboolean refresh_status = c->reads[STATUS].pending || c->reads[STATUS].value;
    clear_selection(c);
    for (guint i = 0; i < N_READS; i++) {
        if (i >= CHANNELS || i == SESSIONS) continue;
        g_clear_pointer(&c->reads[i].value, json_decref);
        c->reads[i].pending = c->reads[i].dirty = FALSE;
    }
    c->deciding[0] = c->deciding[1] = FALSE;
    g_free(c->session);
    c->session = g_steal_pointer(&key);
    change(c, APP_HISTORY, NULL);
    change(c, APP_APPROVALS, NULL);
    change(c, APP_QUESTIONS, NULL);
    g_clear_pointer(&c->offline_session, g_free);
    restore_history(c);
    for (guint i = 0; i < STATUS; i++) if (i != SESSIONS) read_model(c, i);
    if (refresh_status) read_model(c, STATUS);
}

void app_controller_send(AppController *c, const char *message, const char *agent)
{
    if (!c || (!agent && app_surface_gate(c, app_surface_feature(METIQ_DESKTOP_FEATURE_agents_read)) == SURFACE_OK)) return;
    if (app_controller_durable_target(c)) {
        if (message && *message && app_controller_can_queue(c))
            start_outbox(c, message, agent, FALSE, FALSE);
        return;
    }
    if (c->quitting || c->state != APP_READY || !c->session || !message || !*message ||
        app_controller_busy(c) || !app_controller_allows(c, "agent")) return;
    c->submitting = TRUE;
    clear_reasoning(c);
    metiq_chat_preview_clear(&c->preview);
    g_free(c->run_status);
    c->run_status = g_strdup("Sending…");
    g_autoptr(json_t) params = json_pack("{s:s,s:s,s:b}", "session_id", c->session, "message", message,
                                        "deliver", 0);
    if (agent) json_object_set_new(params, "agent_id", json_string(agent));
    change(c, APP_CHAT, NULL);
    call(c, SEND, params);
}

void app_controller_abort(AppController *c)
{
    if (c->quitting || c->state != APP_READY || !c->session || c->aborting || !app_controller_busy(c) ||
        !app_controller_allows(c, "chat.abort")) return;
    c->aborting = TRUE;
    g_autoptr(json_t) params = json_pack("{s:s}", "session_id", c->session);
    call(c, ABORT, params);
}

void app_controller_diagnostics(AppController *c) { read_model(c, STATUS); }
void app_controller_refresh_sessions(AppController *c) { invalidate(c, SESSIONS); }
const json_t *app_controller_scopes(AppController *c)
{
    return c ? json_object_get(json_object_get(c->hello, "auth"), "scopes") : NULL;
}

static json_t *pending_prompt(AppController *c, AppFence fence, Operation op, const char *id)
{
    if (!current(c, fence, TRUE) || c->state != APP_READY || c->reads[op].pending) return NULL;
    size_t i;
    json_t *row;
    json_array_foreach(c->reads[op].value, i, row)
        if (!g_strcmp0(app_string(row, "id"), id) &&
            json_integer_value(json_object_get(row, "expiresAtMs")) > g_get_real_time()/1000)
            return row;
    return NULL;
}

static void decide(AppController *c, Operation op, Operation read, json_t *params)
{
    if (c->deciding[op == ANSWER]) return;
    c->deciding[op == ANSWER] = TRUE;
    g_clear_pointer(&c->reads[read].value, json_decref);
    change(c, changes[read], NULL);
    call(c, op, params);
}

void app_controller_approve(AppController *c, AppFence fence, const char *id, const char *decision)
{
    if (!current(c, fence, TRUE)) return;
    json_t *row = pending_prompt(c, fence, APPROVALS, id);
    if (!row || !app_contains(json_object_get(row, "allowedDecisions"), decision) ||
        !app_controller_allows(c, "exec.approval.resolve")) {
        invalidate(c, APPROVALS);
        return;
    }
    g_autoptr(json_t) params = json_pack("{s:s,s:s}", "id", id, "decision", decision);
    decide(c, DECIDE, APPROVALS, params);
}

void app_controller_answer(AppController *c, AppFence fence, const char *id, json_t *answers)
{
    if (!current(c, fence, TRUE)) return;
    if (!pending_prompt(c, fence, QUESTIONS, id) || !app_controller_allows(c, "question.resolve")) {
        invalidate(c, QUESTIONS);
        return;
    }
    g_autoptr(json_t) params = json_pack("{s:s,s:{s:O}}", "id", id, "answers", "answers", answers);
    decide(c, ANSWER, QUESTIONS, params);
}

const char *app_controller_endpoint(AppController *c) { return c ? app_string(c->profile, "endpoint") : NULL; }

gboolean app_controller_is_local(AppController *c)
{
    return c && !g_strcmp0(app_string(c->profile, "transport"), "local");
}

AppFence app_controller_fence(AppController *c) { return c->fence; }
AppState app_controller_state(AppController *c) { return c->state; }
const char *app_controller_state_detail(AppController *c) { return c->state_detail; }
const json_t *app_controller_hello(AppController *c) { return c->hello; }
const json_t *app_controller_mcp_apps(AppController *c) { return c ? c->mcp_apps : NULL; }

void app_controller_disconnect(AppController *c)
{
    if (c->quitting || c->device_delete) return;
    g_autofree char *saved_device = g_strdup(c->offline_device);
    reset_wire(c, FALSE);
    drop_client(c);
    c->offline_device = g_steal_pointer(&saved_device);
    state(c, APP_DISCONNECTED, "Disconnected from the daemon");
    app_controller_edit(c, EDIT_REVIEW, NULL, NULL, NULL);
}

void app_controller_network_changed(AppController *c)
{
    if (!c->quitting && c->client && !c->pairing)
        metiq_client_reset_backoff(c->client);
}
const char *app_controller_session(AppController *c) { return c->session; }
const json_t *app_controller_tools(AppController *c) { return c ? c->tools : NULL; }
const char *app_controller_reasoning(AppController *c) { return c ? c->reasoning : NULL; }
const char *app_controller_steering_run(AppController *c)
{
    if (!c || c->state != APP_READY || !c->session) return NULL;
    if (c->preview.run && !c->preview.terminal) return c->preview.run;
    const char *run = app_string(json_object_get(c->history.latest, "inFlightRun"), "runId");
    return run && !g_queue_find_custom(&c->terminal_runs, run, (GCompareFunc)g_strcmp0) ? run : NULL;
}
const char *app_controller_run_status(AppController *c) { return c->run_status; }
gboolean app_controller_busy(AppController *c)
{
    return c->submitting || c->accepted || c->daemon_busy ||
           (c->preview.run && !c->preview.terminal);
}
const MetiqChatPreview *app_controller_preview(AppController *c) { return &c->preview; }
const json_t *app_controller_messages(AppController *c) { return c->messages; }
gboolean app_controller_saved(AppController *c) { return c && (c->sessions_saved || c->history_saved); }
gboolean app_controller_has_older(AppController *c) { return c && c->state == APP_READY && c->history.before; }
void app_controller_load_older(AppController *c)
{
    if (!app_controller_has_older(c) || c->reads[HISTORY].pending || !app_controller_allows(c, methods[HISTORY])) return;
    g_autoptr(json_t) params = json_pack("{s:s,s:s,s:i}", "sessionKey", c->session, "beforeCursor", c->history.before, "limit", 100);
    c->reads[HISTORY].pending = TRUE;
    call(c, HISTORY, params);
}
const json_t *app_controller_approvals(AppController *c) { return c->reads[APPROVALS].value; }
const json_t *app_controller_questions(AppController *c) { return c->reads[QUESTIONS].value; }
void app_controller_navigation_only(AppController *c, gboolean enabled) { c->navigation_only = enabled; }
gboolean app_controller_sessions_current(AppController *c) { return c && c->sessions_reconciled; }

const json_t *app_controller_sessions(AppController *c) { return c->reads[SESSIONS].value; }
const json_t *app_controller_status(AppController *c) { return c->reads[STATUS].value; }

const MetiqDesktopFeatureRule *app_surface_feature(const char *feature)
{
    for (guint i = 0; i < G_N_ELEMENTS(metiq_desktop_features); i++)
        if (!strcmp(metiq_desktop_features[i].id, feature)) return &metiq_desktop_features[i];
    return NULL;
}

/* Compare valid SemVer core and prerelease identifiers. Build metadata does
 * not affect precedence. The generated minimum is itself a valid SemVer. */
static gboolean surface_build_at_least(const char *actual, const char *minimum)
{
    if (!actual || !*actual) return FALSE;
    if (*actual == 'v') actual++;
    if (*minimum == 'v') minimum++;
    static const char *pattern = "^(0|[1-9][0-9]*)\\.(0|[1-9][0-9]*)\\.(0|[1-9][0-9]*)"
        "(?:-([0-9A-Za-z-]+(?:\\.[0-9A-Za-z-]+)*))?(?:\\+[0-9A-Za-z-]+(?:\\.[0-9A-Za-z-]+)*)?$";
    g_autoptr(GRegex) regex = g_regex_new(pattern, G_REGEX_DOLLAR_ENDONLY, 0, NULL);
    g_autoptr(GMatchInfo) have = NULL, need = NULL;
    if (!g_regex_match(regex, actual, 0, &have) || !g_regex_match(regex, minimum, 0, &need)) return FALSE;
    for (guint i = 1; i <= 3; i++) {
        g_autofree char *a = g_match_info_fetch(have, i), *b = g_match_info_fetch(need, i);
        if (strlen(a) != strlen(b)) return strlen(a) > strlen(b);
        if (strcmp(a, b)) return strcmp(a, b) > 0;
    }
    g_autofree char *a_pre = g_match_info_fetch(have, 4), *b_pre = g_match_info_fetch(need, 4);
    if (!*a_pre || !*b_pre) return !*a_pre;
    g_auto(GStrv) a_ids = g_strsplit(a_pre, ".", -1), b_ids = g_strsplit(b_pre, ".", -1);
    for (guint i = 0; a_ids[i] && b_ids[i]; i++) {
        const char *a = a_ids[i], *b = b_ids[i];
        if (!strcmp(a, b)) continue;
        gboolean an = strspn(a, "0123456789") == strlen(a), bn = strspn(b, "0123456789") == strlen(b);
        if (an != bn) return bn;
        if (an && strlen(a) != strlen(b)) return strlen(a) > strlen(b);
        return strcmp(a, b) > 0;
    }
    return g_strv_length(a_ids) >= g_strv_length(b_ids);
}

SurfaceStatus app_surface_hello_gate(const json_t *hello, const MetiqDesktopFeatureRule *rule)
{
    if (!rule || !rule->minimum_daemon_build || rule->linux_exception ||
        strcmp(rule->grant_predicate, "operator"))
        return SURFACE_UNAVAILABLE;
    if (!surface_build_at_least(app_string(json_object_get(hello, "server"), "version"), rule->minimum_daemon_build))
        return SURFACE_UNAVAILABLE;
    const json_t *features = json_object_get(hello, "features");
    for (guint i = 0; rule->methods[i]; i++)
        if (!app_contains(json_object_get(features, "methods"), rule->methods[i])) return SURFACE_UNAVAILABLE;
    for (guint i = 0; rule->events[i]; i++)
        if (!app_contains(json_object_get(features, "events"), rule->events[i])) return SURFACE_UNAVAILABLE;
    const json_t *auth = json_object_get(hello, "auth");
    if (g_strcmp0(app_string(auth, "role"), "operator")) return SURFACE_DENIED;
    const json_t *scopes = json_object_get(auth, "scopes");
    for (guint i = 0; rule->all_scopes[i]; i++) {
        const char *scope = rule->all_scopes[i];
        if (!app_contains(scopes, scope) && !app_contains(scopes, "operator.admin") &&
            (strcmp(scope, "operator.read") || !app_contains(scopes, "operator.write"))) return SURFACE_DENIED;
    }
    for (guint i = 0; rule->methods[i]; i++)
        if (!hello_allows(hello, rule->methods[i])) return SURFACE_DENIED;
    return SURFACE_OK;
}

SurfaceStatus app_surface_gate(AppController *c, const MetiqDesktopFeatureRule *rule)
{
    if (!c || (c->state != APP_READY && c->state != APP_LOADING && c->state != APP_RECONNECTING))
        return SURFACE_UNAVAILABLE;
    return app_surface_hello_gate(c->hello, rule);
}

typedef struct {
    Ticket *ticket;
    SurfaceReply reply;
    gpointer data;
    gboolean run;
} SurfaceTicket;

static void surface_reply(json_t *envelope, const GError *error, gpointer data)
{
    g_autofree SurfaceTicket *request = data;
    Ticket *t = request->ticket;
    AppController *c = t->app;
    SurfaceStatus status = SURFACE_STALE;
    const json_t *payload = NULL;
    if (current(c, t->fence, FALSE)) {
        if (request->run) c->routine_running = FALSE;
        const json_t *remote = json_object_get(envelope, "error");
        const char *code = app_string(remote, "code");
        const char *reason = app_string(json_object_get(remote, "details"), "code");
        if (control_acl_required(envelope)) {
            status = SURFACE_DENIED;
            change(c, APP_NOTICE, control_acl_notice);
        } else if (g_error_matches(error, METIQ_ERROR, METIQ_ERROR_SCOPE) ||
            g_error_matches(error, METIQ_ERROR, METIQ_ERROR_AUTH) ||
            !g_strcmp0(code, "FORBIDDEN") || !g_strcmp0(code, "UNAUTHORIZED") ||
            !g_strcmp0(code, "NOT_LINKED") || !g_strcmp0(code, "NOT_PAIRED") ||
            !g_strcmp0(reason, "METHOD_SCOPE_REQUIRED") || !g_strcmp0(reason, "METHOD_ROLE_DENIED") ||
            !g_strcmp0(reason, "OPERATOR_ROLE_DENIED")) status = SURFACE_DENIED;
        else if (!error && json_is_true(json_object_get(envelope, "ok")) &&
                 (payload = json_object_get(envelope, "payload"))) status = SURFACE_OK;
        else if (!g_strcmp0(code, "INVALID_REQUEST") && !g_strcmp0(reason, "MEMORY_CURSOR_STALE"))
            status = SURFACE_CURSOR_STALE;
        else if (!g_strcmp0(code, "INVALID_REQUEST") &&
                 (!g_strcmp0(app_string(json_object_get(remote, "details"), "resource"), "config") ||
                  g_str_has_prefix(app_string(json_object_get(remote, "details"), "resource") ?: "", "task:") ||
                  g_str_has_prefix(app_string(json_object_get(remote, "details"), "resource") ?: "", "subagent:"))) status = SURFACE_CONFLICT;
        else if (!error && code && json_is_false(json_object_get(envelope, "ok"))) status = SURFACE_REJECTED;
        else status = SURFACE_FAILED;
    }
    request->reply(status, payload, request->data);
    done(t);
}

static void surface_real_reply(GObject *source, GAsyncResult *result, gpointer data)
{
    g_autoptr(GError) error = NULL;
    g_autoptr(json_t) reply = metiq_client_call_finish(METIQ_CLIENT(source), result, &error);
    surface_reply(reply, error, data);
}

typedef struct { AppController *c; AppFence fence; SurfaceReply reply; gpointer data; } RestartRequest;

static void restart_result(SurfaceStatus status, const json_t *payload, gpointer data)
{
    g_autofree RestartRequest *r = data;
    AppController *c = r->c;
    if (current(c, r->fence, FALSE)) {
        if (status == SURFACE_OK && json_is_true(json_object_get(payload, "scheduled")))
            c->restart_pending = FALSE;
        else if (status == SURFACE_DENIED || status == SURFACE_UNAVAILABLE || status == SURFACE_REJECTED) {
            c->restart_barrier.paused = c->restart_barrier.confirmed = FALSE;
            app_controller_refresh_outbox(c);
        } else if (status == SURFACE_OK) status = SURFACE_FAILED;
    }
    r->reply(status, payload, r->data);
}

void app_restart_barrier_drained(AppRestartBarrier *barrier)
{
    GSourceFunc ready = barrier->ready;
    barrier->ready = NULL;
    if (ready) ready(barrier->data);
}

gboolean app_restart_barrier_pause(AppRestartBarrier *barrier)
{
    if (barrier->paused || barrier->ready) return FALSE;
    barrier->paused = TRUE;
    return TRUE;
}

gboolean app_restart_barrier_cancel(AppRestartBarrier *barrier)
{
    if (!barrier->paused || barrier->confirmed) return FALSE;
    barrier->paused = FALSE;
    return TRUE;
}

gboolean app_restart_barrier_confirm(AppRestartBarrier *barrier, gboolean draining, GSourceFunc ready, gpointer data)
{
    if (!barrier->paused || barrier->confirmed) return FALSE;
    barrier->confirmed = TRUE;
    barrier->ready = ready;
    barrier->data = data;
    if (!draining) app_restart_barrier_drained(barrier);
    return TRUE;
}

static gboolean issue_restart(gpointer data)
{
    AppController *c = data;
    RestartRequest *r = g_new(RestartRequest, 1);
    *r = (RestartRequest){c, c->restart_fence, c->restart_reply, c->restart_data};
    c->restart_reply = NULL;
    if (!current(c, r->fence, FALSE)) { restart_result(SURFACE_STALE, NULL, r); return G_SOURCE_REMOVE; }
    g_autoptr(json_t) params = json_object();
    app_surface_call(c, app_surface_feature(METIQ_DESKTOP_FEATURE_deferred_restart),
                     METIQ_DESKTOP_METHOD_gateway_restart_request, params, restart_result, r);
    return G_SOURCE_REMOVE;
}

gboolean app_controller_restart_pending(AppController *c) { return c && c->restart_pending; }
void app_controller_mark_restart_pending(AppController *c) { c->restart_pending = TRUE; }
gboolean app_controller_pause_for_restart(AppController *c, AppFence fence)
{
    return c && current(c, fence, FALSE) && app_restart_barrier_pause(&c->restart_barrier);
}

void app_controller_cancel_restart(AppController *c, AppFence fence)
{
    if (c && current(c, fence, FALSE) && app_restart_barrier_cancel(&c->restart_barrier))
        app_controller_refresh_outbox(c);
}

void app_controller_restart_after_preflight(AppController *c, AppFence fence, SurfaceReply reply, gpointer data)
{
    if (!c || !current(c, fence, FALSE) || !c->restart_barrier.paused || c->restart_barrier.confirmed) {
        reply(SURFACE_STALE, NULL, data);
        return;
    }
    c->restart_fence = fence;
    c->restart_reply = reply;
    c->restart_data = data;
    app_restart_barrier_confirm(&c->restart_barrier, c->outbox_running, issue_restart, c);
}

void app_surface_call(AppController *c, const MetiqDesktopFeatureRule *rule, const char *method,
                      json_t *params, SurfaceReply reply, gpointer data)
{
    app_surface_call_cancellable(c, rule, method, params, NULL, reply, data);
}

static void surface_issue(AppController *, const char *, json_t *, GCancellable *, SurfaceReply, gpointer);

/* For surfaces whose contract is advertised per method without a build floor. */
void app_surface_call_advertised(AppController *c, const char *method, json_t *params, GCancellable *cancel,
                                 SurfaceReply reply, gpointer data)
{
    if (!c || c->state != APP_READY || !app_controller_allows(c, method)) {
        reply(SURFACE_UNAVAILABLE, NULL, data);
        return;
    }
    surface_issue(c, method, params, cancel, reply, data);
}

void app_surface_call_cancellable(AppController *c, const MetiqDesktopFeatureRule *rule, const char *method,
                                  json_t *params, GCancellable *cancel, SurfaceReply reply, gpointer data)
{
    SurfaceStatus status = app_surface_gate(c, rule);
    if (status != SURFACE_OK || c->state != APP_READY ||
        !g_strv_contains((const gchar *const *)rule->methods, method)) {
        reply(status == SURFACE_OK ? SURFACE_UNAVAILABLE : status, NULL, data);
        return;
    }
    surface_issue(c, method, params, cancel, reply, data);
}

static void surface_issue(AppController *c, const char *method, json_t *params, GCancellable *cancel,
                          SurfaceReply reply, gpointer data)
{
    gboolean run = !strcmp(method, METIQ_DESKTOP_METHOD_cron_run);
    if (run && c->routine_running) { reply(SURFACE_FAILED, NULL, data); return; }
    if (run) c->routine_running = TRUE;
    SurfaceTicket *request = g_new(SurfaceTicket, 1);
    *request = (SurfaceTicket){ticket(c, 0), reply, data, run};
    if (!cancel) cancel = c->connection;
    if (c->fake_call)
        c->fake_call(c->fake, c->fence.generation, method, params, cancel, surface_reply, request);
    else
        metiq_client_call_async(c->client, c->fence.generation, method, params, cancel,
                                surface_real_reply, request);
}
