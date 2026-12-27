#pragma once
#include <gtk/gtk.h>
#include "../controller.h"

GtkWidget *memory_sync_page(void);
void memory_sync_bind(GtkWidget *, AppController *, gboolean visible);
void memory_sync_event(GtkWidget *, AppController *);
