#pragma once

#include <gio/gio.h>
#include <jansson.h>

G_BEGIN_DECLS

#define METIQ_TYPE_CLIENT (metiq_client_get_type())
G_DECLARE_FINAL_TYPE(MetiqClient, metiq_client, METIQ, CLIENT, GObject)
#define METIQ_TYPE_SUBSCRIPTION (metiq_subscription_get_type())
G_DECLARE_FINAL_TYPE(MetiqSubscription, metiq_subscription, METIQ, SUBSCRIPTION, GObject)

#define METIQ_ERROR (metiq_error_quark())
GQuark metiq_error_quark(void);
typedef enum {
    METIQ_ERROR_PROTOCOL, METIQ_ERROR_TRANSPORT, METIQ_ERROR_TRUST,
    METIQ_ERROR_AUTH, METIQ_ERROR_VAULT, METIQ_ERROR_CLOSED,
    METIQ_ERROR_OVERFLOW, METIQ_ERROR_INDETERMINATE, METIQ_ERROR_LIMIT,
    METIQ_ERROR_UNSUPPORTED, METIQ_ERROR_SCOPE, METIQ_ERROR_BUSY, METIQ_ERROR_UNPAIRED,
    METIQ_ERROR_REQUESTS_DENIED
} MetiqError;

typedef struct _MetiqVault MetiqVault;
/* Called on a worker thread. Implementations shared across clients must be thread-safe.
 * load returns a g_free-compatible string, or NULL (missing unless error is set).
 * Slots are "seed" (32 bytes hex) and "device-token". Store must report durability. */
typedef gchar *(*MetiqVaultLoad)(gpointer, const gchar *profile, const gchar *slot,
                                GCancellable *, GError **);
typedef gboolean (*MetiqVaultStore)(gpointer, const gchar *profile, const gchar *slot,
                                    const gchar *value, GCancellable *, GError **);
MetiqVault *metiq_vault_new(MetiqVaultLoad load, MetiqVaultStore store,
                           gpointer data, GDestroyNotify destroy);
MetiqVault *metiq_vault_new_secret_service(void);
/* Explicit collection path, intended for isolated test Secret Services. */
MetiqVault *metiq_vault_new_secret_collection(const gchar *collection_path);
/* SHA-256 of the Ed25519 public key (the gateway device ID). Never creates a key. */
gchar *metiq_vault_device_fingerprint(MetiqVault *, const gchar *binding, GCancellable *, GError **);
/* Secret Service only; caller must first drain clients using this binding.
 * Local deletion does not revoke the daemon-side device registration. */
gboolean metiq_vault_delete_device(MetiqVault *, const gchar *binding, GCancellable *, GError **);
MetiqVault *metiq_vault_ref(MetiqVault *vault);
void metiq_vault_unref(MetiqVault *vault);
G_DEFINE_AUTOPTR_CLEANUP_FUNC(MetiqVault, metiq_vault_unref)

/* Non-secret native-profile.schema.json records. Use on one owning thread.
 * The file backend requires an absolute app-private directory. JSON inputs
 * are borrowed, loaded records owned by caller; missing is G_IO_ERROR_NOT_FOUND.
 * Saves are insert-or-identical; a new trust binding requires a new ID.
 * Removing a profile does not remove credentials or revoke pairing. */
typedef struct _MetiqProfileStore MetiqProfileStore;
MetiqProfileStore *metiq_profile_store_new_memory(void);
MetiqProfileStore *metiq_profile_store_new_directory(const gchar *, GError **);
void metiq_profile_store_free(MetiqProfileStore *);
G_DEFINE_AUTOPTR_CLEANUP_FUNC(MetiqProfileStore, metiq_profile_store_free)
gboolean metiq_profile_validate(const json_t *, GError **);
json_t *metiq_profile_store_list(MetiqProfileStore *, GError **);
gboolean metiq_profile_store_save(MetiqProfileStore *, const json_t *, GError **);
json_t *metiq_profile_store_load(MetiqProfileStore *, const gchar *id, GError **);
gboolean metiq_profile_store_remove(MetiqProfileStore *, const gchar *id, GError **);

typedef struct {
    const gchar *endpoint, *profile;
    const gchar *client_id, *version, *platform, *device_family, *mode;
    const gchar *role; /* NULL defaults to operator */
    const gchar * const *scopes;
    gboolean create_device; /* explicit consent to create a missing key */
    gboolean require_device_token; /* refuse a credential-free dial unless using an override */
    const gchar * const *caps, * const *commands; /* optional connect declarations */
} MetiqClientOptions;

/* Construct and use on one thread with its thread-default GMainContext.
 * Close before dropping the owning reference. Input JSON is borrowed only for
 * the duration of each call; returned JSON (except hello) is transfer full.
 * Plain WS requires a literal loopback address. WSS uses system PKI.
 * The endpoint/profile binding is immutable; use a different credential ref
 * when changing trust identity. */
gboolean metiq_client_wss_supported(void);
MetiqClient *metiq_client_new(const MetiqClientOptions *options, MetiqVault *vault,
                              GError **error);
/* Optional one-dial override: {token:...}, {password:...}, or {bootstrapToken:...}.
 * Otherwise fetch the current device token on each dial. Does not retain overrides
 * across dials; a bootstrap dial succeeds only after vault token persistence. */
void metiq_client_open_async(MetiqClient *, const json_t *auth, GCancellable *,
                             GAsyncReadyCallback, gpointer);
gboolean metiq_client_open_finish(MetiqClient *, GAsyncResult *, GError **);
void metiq_client_close(MetiqClient *);
/* Also await transport close and in-progress dial/vault completions. This
 * confirms local drain, not a gateway receipt or a peer's graceful ACK. */
void metiq_client_close_async(MetiqClient *, GAsyncReadyCallback, gpointer);
gboolean metiq_client_close_finish(MetiqClient *, GAsyncResult *, GError **);
/* "closed" signal: (generation: uint64, reason: GError). Non-zero retry delay
 * only after transient transport loss; the owner chooses whether to dial again.
 * Explicit open applies the remaining backoff; there is no implicit replay. */
guint metiq_client_retry_delay_ms(MetiqClient *);
/* Owning main context only. Wake a scheduled retry, not an active handshake. */
void metiq_client_reset_backoff(MetiqClient *);
guint64 metiq_client_generation(MetiqClient *);
gboolean metiq_client_is_current(MetiqClient *, guint64 generation);
const char *metiq_client_paired_device_id(MetiqClient *); /* borrowed for current READY generation */
const json_t *metiq_client_hello(MetiqClient *); /* borrowed; excludes device token */

/* Returns a full response envelope, including a well-formed gateway rejection.
 * Transport failures after send have INDETERMINATE outcome. Cancellation abandons
 * the waiter, not the server operation. Use is_current before applying callbacks. */
void metiq_client_call_async(MetiqClient *, guint64 generation, const gchar *method,
                             const json_t *params, GCancellable *, GAsyncReadyCallback, gpointer);
void metiq_client_upload_node_artifact_async(MetiqClient *, guint64 generation, const json_t *params,
    GBytes *artifact, GCancellable *, GAsyncReadyCallback, gpointer);
json_t *metiq_client_call_finish(MetiqClient *, GAsyncResult *, GError **);

/* After the capture adapter has completed cancellation, report it over the
 * original node generation. Use call_finish and check the receipt before close.
 * Do not pass the capture's already-cancelled cancellable to this report. */
void metiq_client_report_cancelled_capture_async(MetiqClient *, guint64 generation,
    const gchar *node_id, const gchar *run_id, GCancellable *, GAsyncReadyCallback, gpointer);

/* One aggregate subscription per generation, installed before the request goes
 * out. "available" notifies after ACK; drain with pop (also check immediately
 * after finish). On close/overflow all queued pushes are invalidated. */
void metiq_client_subscribe_async(MetiqClient *, guint64 generation, const gchar * const *events,
                                  guint buffer_size, GCancellable *, GAsyncReadyCallback, gpointer);
MetiqSubscription *metiq_client_subscribe_finish(MetiqClient *, GAsyncResult *, GError **);
json_t *metiq_subscription_pop(MetiqSubscription *);
guint64 metiq_subscription_generation(MetiqSubscription *);

/* Public-key derivation only (no FIPS routing, DNS priming or peer admission). */
GInetAddress *metiq_fips_address(const gchar *npub, GError **error);

/* A caller-owned preview for a single (generation, sessionKey, runId).
 * Initialize to zero, then reset/clear when the selected run changes. */
typedef struct {
    guint64 generation;
    gchar *session, *run, *text, *state;
    gint64 seq;
    gboolean terminal, interrupted;
} MetiqChatPreview;
gboolean metiq_chat_preview_apply(MetiqChatPreview *, guint64 generation, const json_t *payload);
void metiq_chat_preview_interrupt(MetiqChatPreview *);
void metiq_chat_preview_clear(MetiqChatPreview *);
/* Construct a canonical request from the current capability and prior same-session
 * cursor/revision. The returned object is transfer full. */
json_t *metiq_history_params(MetiqClient *, const gchar *session, const json_t *previous);

G_END_DECLS
