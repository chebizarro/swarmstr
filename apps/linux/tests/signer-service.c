#include "metiq-signer.h"
#include "wire.h"
#include "metiq-client.h"
#include <libsecret/secret.h>
#include <nostr-keys.h>
#include <nostr/nip19/nip19.h>
#include <sodium.h>
#include <string.h>

static const char key[] = "0000000000000000000000000000000000000000000000000000000000000002";
static const char bus_name[] = "org.nostr.Signer";
static const char xml[] = "<node><interface name='org.nostr.Signer'>"
    "<method name='EnableTypedApprovalErrors'/>"
    "<method name='GetPublicKeyForApp'><arg type='s' direction='in'/><arg type='s' direction='out'/></method>"
    "<method name='SignEvent'><arg type='s' direction='in'/><arg type='s' direction='in'/>"
    "<arg type='s' direction='in'/><arg type='s' direction='out'/></method>"
    "</interface></node>";

typedef struct { GMainLoop *loop; gboolean typed; guint gets, signs; } Fixture;

static void method(GDBusConnection *bus G_GNUC_UNUSED, const char *sender G_GNUC_UNUSED,
    const char *path G_GNUC_UNUSED, const char *iface G_GNUC_UNUSED, const char *name,
    GVariant *args, GDBusMethodInvocation *invocation, gpointer data)
{
    Fixture *f = data;
    g_autofree char *pk = nostr_key_get_public(key);
    if (!strcmp(name, "EnableTypedApprovalErrors")) {
        f->typed = TRUE;
        g_dbus_method_invocation_return_value(invocation, NULL);
    } else if (!strcmp(name, "GetPublicKeyForApp")) {
        const char *app;
        g_variant_get(args, "(&s)", &app);
        g_assert_cmpstr(app, ==, "org.metiq.Desktop");
        g_assert_true(f->typed);
        if (f->gets++) {
            g_dbus_method_invocation_return_dbus_error(invocation, "org.nostr.Signer.Error.ApprovalDenied", "fixture denial");
            return;
        }
        guint8 pub[32];
        g_assert_cmpint(sodium_hex2bin(pub, 32, pk, 64, NULL, NULL, NULL), ==, 0);
        g_autofree char *npub = NULL;
        g_assert_cmpint(nostr_nip19_encode_npub(pub, &npub), ==, 0);
        g_dbus_method_invocation_return_value(invocation, g_variant_new("(s)", npub));
    } else {
        const char *serialized, *identity, *app;
        g_variant_get(args, "(&s&s&s)", &serialized, &identity, &app);
        g_assert_cmpstr(identity, ==, pk);
        g_assert_cmpstr(app, ==, "org.metiq.Desktop");
        g_autoptr(NostrEvent) e = nostr_event_new();
        g_assert_cmpint(nostr_event_deserialize_compact(e, serialized, NULL), ==, 1);
        if (f->signs++) nostr_event_set_content(e, "different signed content");
        g_assert_cmpint(nostr_event_sign(e, key), ==, 0);
        g_autofree char *signed_json = nostr_event_serialize_compact(e);
        g_dbus_method_invocation_return_value(invocation, g_variant_new("(s)", signed_json));
    }
}

static void dbus_checks(GTask *task, gpointer source G_GNUC_UNUSED, gpointer data G_GNUC_UNUSED, GCancellable *cancel)
{
    g_autoptr(GError) error = NULL;
    g_autoptr(MetiqSigner) s = metiq_signer_dbus(cancel, &error);
    g_assert_no_error(error);
    g_assert_nonnull(s);
    g_autofree char *pk = nostr_key_get_public(key);
    g_assert_cmpstr(metiq_signer_pubkey(s), ==, pk);
    MetiqRelaySigner adapter = metiq_signer_adapter(s);
    g_autoptr(NostrEvent) ev = chat_event(13, pk, chat_now(), nostr_tags_new(0), "fixture");
    g_assert_true(chat_sign(&adapter, ev));
    g_autoptr(NostrEvent) other = chat_event(13, pk, chat_now(), nostr_tags_new(0), "second event");
    g_assert_false(chat_sign(&adapter, other));
    g_autoptr(MetiqSigner) denied = metiq_signer_dbus(cancel, &error);
    g_assert_null(denied);
    g_autofree char *code = g_dbus_error_get_remote_error(error);
    g_assert_cmpstr(code, ==, "org.nostr.Signer.Error.ApprovalDenied");
    g_task_return_boolean(task, TRUE);
}

static void checked(GObject *source G_GNUC_UNUSED, GAsyncResult *result, gpointer data)
{
    g_assert_true(g_task_propagate_boolean(G_TASK(result), NULL));
    g_main_loop_quit(data);
}

static void private_dbus(void)
{
    g_autoptr(GError) error = NULL;
    g_autoptr(GDBusConnection) bus = g_bus_get_sync(G_BUS_TYPE_SESSION, NULL, &error);
    g_assert_no_error(error);
    g_autoptr(GDBusNodeInfo) info = g_dbus_node_info_new_for_xml(xml, &error);
    g_assert_no_error(error);
    static const GDBusInterfaceVTable vtable = {.method_call = method};
    g_autoptr(GMainLoop) loop = g_main_loop_new(NULL, FALSE);
    Fixture f = {.loop = loop};
    guint reg = g_dbus_connection_register_object(bus, "/org/nostr/signer", info->interfaces[0], &vtable, &f, NULL, &error);
    g_assert_no_error(error);
    g_autoptr(GVariant) reply = g_dbus_connection_call_sync(bus, "org.freedesktop.DBus", "/org/freedesktop/DBus",
        "org.freedesktop.DBus", "RequestName", g_variant_new("(su)", bus_name, 4u), G_VARIANT_TYPE("(u)"), 0, 2000, NULL, &error);
    g_assert_no_error(error);
    guint outcome;
    g_variant_get(reply, "(u)", &outcome);
    g_assert_cmpuint(outcome, ==, 1);
    g_autoptr(GTask) task = g_task_new(NULL, NULL, checked, loop);
    g_task_run_in_thread(task, dbus_checks);
    g_main_loop_run(loop);
    g_assert_cmpuint(f.signs, ==, 2);
    g_assert_true(g_dbus_connection_unregister_object(bus, reg));
}

static gchar *memory_load(gpointer data, const gchar *binding G_GNUC_UNUSED,
                          const gchar *slot, GCancellable *cancel G_GNUC_UNUSED, GError **error G_GNUC_UNUSED)
{
    return g_strdup(g_hash_table_lookup(data, slot));
}

static gboolean memory_store(gpointer data, const gchar *binding G_GNUC_UNUSED, const gchar *slot,
                              const gchar *value, GCancellable *cancel G_GNUC_UNUSED, GError **error G_GNUC_UNUSED)
{
    g_hash_table_replace(data, g_strdup(slot), g_strdup(value));
    return TRUE;
}

static void private_vault(void)
{
    const char *binding = "fixture/operator";
    g_autoptr(GError) error = NULL;
    g_autoptr(SecretService) service = secret_service_get_sync(SECRET_SERVICE_OPEN_SESSION, NULL, &error);
    g_assert_no_error(error);
    g_autoptr(SecretCollection) collection = secret_collection_for_alias_sync(service, "session", 0, NULL, &error);
    g_assert_no_error(error);
    g_assert_nonnull(collection);
    g_assert_false(secret_collection_get_locked(collection));
    const char *path = g_dbus_proxy_get_object_path(G_DBUS_PROXY(collection));
    g_assert_cmpstr(path, ==, "/org/freedesktop/secrets/collection/session");
    g_autoptr(MetiqVault) vault = metiq_vault_new_secret_collection(path);
    g_autoptr(MetiqSigner) local = metiq_signer_local(binding, TRUE, path, NULL, &error);
    g_assert_no_error(error);
    g_assert_nonnull(local);
    g_autoptr(MetiqSigner) reopened = metiq_signer_local(binding, FALSE, path, NULL, &error);
    g_assert_no_error(error);
    const char *pk = metiq_signer_pubkey(local);
    g_assert_cmpstr(metiq_signer_pubkey(reopened), ==, pk);
    MetiqRelaySigner adapter = metiq_signer_adapter(reopened);
    g_autoptr(NostrEvent) e = chat_event(13, pk, chat_now(), nostr_tags_new(0), "stored key");
    g_assert_true(chat_sign(&adapter, e));
    g_autoptr(MetiqSigner) rotated = metiq_signer_rotate_local(binding, path, NULL, &error);
    g_assert_no_error(error);
    g_assert_nonnull(rotated);
    g_assert_cmpstr(metiq_signer_pubkey(rotated), !=, pk);
    g_autoptr(MetiqSigner) after_rotation = metiq_signer_local(binding, FALSE, path, NULL, &error);
    g_assert_no_error(error);
    g_assert_cmpstr(metiq_signer_pubkey(rotated), ==, metiq_signer_pubkey(after_rotation));
    static const SecretSchema schema = {.name = "org.metiq.Desktop.GatewayDevice", .attributes = {
        {"profile", SECRET_SCHEMA_ATTRIBUTE_STRING}, {"slot", SECRET_SCHEMA_ATTRIBUTE_STRING}, {NULL, 0}}};
    g_assert_true(secret_password_store_sync(&schema, path, "Fixture device key", key, NULL, &error,
                                            "profile", binding, "slot", "seed", NULL));
    g_assert_no_error(error);
    g_assert_true(secret_password_store_sync(&schema, path, "Fixture device token", "fixture-token", NULL, &error,
                                            "profile", binding, "slot", "device-token", NULL));
    g_assert_no_error(error);
    g_autoptr(GHashTable) memory = g_hash_table_new_full(g_str_hash, g_str_equal, g_free, g_free);
    g_autoptr(MetiqVault) reference = metiq_vault_new(memory_load, memory_store, memory, NULL);
    g_hash_table_insert(memory, g_strdup("seed"), g_strdup(key));
    g_autofree char *expected = metiq_vault_device_fingerprint(reference, binding, NULL, &error);
    g_assert_no_error(error);
    g_autofree char *fingerprint = metiq_vault_device_fingerprint(vault, binding, NULL, &error);
    g_assert_no_error(error);
    g_assert_cmpstr(fingerprint, ==, expected);
    g_assert_true(metiq_vault_delete_device(vault, binding, NULL, &error));
    g_assert_no_error(error);
    g_autofree char *missing = metiq_vault_device_fingerprint(vault, binding, NULL, &error);
    g_assert_null(missing);
    g_assert_error(error, METIQ_ERROR, METIQ_ERROR_VAULT);
    g_clear_error(&error);
    g_autoptr(GHashTable) attrs = secret_attributes_build(&schema, "profile", binding, NULL);
    GList *items = secret_collection_search_sync(collection, &schema, attrs, SECRET_SEARCH_ALL, NULL, &error);
    g_assert_no_error(error);
    g_assert_null(items);
}

int main(int argc, char **argv)
{
    g_assert_cmpint(argc, ==, 2);
    g_assert_cmpstr(g_getenv("METIQ_PRIVATE_SIGNER_TEST"), ==, "1");
    g_assert_nonnull(g_getenv("DBUS_SESSION_BUS_ADDRESS"));
    g_assert_cmpint(sodium_init(), >=, 0);
    if (!strcmp(argv[1], "dbus")) private_dbus();
    else if (!strcmp(argv[1], "vault")) private_vault();
    else g_assert_not_reached();
    return 0;
}
