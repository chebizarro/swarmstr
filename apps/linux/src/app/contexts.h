#pragma once
#include "controller.h"

typedef struct DaemonContext DaemonContext;
typedef struct DaemonContexts DaemonContexts;
typedef void (*DaemonChanged)(DaemonContext *, AppChange, const char *, gpointer);

DaemonContexts *daemon_contexts_new(MetiqVault *, GNetworkMonitor *, DaemonChanged, gpointer);
void daemon_contexts_free(DaemonContexts *);
DaemonContext *daemon_contexts_get(DaemonContexts *, const json_t *, gboolean *created);
json_t *daemon_context_profile(DaemonContext *);
AppController *daemon_context_controller(DaemonContext *);
void daemon_contexts_quit(DaemonContexts *);
gboolean daemon_contexts_stopped(DaemonContexts *);
