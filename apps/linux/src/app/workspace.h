#pragma once
#include <adwaita.h>
#include "contexts.h"
#include "os-integration.h"
#ifdef METIQ_HAVE_PORTAL
#include <libportal/portal.h>
#endif

typedef struct WorkspaceWindow WorkspaceWindow;
typedef struct {
    AdwApplication *app;
    DaemonContexts *contexts;
    MetiqProfileStore *store;
    MetiqVault *vault;
    GPtrArray *rows;
    WorkspaceWindow *workspace;
    AppOSIntegration *os;
    gboolean quitting, held, launch_hidden;
    gchar *selected_path, *selected_id;
#ifdef METIQ_HAVE_PORTAL
    XdpPortal *portal;
    GCancellable *portal_cancel;
    gboolean portal_pending;
#endif
    int exit_status;
} Desktop;

void workspace_open(Desktop *);
void workspace_free(WorkspaceWindow *);
void workspace_install_actions(Desktop *);
