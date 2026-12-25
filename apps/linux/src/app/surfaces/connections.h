#pragma once
#include "../controller.h"
#include <adwaita.h>

GtkWidget *connections_page_new(void);
void connections_page_update(GtkWidget *, AppController *, const char *error);
GdkTexture *connections_qr(const char *);
const char *connections_link_value(const json_t *, const char *field);
