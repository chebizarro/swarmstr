#pragma once
#include <gio/gio.h>

typedef struct WakeListener WakeListener;
typedef struct {
    gboolean (*start)(WakeListener *, gpointer);
    void (*stop)(gpointer);
    int (*detect)(GBytes *, gpointer);
    void (*state)(gboolean, gpointer);
    void (*activate)(gpointer);
} WakeOps;

WakeListener *wake_listener_new(const WakeOps *, gpointer);
void wake_listener_free(WakeListener *);
void wake_listener_target(WakeListener *, gconstpointer context, guint64 owner, guint64 generation);
void wake_listener_enabled(WakeListener *, gboolean);
void wake_listener_locked(WakeListener *, gboolean);
void wake_listener_feed(WakeListener *, GBytes *);
void wake_listener_failed(WakeListener *);

typedef struct WakeCapture WakeCapture;
WakeCapture *wake_capture_new(void (*state)(gboolean, gpointer), void (*activate)(gpointer), gpointer);
void wake_capture_free(WakeCapture *);
void wake_capture_target(WakeCapture *, gconstpointer context, guint64 owner, guint64 generation);
void wake_capture_enable(WakeCapture *, gboolean);
gboolean wake_capture_available(void);
