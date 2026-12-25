#pragma once

#include <gtk/gtk.h>

/* Transfer floating. The view receives only the connected identity's npub. */
GtkWidget *app_signer_identity_new(const char *npub);
