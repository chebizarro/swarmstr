#pragma once

#include <gtk/gtk.h>

#define METIQ_TYPE_WEB_COMPONENT_HOST (metiq_web_component_host_get_type())
G_DECLARE_FINAL_TYPE(MetiqWebComponentHost, metiq_web_component_host, METIQ, WEB_COMPONENT_HOST, GtkBox)

gboolean metiq_web_component_engine_available(void);

/* Returns a widget owned by its native parent (or NULL without the engine).
 * Accepts only document bytes: no gateway URL, credentials, or bridge. */
GtkWidget *metiq_web_component_new_static(const char *html);
