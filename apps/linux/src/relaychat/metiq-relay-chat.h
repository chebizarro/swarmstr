#pragma once

#include <gio/gio.h>
#include <nostr-event.h>

G_BEGIN_DECLS

#define METIQ_TYPE_RELAY_CHAT (metiq_relay_chat_get_type())
G_DECLARE_FINAL_TYPE(MetiqRelayChat, metiq_relay_chat, METIQ, RELAY_CHAT, GObject)

/* Local or external NIP-55L/NIP-46 custody. No long-lived secret enters
 * relay chat. Operations run on the client's owning context and must not
 * reenter it. Adapters must bound any blocking signer request. The sign
 * operation may populate only id and sig. Outputs use malloc/free. */
typedef struct {
    gboolean (*sign)(gpointer, NostrEvent *);
    gboolean (*encrypt)(gpointer, const char *peer, const char *text, char **ciphertext);
    gboolean (*decrypt)(gpointer, const char *peer, const char *ciphertext,
                        guint8 **plaintext, gsize *length);
    gpointer data;
} MetiqRelaySigner;

typedef enum {
    METIQ_RELAY_BACKFILL, METIQ_RELAY_LIVE,
    METIQ_RELAY_AUTH_REJECTED, METIQ_RELAY_CLOSED, METIQ_RELAY_OFFLINE,
    METIQ_RELAY_INELIGIBLE, METIQ_RELAY_PUBLISH_OK, METIQ_RELAY_PUBLISH_REJECTED,
    METIQ_RELAY_PUBLISH_UNKNOWN
} MetiqRelayNotice;

typedef struct {
    const char *message_id, *run_id, *state, *text;
    guint64 seq;
    gboolean backfill;
} MetiqRelayRun;

typedef struct {
    void (*notice)(MetiqRelayChat *, MetiqRelayNotice, const char *relay,
                   const char *message_id, const char *reason, const char *closed_parameter_json,
                   gpointer);
    void (*run)(MetiqRelayChat *, const MetiqRelayRun *, gpointer);
    gpointer data;
} MetiqRelayCallbacks;

/* One paired daemon/session. Copy on construction except callback and signer
 * userdata, which the caller keeps alive until the last client reference.
 * Call only on the constructing thread with the same thread-default context.
 * Callbacks borrow their arguments and may send/stop; stop before unref.
 * Returns NULL while the provisional kind registration gate is closed. */
MetiqRelayChat *metiq_relay_chat_new(const char *self, const char *daemon, const char *session,
                                    const char *const *approved_relays,
                                    const MetiqRelaySigner *, const MetiqRelayCallbacks *,
                                    GError **);
/* Single-use; initial discovery finishes on each relay's EOSE or failure. */
void metiq_relay_chat_start(MetiqRelayChat *);
void metiq_relay_chat_stop(MetiqRelayChat *);
/* Generates a fresh message ID only when an authorized subscription exists.
 * Returns that allocated ID, or NULL if nothing was sent. No automatic replay.
 * Publish OK does not establish daemon admission; only a verified run does. */
char *metiq_relay_chat_send(MetiqRelayChat *, const char *text, GError **);

G_END_DECLS
