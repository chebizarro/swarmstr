#pragma once
#include <gtk/gtk.h>
#include "metiq-client.h"

void talk_present(GtkWindow *parent, const json_t *profile, MetiqVault *vault);
void talk_read_aloud(GtkWindow *parent, const json_t *profile, MetiqVault *vault, const char *text);
