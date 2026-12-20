#pragma once
#include "metiq-node.h"
#include <gdk-pixbuf/gdk-pixbuf.h>

#define PORTAL "org.freedesktop.portal.Desktop"
#define DESKTOP "/org/freedesktop/portal/desktop"
#define REQUEST "org.freedesktop.portal.Request"

gchar *metiq_portal_owner(GDBusConnection *, GCancellable *, GError **);
gchar *metiq_portal_stage_jpeg(GdkPixbuf *, const gchar *, GCancellable *, GError **);

/* The frame reader takes ownership of the portal fd. node == G_MAXUINT32
 * means discover a camera on this remote; otherwise target the granted stream. */
typedef GdkPixbuf *(*MetiqPortalFrame)(int fd, guint32 node, guint64 serial,
    GMainContext *, GCancellable *, GError **);
gchar *metiq_portal_capture_still(gboolean screen, const json_t *, const gchar *,
    GCancellable *, MetiqPortalFrame, GError **);
gboolean metiq_pipewire_available(GCancellable *, GError **);
GdkPixbuf *metiq_pipewire_frame(int, guint32, guint64, GMainContext *, GCancellable *, GError **);
