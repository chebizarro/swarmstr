#pragma once
#include "../controller.h"
#include <adwaita.h>

GtkWidget *capabilities_page_new(void);
void capabilities_bind(GtkWidget *, AppController *);
GtkWidget *mcp_apps_new(void);
void mcp_apps_bind(GtkWidget *, AppController *);
gboolean capabilities_authorization_url(const char *candidate, const char *descriptor);
