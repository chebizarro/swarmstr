#include "contexts.h"

struct DaemonContext {
    DaemonContexts *registry;
    json_t *binding;
    AppController *controller; /* owns the sole operator socket and subscription */
};

struct DaemonContexts {
    GHashTable *bindings;
    MetiqVault *vault;
    GNetworkMonitor *monitor;
    gulong network_handler;
    DaemonChanged changed;
    gpointer user;
    gboolean quitting;
};

static void context_free(gpointer data)
{
    DaemonContext *context = data;
    app_controller_free(context->controller);
    json_decref(context->binding);
    g_free(context);
}

static void changed(AppController *controller G_GNUC_UNUSED, AppChange change,
                    const char *detail, gpointer data)
{
    DaemonContext *context = data;
    DaemonContexts *registry = context->registry;
    registry->changed(context, change, detail, registry->user);
}

static void network_changed(GNetworkMonitor *monitor G_GNUC_UNUSED, gboolean available, gpointer data)
{
    DaemonContexts *registry = data;
    if (!available || registry->quitting) return;
    GHashTableIter iter;
    gpointer value;
    g_hash_table_iter_init(&iter, registry->bindings);
    while (g_hash_table_iter_next(&iter, NULL, &value))
        app_controller_network_changed(daemon_context_controller(value));
}

DaemonContexts *daemon_contexts_new(MetiqVault *vault, GNetworkMonitor *monitor,
                                   DaemonChanged cb, gpointer data)
{
    DaemonContexts *registry = g_new0(DaemonContexts, 1);
    registry->bindings = g_hash_table_new_full(g_str_hash, g_str_equal, g_free, context_free);
    registry->vault = metiq_vault_ref(vault);
    registry->monitor = g_object_ref(monitor);
    registry->network_handler = g_signal_connect(monitor, "network-changed", G_CALLBACK(network_changed), registry);
    registry->changed = cb;
    registry->user = data;
    return registry;
}

DaemonContext *daemon_contexts_get(DaemonContexts *registry, const json_t *binding, gboolean *created)
{
    *created = FALSE;
    const char *id = app_string(binding, "id");
    if (!id || registry->quitting) return NULL;
    DaemonContext *context = g_hash_table_lookup(registry->bindings, id);
    if (context) return json_equal(context->binding, binding) ? context : NULL;
    context = g_new0(DaemonContext, 1);
    context->registry = registry;
    context->binding = json_deep_copy(binding);
    context->controller = app_controller_new(registry->vault, changed, context);
    g_hash_table_insert(registry->bindings, g_strdup(id), context);
    *created = TRUE;
    return context;
}

json_t *daemon_context_profile(DaemonContext *context)
{
    return context->binding;
}

AppController *daemon_context_controller(DaemonContext *context)
{
    return context ? context->controller : NULL;
}

void daemon_contexts_quit(DaemonContexts *registry)
{
    if (registry->quitting) return;
    registry->quitting = TRUE;
    g_clear_signal_handler(&registry->network_handler, registry->monitor);
    GHashTableIter iter;
    gpointer value;
    g_hash_table_iter_init(&iter, registry->bindings);
    while (g_hash_table_iter_next(&iter, NULL, &value))
        app_controller_quit(daemon_context_controller(value));
}

gboolean daemon_contexts_stopped(DaemonContexts *registry)
{
    GHashTableIter iter;
    gpointer value;
    g_hash_table_iter_init(&iter, registry->bindings);
    while (g_hash_table_iter_next(&iter, NULL, &value))
        if (app_controller_state(daemon_context_controller(value)) != APP_STOPPED) return FALSE;
    return TRUE;
}

void daemon_contexts_free(DaemonContexts *registry)
{
    if (!registry) return;
    g_assert(registry->quitting && daemon_contexts_stopped(registry));
    g_hash_table_unref(registry->bindings);
    metiq_vault_unref(registry->vault);
    g_object_unref(registry->monitor);
    g_free(registry);
}
