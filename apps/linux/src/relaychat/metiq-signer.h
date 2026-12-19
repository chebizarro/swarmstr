#pragma once
#include "metiq-relay-chat.h"

typedef struct MetiqSigner MetiqSigner;
typedef struct MetiqRemote MetiqRemote;
#define METIQ_SIGNER_PERMISSIONS "get_public_key,sign_event:13,nip44_encrypt,nip44_decrypt"

/* Constructors and the synchronous relay-chat adapter may block. Use them off
 * the UI context. The caller owns the signer until relay chat has drained. */
MetiqSigner *metiq_signer_dbus(GCancellable *, GError **);
MetiqSigner *metiq_signer_local(const char *slot, gboolean create, const char *collection,
                               GCancellable *, GError **);
/* Explicit destructive replacement of an existing, readable device Nostr key. */
MetiqSigner *metiq_signer_rotate_local(const char *slot, const char *collection, GCancellable *, GError **);
/* Input is a bunker URI or an explicitly approved relay for a QR invite.
 * The first relay in a bunker URI is used; no implicit relay discovery. */
MetiqSigner *metiq_signer_remote(const char *input, gboolean invite, char **uri, GError **);
typedef void (*MetiqSignerAuth)(const char *url, gpointer);
gboolean metiq_signer_pair(MetiqSigner *, GCancellable *, MetiqSignerAuth, gpointer, GError **);
const char *metiq_signer_pubkey(MetiqSigner *);
char *metiq_signer_npub(MetiqSigner *);
MetiqRelaySigner metiq_signer_adapter(MetiqSigner *);
void metiq_signer_free(MetiqSigner *);
G_DEFINE_AUTOPTR_CLEANUP_FUNC(MetiqSigner, metiq_signer_free)
