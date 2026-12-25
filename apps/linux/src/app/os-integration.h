#pragma once
#include "controller.h"

typedef struct AppOSIntegration AppOSIntegration;
typedef void (*AppOSRestore)(gpointer);
gboolean app_os_local(const char *feature);
gboolean app_os_can_open(AppController *, const char *feature);
gboolean app_os_route(GVariant *, const char **profile, const char **section, const char **session);
AppOSIntegration *app_os_new(GApplication *, AppOSRestore, gpointer);
void app_os_free(AppOSIntegration *);
gboolean app_os_has_tray(AppOSIntegration *);
void app_os_wake_listening(AppOSIntegration *, gboolean);
void app_os_update(AppOSIntegration *, AppController *, const char *profile, AppChange,
                   gboolean foreground, gboolean read_failed);
