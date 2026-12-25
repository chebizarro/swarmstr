#pragma once
#include "workspace.h"

typedef void (*MetiqOnboardingChoose)(gpointer, json_t *);
void metiq_onboarding_present(GtkWidget *, Desktop *, MetiqOnboardingChoose, gpointer);
