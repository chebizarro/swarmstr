#pragma once
#include "metiq-client.h"

G_BEGIN_DECLS

#define METIQ_TYPE_NODE (metiq_node_get_type())
G_DECLARE_FINAL_TYPE(MetiqNode, metiq_node, METIQ, NODE, GObject)

/* Trusted cooperative adapter, called on a worker thread. Return an owned MIME
 * string after writing to staging, or NULL with no error for no artifact.
 * Check cancellation during work. args is borrowed and immutable. */
typedef gchar *(*MetiqNodeCapture)(const json_t *args, const gchar *staging,
                                   GCancellable *, gpointer, GError **);
typedef struct {
    const gchar *capability, *command;
    MetiqNodeCapture capture;
} MetiqNodeAdapter;
/* Probe the session's interactive Screenshot portal before advertising. This
 * does not request permission; the portal handles consent on each capture.
 * May block on D-Bus; call off the UI thread. */
gboolean metiq_node_portal_screenshot_adapter(MetiqNodeAdapter *, GCancellable *, GError **);

typedef gboolean (*MetiqNodeConsent)(const gchar *command, gpointer);

/* One node-only connection. Uses the vault's approved node device token.
 * The caller supplies the ID of the paired vault key. The allowlist is local;
 * consent is rechecked on the owning context for every new invocation.
 * Adapter data is shared with its worker and owned until all callbacks drain. */
MetiqNode *metiq_node_new(const MetiqClientOptions *, MetiqVault *, const gchar *node_id,
    const MetiqNodeAdapter *, gsize count, const gchar * const *allowlist,
    MetiqNodeConsent, gpointer data, GDestroyNotify, GError **);
void metiq_node_start_async(MetiqNode *, GCancellable *, GAsyncReadyCallback, gpointer);
gboolean metiq_node_start_finish(MetiqNode *, GAsyncResult *, GError **);
void metiq_node_quit_async(MetiqNode *, GAsyncReadyCallback, gpointer);
gboolean metiq_node_quit_finish(MetiqNode *, GAsyncResult *, GError **);

G_END_DECLS
