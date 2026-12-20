#pragma once
#include <adwaita.h>

void app_signer_present(GtkWindow *, const char *slot);
void app_signer_reset(GtkWindow *);
gboolean app_signer_busy(GtkWindow *);
/* Emitted via the callback once cancelled pairing has drained. */
void app_signer_on_idle(GtkWindow *, GSourceFunc, gpointer);
