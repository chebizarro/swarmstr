#pragma once
#include <adwaita.h>
#include "../controller.h"

GtkWidget *memory_page(void);
gboolean memory_page_available(AppController *);
void memory_page_invalidate(GtkWidget *);
void memory_page_bind(GtkWidget *, AppController *, gboolean active);
