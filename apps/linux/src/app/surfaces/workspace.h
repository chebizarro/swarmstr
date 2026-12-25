#pragma once
#include <adwaita.h>
#include "../controller.h"

GtkWidget *terminal_workspace_new(void);
void terminal_workspace_bind(GtkWidget *, const json_t *profile, MetiqVault *, AppController *);
void terminal_workspace_stop(GtkWidget *);

typedef void (*TerminalRender)(const guint8 *, gsize, gpointer);
gboolean terminal_replay_feed(guint64 *end, guint64 offset, const guint8 *, gsize,
    TerminalRender, gpointer, gboolean *gap);
