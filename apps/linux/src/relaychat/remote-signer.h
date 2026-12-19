#pragma once
#include "metiq-signer.h"

MetiqRemote *remote_new(const char *, gboolean invite, char **uri, GError **);
void remote_free(MetiqRemote *);
char *remote_pair(MetiqRemote *, GCancellable *, MetiqSignerAuth, gpointer, GError **);
char *remote_call(MetiqRemote *, const char *method, const char *a, const char *b);
