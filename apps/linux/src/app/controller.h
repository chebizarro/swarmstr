#pragma once
#include "trust.h"
#include "desktop-store.h"
#include "desktop-features.generated.h"

typedef struct AppController AppController;
typedef enum {
    APP_DISCONNECTED, APP_LOADING, APP_PAIRING, APP_READY, APP_RECONNECTING,
    APP_DENIED, APP_UNSUPPORTED, APP_LOCKED, APP_UNPAIRED, APP_FAILED, APP_STOPPED
} AppState;
typedef enum {
    APP_STATE, APP_SESSIONS, APP_CHAT, APP_HISTORY, APP_APPROVALS, APP_QUESTIONS, APP_STATUS, APP_NOTICE, APP_PAIRED, APP_CONNECTIONS, APP_ROUTINES_CHANGED, APP_HEALTH_CHANGED, APP_OUTBOX_COMMITTED, APP_OUTBOX_COPY, APP_CONFIG_CHANGED, APP_INBOX_CHANGED, APP_MCP_APPS, APP_TASKS_CHANGED, APP_PENDING_EDITS, APP_CANVAS_CHANGED, APP_MEMORY_CHANGED, APP_MEMORY_SYNC_PAIRING
} AppChange;
typedef struct {
    guint64 owner, generation, selection;
} AppFence;
typedef void (*AppChanged)(AppController *, AppChange, const char *notice, gpointer);

/* RPC seam. The production path uses MetiqClient; tests can control replies
 * and events independently without a socket or desktop session. */
typedef void (*AppReply)(json_t *envelope, const GError *error, gpointer);
typedef void (*AppCall)(gpointer, guint64, const char *, json_t *, GCancellable *,
                         AppReply, gpointer);

void app_controller_navigation_only(AppController *, gboolean);
gboolean app_controller_sessions_current(AppController *);
AppController *app_controller_new(MetiqVault *, AppChanged, gpointer);
AppController *app_controller_new_fake(AppCall, gpointer, AppChanged, gpointer);
void app_controller_free(AppController *);
void app_controller_connect(AppController *, const json_t *profile, json_t *auth, gboolean create);
void app_controller_pair(AppController *, const json_t *profile, json_t *auth, MetiqProfileStore *);
void app_controller_quit(AppController *);
void app_controller_disconnect(AppController *);
void app_controller_network_changed(AppController *);
const char *app_controller_state_detail(AppController *);
const json_t *app_controller_hello(AppController *);
const json_t *app_controller_mcp_apps(AppController *);
/* Borrowed only during the APP_MEMORY_SYNC_PAIRING callback. */
const json_t *app_controller_memory_sync_event(AppController *);
gboolean app_controller_memory_sync_pairing_allowed(AppController *);
void app_controller_delete_device(AppController *, const json_t *profile, GAsyncReadyCallback, gpointer);
void app_controller_select(AppController *, const char *session);
gboolean app_outbox_supported(gboolean enabled, gboolean submit, gboolean status);
gboolean app_controller_offline_storage(AppController *);
gboolean app_controller_uses_outbox(AppController *);
gboolean app_controller_durable_target(AppController *);
gboolean app_controller_can_queue(AppController *);
void app_controller_pair_storage_choice(AppController *, gboolean);
const GPtrArray *app_controller_outbox_rows(AppController *);
gboolean app_controller_outbox_busy(AppController *);
void app_controller_outbox_action(AppController *, const char *id, MetiqOutboxAction, const char *text);
void app_controller_refresh_outbox(AppController *);
void app_controller_set_offline_storage(AppController *, gboolean);
void app_controller_send(AppController *, const char *message, const char *agent);
void app_controller_refresh_sessions(AppController *);
const json_t *app_controller_scopes(AppController *);
void app_controller_abort(AppController *);
void app_controller_diagnostics(AppController *);
void app_controller_approve(AppController *, AppFence, const char *id, const char *decision);
void app_controller_answer(AppController *, AppFence, const char *id, json_t *answers);
void app_controller_fake_ready(AppController *, guint64, json_t *hello);
void app_controller_event(AppController *, guint64, const json_t *event);

gboolean app_controller_is_local(AppController *);
const char *app_controller_endpoint(AppController *);
AppFence app_controller_fence(AppController *);
AppState app_controller_state(AppController *);
const char *app_controller_session(AppController *);
const json_t *app_controller_tools(AppController *);
const char *app_controller_reasoning(AppController *);
const char *app_controller_steering_run(AppController *);
const char *app_controller_run_status(AppController *);
gboolean app_controller_busy(AppController *);
gboolean app_controller_allows(AppController *, const char *method);
const MetiqChatPreview *app_controller_preview(AppController *);
const json_t *app_controller_messages(AppController *);
gboolean app_controller_saved(AppController *);
gboolean app_controller_has_older(AppController *);
void app_controller_load_older(AppController *);
const json_t *app_controller_approvals(AppController *);
const json_t *app_controller_questions(AppController *);
const json_t *app_controller_sessions(AppController *);
const json_t *app_controller_status(AppController *);

gboolean app_controller_connection_feature(AppController *, const char *feature);
const json_t *app_controller_connection_snapshot(AppController *, const char *method);
gboolean app_connection_destructive(const char *method);
gboolean app_controller_connection_action(AppController *, AppFence, const char *feature,
    const char *method, json_t *, gboolean confirmed, const char *refresh, AppReply, gpointer);
typedef enum { SURFACE_OK, SURFACE_UNAVAILABLE, SURFACE_DENIED, SURFACE_FAILED, SURFACE_STALE, SURFACE_CONFLICT, SURFACE_REJECTED, SURFACE_CURSOR_STALE } SurfaceStatus;
typedef void (*SurfaceReply)(SurfaceStatus, const json_t *, gpointer);
typedef enum { EDIT_REVIEW, EDIT_STAGE, EDIT_APPLY, EDIT_REVISE, EDIT_SNAPSHOT_READ, EDIT_SNAPSHOT_SAVE } AppEditAction;
void app_controller_edit(AppController *, AppEditAction, json_t *, SurfaceReply, gpointer);
const json_t *app_controller_pending_rows(AppController *);
gboolean app_controller_claim_pending_review(AppController *);
gboolean app_controller_offline_editor(AppController *);
guint64 app_controller_offline_edit_epoch(AppController *);
void app_controller_save_task(AppController *, json_t *task, json_t *changes, SurfaceReply, gpointer);
const MetiqDesktopFeatureRule *app_surface_feature(const char *);
SurfaceStatus app_surface_hello_gate(const json_t *, const MetiqDesktopFeatureRule *);
SurfaceStatus app_surface_gate(AppController *, const MetiqDesktopFeatureRule *);
void app_surface_call_advertised(AppController *, const char *, json_t *, GCancellable *, SurfaceReply, gpointer);
void app_surface_call(AppController *, const MetiqDesktopFeatureRule *, const char *,
                      json_t *, SurfaceReply, gpointer);
void app_surface_call_cancellable(AppController *, const MetiqDesktopFeatureRule *, const char *,
                                  json_t *, GCancellable *, SurfaceReply, gpointer);
typedef struct { gboolean paused, confirmed; GSourceFunc ready; gpointer data; } AppRestartBarrier;
gboolean app_restart_barrier_pause(AppRestartBarrier *);
gboolean app_restart_barrier_cancel(AppRestartBarrier *);
gboolean app_restart_barrier_confirm(AppRestartBarrier *, gboolean draining, GSourceFunc ready, gpointer);
void app_restart_barrier_drained(AppRestartBarrier *);
gboolean app_controller_restart_pending(AppController *);
void app_controller_mark_restart_pending(AppController *);
gboolean app_controller_pause_for_restart(AppController *, AppFence);
void app_controller_cancel_restart(AppController *, AppFence);
void app_controller_restart_after_preflight(AppController *, AppFence, SurfaceReply, gpointer);
