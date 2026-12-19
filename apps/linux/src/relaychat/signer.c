#include "remote-signer.h"
#include "wire.h"
#include <libsecret/secret.h>
#include <nostr-keys.h>
#include <nostr/nip19/nip19.h>
#include <nostr/nip44/nip44.h>
#include <sodium.h>
#include <string.h>

#define SERVICE "org.nostr.Signer"
#define APP_ID "org.metiq.Desktop"
#define BUS_TIMEOUT 310000 /* Grotto approval expires after 300 s. */

struct MetiqSigner {
    GDBusConnection *bus;
    char *owner, *pubkey;
    MetiqRemote *remote;
    char *local;
};

static void wipe(char *s)
{
    if (s) { sodium_memzero(s, strlen(s)); g_free(s); }
}

static GVariant *dbus(MetiqSigner *s, const char *method, GVariant *args,
                      const GVariantType *reply, GCancellable *cancel, GError **error)
{
    return g_dbus_connection_call_sync(s->bus, s->owner, "/org/nostr/signer", SERVICE,
        method, args, reply, G_DBUS_CALL_FLAGS_NO_AUTO_START, BUS_TIMEOUT, cancel, error);
}

MetiqSigner *metiq_signer_dbus(GCancellable *cancel, GError **error)
{
    g_autoptr(MetiqSigner) s = g_new0(MetiqSigner, 1);
    g_autofree char *address = g_dbus_address_get_for_bus_sync(G_BUS_TYPE_SESSION, cancel, error);
    if (!address) return NULL;
    s->bus = g_dbus_connection_new_for_address_sync(address,
        G_DBUS_CONNECTION_FLAGS_AUTHENTICATION_CLIENT | G_DBUS_CONNECTION_FLAGS_MESSAGE_BUS_CONNECTION,
        NULL, cancel, error);
    if (!s->bus) return NULL;
    /* Pin the service owner for the connection; replacement requires explicit reconnect. */
    g_autoptr(GVariant) owner = g_dbus_connection_call_sync(s->bus, "org.freedesktop.DBus",
        "/org/freedesktop/DBus", "org.freedesktop.DBus", "GetNameOwner", g_variant_new("(s)", SERVICE),
        G_VARIANT_TYPE("(s)"), G_DBUS_CALL_FLAGS_NONE, 5000, cancel, error);
    if (!owner) return NULL;
    g_variant_get(owner, "(s)", &s->owner);
    g_autoptr(GError) opt_error = NULL;
    g_autoptr(GVariant) opt = dbus(s, "EnableTypedApprovalErrors", NULL, G_VARIANT_TYPE_UNIT, cancel, &opt_error);
    if (!opt && !g_error_matches(opt_error, G_DBUS_ERROR, G_DBUS_ERROR_UNKNOWN_METHOD)) {
        g_propagate_error(error, g_steal_pointer(&opt_error));
        return NULL;
    }
    g_autoptr(GVariant) reply = dbus(s, "GetPublicKeyForApp", g_variant_new("(s)", APP_ID),
                                    G_VARIANT_TYPE("(s)"), cancel, error);
    if (!reply) return NULL;
    const char *npub;
    guint8 key[32];
    g_variant_get(reply, "(&s)", &npub);
    if (!nostr_nip19_decode_npub(npub, key)) {
        s->pubkey = g_malloc(65);
        sodium_bin2hex(s->pubkey, 65, key, sizeof key);
    }
    if (!s->pubkey || !nostr_key_is_valid_public_hex(s->pubkey)) {
        g_set_error_literal(error, G_IO_ERROR, G_IO_ERROR_INVALID_DATA, "Local signer returned an invalid identity");
        return NULL;
    }
    return g_steal_pointer(&s);
}

static const SecretSchema schema = {
    .name = "org.metiq.Desktop.NostrSigner",
    .attributes = {{"binding", SECRET_SCHEMA_ATTRIBUTE_STRING}, {NULL, 0}},
};

static MetiqSigner *local_key(const char *slot, gboolean create, gboolean rotate, const char *collection,
                              GCancellable *cancel, GError **error)
{
    g_autoptr(GError) failure = NULL;
    g_autoptr(SecretService) service = secret_service_get_sync(SECRET_SERVICE_OPEN_SESSION, cancel, &failure);
    g_autoptr(SecretItem) existing = NULL;
    g_autoptr(GHashTable) attrs = secret_attributes_build(&schema, "binding", slot, NULL);
    g_autoptr(MetiqSigner) s = g_new0(MetiqSigner, 1);
    if (!service) goto failed;
    GList *items = secret_service_search_sync(service, &schema, attrs, SECRET_SEARCH_ALL, cancel, &failure);
    if (failure) goto failed;
    if (items) {
        SecretItem *item = items->data;
        const char *path = g_dbus_proxy_get_object_path(G_DBUS_PROXY(item));
        if (items->next || (collection && (!g_str_has_prefix(path, collection) || path[strlen(collection)] != '/')) ||
            secret_item_get_locked(item)) {
            g_set_error_literal(&failure, G_IO_ERROR, G_IO_ERROR_PERMISSION_DENIED, "Nostr key is locked or ambiguous");
        } else if (secret_item_load_secret_sync(item, cancel, &failure)) {
            g_autoptr(SecretValue) value = secret_item_get_secret(item);
            const char *text = value ? secret_value_get_text(value) : NULL;
            s->local = g_strdup(text);
            existing = g_object_ref(item);
        }
        g_list_free_full(items, g_object_unref);
        if (failure) goto failed;
    } else if (create) {
        s->local = nostr_key_generate_private();
        g_autoptr(SecretValue) value = s->local ? secret_value_new(s->local, -1, "text/plain") : NULL;
        if (!value || !secret_service_store_sync(service, &schema, attrs,
                collection ? collection : SECRET_COLLECTION_DEFAULT, "Metiq Nostr signing key", value, cancel, &failure))
            goto failed;
    }
    if (s->local && strlen(s->local) == 64 && strspn(s->local, "0123456789abcdef") == 64)
        s->pubkey = nostr_key_get_public(s->local);
    if (s->pubkey && rotate) {
        g_assert(existing);
        g_clear_pointer(&s->local, wipe);
        g_clear_pointer(&s->pubkey, g_free);
        s->local = nostr_key_generate_private();
        s->pubkey = s->local ? nostr_key_get_public(s->local) : NULL;
        g_autoptr(SecretValue) value = s->pubkey ? secret_value_new(s->local, -1, "text/plain") : NULL;
        if (!value || !secret_item_set_secret_sync(existing, value, cancel, &failure)) goto failed;
    }
    if (s->pubkey) return g_steal_pointer(&s);
    g_set_error_literal(&failure, G_IO_ERROR, G_IO_ERROR_NOT_FOUND, "No usable local Nostr key");
failed:
    if (failure) g_propagate_error(error, g_steal_pointer(&failure));
    else g_set_error_literal(error, G_IO_ERROR, G_IO_ERROR_FAILED, "Could not store the Nostr key");
    return NULL;
}

MetiqSigner *metiq_signer_local(const char *slot, gboolean create, const char *collection,
                               GCancellable *cancel, GError **error)
{
    return local_key(slot, create, FALSE, collection, cancel, error);
}

MetiqSigner *metiq_signer_rotate_local(const char *slot, const char *collection, GCancellable *cancel, GError **error)
{
    return local_key(slot, FALSE, TRUE, collection, cancel, error);
}

MetiqSigner *metiq_signer_remote(const char *input, gboolean invite, char **uri, GError **error)
{
    g_autoptr(MetiqSigner) s = g_new0(MetiqSigner, 1);
    s->remote = remote_new(input, invite, uri, error);
    return s->remote ? g_steal_pointer(&s) : NULL;
}

gboolean metiq_signer_pair(MetiqSigner *s, GCancellable *cancel, MetiqSignerAuth auth, gpointer data, GError **error)
{
    g_return_val_if_fail(s->remote && !s->pubkey, FALSE);
    g_autofree char *pk = remote_pair(s->remote, cancel, auth, data, error);
    if (!pk) return FALSE;
    if (!nostr_key_is_valid_public_hex(pk) || strspn(pk, "0123456789abcdef") != 64) {
        g_set_error_literal(error, G_IO_ERROR, G_IO_ERROR_INVALID_DATA, "Remote signer returned an invalid identity");
        return FALSE;
    }
    s->pubkey = g_steal_pointer(&pk);
    return TRUE;
}

const char *metiq_signer_pubkey(MetiqSigner *s) { return s->pubkey; }

char *metiq_signer_npub(MetiqSigner *s)
{
    guint8 key[32];
    char *npub = NULL;
    if (s->pubkey && !sodium_hex2bin(key, sizeof key, s->pubkey, 64, NULL, NULL, NULL))
        nostr_nip19_encode_npub(key, &npub);
    return npub;
}

static char *call(MetiqSigner *s, const char *method, const char *dbus_method, const char *text, const char *peer)
{
    if (s->remote) return remote_call(s->remote, method, peer ? peer : text, peer ? text : NULL);
    g_autoptr(GVariant) reply = dbus(s, dbus_method,
        peer ? g_variant_new("(ssss)", text, peer, s->pubkey, APP_ID) : g_variant_new("(sss)", text, s->pubkey, APP_ID),
        G_VARIANT_TYPE("(s)"), NULL, NULL);
    char *out = NULL;
    if (reply) g_variant_get(reply, "(s)", &out);
    return out;
}

static gboolean sign(gpointer data, NostrEvent *e)
{
    MetiqSigner *s = data;
    if (!s->pubkey || e->kind != 13 || g_strcmp0(e->pubkey, s->pubkey)) return FALSE;
    if (s->local) return nostr_event_sign(e, s->local) == 0;
    char expected[65];
    if (nostr_event_compute_id(e, expected) != NOSTR_EVENT_VALIDATION_OK) return FALSE;
    g_autofree char *unsigned_json = nostr_event_serialize_compact(e);
    if (!unsigned_json) return FALSE;
    g_autofree char *signed_json = call(s, "sign_event", "SignEvent", unsigned_json, NULL);
    if (!signed_json) return FALSE;
    g_autoptr(json_t) doc = json_loads(signed_json, JSON_REJECT_DUPLICATES, NULL);
    g_autoptr(NostrEvent) signed_e = chat_parse_event(doc, TRUE);
    if (!signed_e || strcmp(signed_e->id, expected) || strcmp(signed_e->pubkey, s->pubkey)) return FALSE;
    free(e->id);
    e->id = malloc(sizeof expected);
    if (!e->id) return FALSE;
    memcpy(e->id, expected, sizeof expected);
    nostr_event_set_sig(e, signed_e->sig);
    return TRUE;
}

static gboolean content_crypt(MetiqSigner *s, gboolean encrypt, const char *peer, const char *text,
                      char **cipher, guint8 **plain, gsize *length)
{
    if (!s->pubkey || !nostr_key_is_valid_public_hex(peer) || !text || !g_utf8_validate(text, -1, NULL)) return FALSE;
    if (s->local) {
        guint8 key[32];
        if (sodium_hex2bin(key, sizeof key, s->local, 64, NULL, NULL, NULL)) return FALSE;
        guint8 pk[32];
        int rc = sodium_hex2bin(pk, sizeof pk, peer, 64, NULL, NULL, NULL);
        if (!rc) rc = encrypt ? nostr_nip44_encrypt_v2(key, pk, (const guint8 *)text, strlen(text), cipher) :
                                nostr_nip44_decrypt_v2(key, pk, text, plain, length);
        sodium_memzero(key, sizeof key);
        return rc == 0;
    }
    char *result = call(s, encrypt ? "nip44_encrypt" : "nip44_decrypt",
                           encrypt ? "NIP44EncryptForApp" : "NIP44DecryptForApp", text, peer);
    if (!result) return FALSE;
    gsize n = strlen(result);
    char *copy = malloc(n + 1);
    if (copy) memcpy(copy, result, n + 1);
    wipe(result);
    if (!copy) return FALSE;
    if (encrypt) *cipher = copy;
    else { *length = n; *plain = (guint8 *)copy; }
    return TRUE;
}

static gboolean signer_encrypt(gpointer data, const char *peer, const char *text, char **out)
{ return content_crypt(data, TRUE, peer, text, out, NULL, NULL); }
static gboolean signer_decrypt(gpointer data, const char *peer, const char *text, guint8 **out, gsize *n)
{ return content_crypt(data, FALSE, peer, text, NULL, out, n); }

MetiqRelaySigner metiq_signer_adapter(MetiqSigner *s)
{
    return (MetiqRelaySigner){.data = s, .sign = sign, .encrypt = signer_encrypt, .decrypt = signer_decrypt};
}

void metiq_signer_free(MetiqSigner *s)
{
    if (!s) return;
    if (s->bus) g_dbus_connection_close(s->bus, NULL, NULL, NULL);
    g_clear_object(&s->bus);
    remote_free(s->remote);
    wipe(s->local);
    g_free(s->owner);
    g_free(s->pubkey);
    g_free(s);
}
