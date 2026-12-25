#pragma once
#include <gtk/gtk.h>
#include "metiq-client.h"

void talk_present(GtkWindow *parent, const json_t *profile, MetiqVault *vault);
