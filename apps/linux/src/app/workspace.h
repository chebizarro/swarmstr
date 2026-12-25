#pragma once
#include <adwaita.h>
#include "contexts.h"
#include "os-integration.h"
#include "desktop-entry.h"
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
    GlobalShortcut *shortcut, *talk_shortcut;
    gboolean quitting, held, launch_hidden, launch_link;
    gchar *selected_path, *selected_id;
#ifdef METIQ_HAVE_PORTAL
    XdpPortal *portal;
    GCancellable *portal_cancel;
    gboolean portal_pending;
#endif
    int exit_status;
} Desktop;

void workspace_open(Desktop *);
void workspace_open_link(Desktop *, const char *);
void workspace_free(WorkspaceWindow *);
void workspace_install_actions(Desktop *);
