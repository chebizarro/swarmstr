#pragma once
#include <gio/gio.h>
#include <sys/types.h>

G_BEGIN_DECLS

#define METIQ_TYPE_SERVICE_CONTROLLER (metiq_service_controller_get_type())
G_DECLARE_FINAL_TYPE(MetiqServiceController, metiq_service_controller, METIQ, SERVICE_CONTROLLER, GObject)

typedef enum {
    METIQ_SERVICE_STATUS, METIQ_SERVICE_INSTALL, METIQ_SERVICE_START,
    METIQ_SERVICE_STOP, METIQ_SERVICE_RESTART, METIQ_SERVICE_UNINSTALL,
    METIQ_SERVICE_N_OPERATIONS
} MetiqServiceOperation;

typedef enum {
    METIQ_SERVICE_OBSERVED, METIQ_SERVICE_RECONCILED, METIQ_SERVICE_UNKNOWN,
    METIQ_SERVICE_UNTRUSTED, METIQ_SERVICE_BUSY, METIQ_SERVICE_CANCELLED
} MetiqServiceOutcome;

typedef struct {
    MetiqServiceOutcome outcome;
    const char *state; /* stable supervisor state, not gateway readiness */
} MetiqServiceResult;

/* Borrowed singleton for the packaged, per-user local instance. */
MetiqServiceController *metiq_service_controller_local(void);
void metiq_service_call(MetiqServiceController *, MetiqServiceOperation,
                        GCancellable *, GAsyncReadyCallback, gpointer);
void metiq_service_install(MetiqServiceController *, gboolean autostart,
                           GCancellable *, GAsyncReadyCallback, gpointer);
MetiqServiceResult metiq_service_finish(MetiqServiceController *, GAsyncResult *);
/* Launches only the packaged helper pair; stdin is the wizard's lease. */
GSubprocess *metiq_service_onboarding_launch(const char *metadata, gboolean *needs_helpers);
gboolean metiq_service_onboarding_install(GCancellable *cancel);

/* Internal fixture constructor; never populated from profile/user input. */
MetiqServiceController *metiq_service_controller_new(const char *helper, uid_t owner,
    const char *cli_pin, const char *daemon_pin, const char *release_identity);

G_END_DECLS
