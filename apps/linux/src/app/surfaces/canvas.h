#pragma once
#include "controller.h"
#include <gtk/gtk.h>

GtkWidget *canvas_library_new(void);
void canvas_library_bind(GtkWidget *, AppController *, AppChange);
GtkWidget *canvas_document_new(AppController *, const char *id);
GtkWidget *canvas_board_html(AppController *, const json_t *widget);
GtkWidget *canvas_static_html(const char *html);
gboolean canvas_html_mime(const char *mime);
