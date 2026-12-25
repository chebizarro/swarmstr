#pragma once
#include <adwaita.h>
#include "../controller.h"

typedef void (*TenancyCreated)(const char *key, const char *agent, gpointer data);
GtkWidget *tenancy_page_new(TenancyCreated created, gpointer data);
void tenancy_bind(GtkWidget *, AppController *, guint64 epoch);
