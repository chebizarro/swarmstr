#pragma once
#include "metiq-node.h"

G_BEGIN_DECLS
/* Built only with PipeWire. Probe off the UI thread; neither probe asks for
 * permission. Supply at most one screen.capture adapter (ScreenCast or Screenshot). */
gboolean metiq_node_portal_camera_adapter(MetiqNodeAdapter *, GCancellable *, GError **);
gboolean metiq_node_portal_screencast_adapter(MetiqNodeAdapter *, GCancellable *, GError **);
G_END_DECLS
