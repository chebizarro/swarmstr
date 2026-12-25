#include "desktop-entry.h"
#include <string.h>

#define PORTAL "org.freedesktop.portal.Desktop"
#define DESKTOP "/org/freedesktop/portal/desktop"
#define SHORTCUTS "org.freedesktop.portal.GlobalShortcuts"
#define REQUEST "org.freedesktop.portal.Request"
#define SESSION "org.freedesktop.portal.Session"
#define FALLBACK "Global shortcut is unavailable, denied or in use. Use Quick Entry from the menu or press Ctrl+Shift+J in Metiq."

struct GlobalShortcut {
    GApplication *app; /* cleared on shutdown; async operations own a ref to this state */
    GDBusConnection *bus;
    char *request, *session, *owner, *path;
    guint response, activated, deactivated, closed, watch, generation, refs;
    int digit;
    gboolean binding, active, talk, held;
    void (*talk_pressed)(gboolean, gpointer);
    gpointer talk_context;
    const char *status;
};
typedef struct { GlobalShortcut *state; guint generation; } Call;

static void release(GlobalShortcut *s)
{
    if (--s->refs) return;
    g_clear_object(&s->bus);
    g_free(s->path);
    g_free(s);
}

static Call *call_new(GlobalShortcut *s)
{
    s->refs++;
    Call *c = g_new(Call, 1);
    *c = (Call){s, s->generation};
    return c;
}

static void unsubscribe(GlobalShortcut *s, guint *id)
{
    if (*id) g_dbus_connection_signal_unsubscribe(s->bus, *id);
    *id = 0;
}

static void close_object(GlobalShortcut *s, char **path, const char *interface)
{
    if (*path && s->owner)
        g_dbus_connection_call(s->bus, s->owner, *path, interface, "Close", NULL, NULL,
                               G_DBUS_CALL_FLAGS_NO_AUTO_START, -1, NULL, NULL, NULL);
    g_clear_pointer(path, g_free);
}

static void reset(GlobalShortcut *s)
{
    s->generation++;
    unsubscribe(s, &s->response);
    unsubscribe(s, &s->activated);
    unsubscribe(s, &s->deactivated);
    if (s->held && s->talk_pressed) s->talk_pressed(FALSE, s->talk_context);
    s->held = FALSE;
    unsubscribe(s, &s->closed);
    close_object(s, &s->request, REQUEST);
    close_object(s, &s->session, SESSION);
    if (s->watch) g_bus_unwatch_name(s->watch);
    s->watch = 0;
    g_clear_pointer(&s->owner, g_free);
    s->binding = s->active = FALSE;
}

static void result(GlobalShortcut *s, const char *status)
{
    s->status = status;
    if (s->app && status)
        g_action_group_activate_action(G_ACTION_GROUP(s->app), "hotkey-status", g_variant_new_string(status));
}

static void failed(GlobalShortcut *s)
{
    reset(s);
    result(s, s->talk ? "Global Talk shortcut was denied, is unavailable, or is in use. Hold F8 in Talk instead." : FALLBACK);
}

static void request_returned(GObject *source, GAsyncResult *res, gpointer data)
{
    g_autofree Call *call = data;
    GlobalShortcut *s = call->state;
    g_autoptr(GVariant) reply = g_dbus_connection_call_finish(G_DBUS_CONNECTION(source), res, NULL);
    if (s->app && call->generation == s->generation && !reply) failed(s);
    release(s);
}

static void signal_activated(GDBusConnection *bus G_GNUC_UNUSED, const char *sender G_GNUC_UNUSED,
    const char *path G_GNUC_UNUSED, const char *interface G_GNUC_UNUSED, const char *signal,
    GVariant *args, gpointer data)
{
    GlobalShortcut *s = data;
    if (!s->active || !s->app || !g_variant_is_of_type(args, G_VARIANT_TYPE("(osta{sv})"))) return;
    const char *session, *id;
    g_variant_get_child(args, 0, "&o", &session);
    g_variant_get_child(args, 1, "&s", &id);
    if (g_strcmp0(s->session, session) || strcmp(id, s->talk ? "talk-ptt" : "quick-entry")) return;
    if (s->talk) {
        gboolean pressed = !strcmp(signal, "Activated");
        if (pressed == s->held) return;
        s->held = pressed;
        if (s->talk_pressed) s->talk_pressed(pressed, s->talk_context);
    } else g_action_group_activate_action(G_ACTION_GROUP(s->app), "os-quick-entry", NULL);
}

static void session_closed(GDBusConnection *bus G_GNUC_UNUSED, const char *sender G_GNUC_UNUSED,
    const char *path G_GNUC_UNUSED, const char *interface G_GNUC_UNUSED, const char *signal G_GNUC_UNUSED,
    GVariant *args G_GNUC_UNUSED, gpointer data)
{
    failed(data);
}

static void request(GlobalShortcut *, gboolean);

static void response(GDBusConnection *bus G_GNUC_UNUSED, const char *sender G_GNUC_UNUSED,
    const char *path G_GNUC_UNUSED, const char *interface G_GNUC_UNUSED, const char *signal G_GNUC_UNUSED,
    GVariant *args, gpointer data)
{
    GlobalShortcut *s = data;
    unsubscribe(s, &s->response);
    g_clear_pointer(&s->request, g_free);
    if (!g_variant_is_of_type(args, G_VARIANT_TYPE("(ua{sv})"))) { failed(s); return; }
    guint code;
    g_autoptr(GVariant) values = NULL;
    g_variant_get(args, "(u@a{sv})", &code, &values);
    if (code) { failed(s); return; }
    if (!s->binding) {
        const char *session = NULL;
        if (!g_variant_lookup(values, "session_handle", "&s", &session) || g_strcmp0(session, s->session)) {
            failed(s);
            return;
        }
        s->closed = g_dbus_connection_signal_subscribe(s->bus, s->owner, SESSION,
            "Closed", s->session, NULL, G_DBUS_SIGNAL_FLAGS_NONE, session_closed, s, NULL);
        request(s, TRUE);
        return;
    }
    g_autoptr(GVariant) bindings = g_variant_lookup_value(values, "shortcuts", G_VARIANT_TYPE("a(sa{sv})"));
    g_autoptr(GVariant) props = NULL;
    const char *id, *trigger = NULL;
    if (!bindings || g_variant_n_children(bindings) != 1) { failed(s); return; }
    g_variant_get_child(bindings, 0, "(&s@a{sv})", &id, &props);
    if (strcmp(id, s->talk ? "talk-ptt" : "quick-entry") || !g_variant_lookup(props, "trigger_description", "&s", &trigger) || !*trigger) {
        failed(s);
        return;
    }
    s->active = TRUE;
    result(s, s->talk ? "Hold the assigned shortcut to speak in an open Talk session." :
                       "Global shortcut is active. Check your desktop shortcut settings for the assigned keys.");
}

static void request(GlobalShortcut *s, gboolean bind)
{
    s->binding = bind;
    g_autofree char *unique = g_strdup(g_dbus_connection_get_unique_name(s->bus) + 1);
    g_strdelimit(unique, ".", '_');
    g_autofree char *token = g_uuid_string_random();
    g_strdelimit(token, "-", '_');
    s->request = g_strdup_printf(DESKTOP "/request/%s/%s", unique, token);
    s->response = g_dbus_connection_signal_subscribe(s->bus, s->owner, REQUEST,
        "Response", s->request, NULL, G_DBUS_SIGNAL_FLAGS_NONE, response, s, NULL);
    GVariantBuilder opts;
    g_variant_builder_init(&opts, G_VARIANT_TYPE_VARDICT);
    g_variant_builder_add(&opts, "{sv}", "handle_token", g_variant_new_string(token));
    GVariant *parameters;
    if (!bind) {
        s->session = g_strdup_printf(DESKTOP "/session/%s/%s", unique, token);
        g_variant_builder_add(&opts, "{sv}", "session_handle_token", g_variant_new_string(token));
        parameters = g_variant_new("(a{sv})", &opts);
    } else {
        GVariantBuilder shortcuts, props;
        g_variant_builder_init(&shortcuts, G_VARIANT_TYPE("a(sa{sv})"));
        g_variant_builder_init(&props, G_VARIANT_TYPE_VARDICT);
        g_autofree char *trigger = g_strdup_printf(s->talk ? "CTRL+ALT+%d" : "CTRL+ALT+SHIFT+%d", s->digit);
        g_variant_builder_add(&props, "{sv}", "description", g_variant_new_string(s->talk ? "Metiq Talk Push-to-Talk" : "Open Metiq Quick Entry"));
        g_variant_builder_add(&props, "{sv}", "preferred_trigger", g_variant_new_string(trigger));
        g_variant_builder_add(&shortcuts, "(sa{sv})", s->talk ? "talk-ptt" : "quick-entry", &props);
        parameters = g_variant_new("(oa(sa{sv})sa{sv})", s->session, &shortcuts, "", &opts);
    }
    g_dbus_connection_call(s->bus, s->owner, DESKTOP, SHORTCUTS,
        bind ? "BindShortcuts" : "CreateSession", parameters, G_VARIANT_TYPE("(o)"),
        G_DBUS_CALL_FLAGS_NONE, -1, NULL, request_returned, call_new(s));
}

static void appeared(GDBusConnection *bus, const char *name G_GNUC_UNUSED, const char *owner, gpointer data)
{
    GlobalShortcut *s = data;
    g_set_object(&s->bus, bus);
    s->owner = g_strdup(owner);
    s->activated = g_dbus_connection_signal_subscribe(bus, owner, SHORTCUTS,
        "Activated", DESKTOP, NULL, G_DBUS_SIGNAL_FLAGS_NONE, signal_activated, s, NULL);
    if (s->talk) s->deactivated = g_dbus_connection_signal_subscribe(bus, owner, SHORTCUTS,
        "Deactivated", DESKTOP, NULL, G_DBUS_SIGNAL_FLAGS_NONE, signal_activated, s, NULL);
    request(s, FALSE);
}

static void vanished(GDBusConnection *bus G_GNUC_UNUSED, const char *name G_GNUC_UNUSED, gpointer data)
{
    failed(data);
}

static GlobalShortcut *create_shortcut(GApplication *app, const char *config_path, gboolean talk)
{
    GlobalShortcut *s = g_new0(GlobalShortcut, 1);
    s->app = app;
    s->refs = 1;
    s->talk = talk;
    s->path = config_path ? g_strdup(config_path) : g_build_filename(g_get_user_config_dir(), "metiq", talk ? "talk-ptt" : "quick-entry", NULL);
    g_autofree char *value = NULL;
    gsize len = 0;
    if (g_file_get_contents(s->path, &value, &len, NULL) && len == 1 && *value >= '1' && *value <= '9') {
        s->digit = *value - '0';
        s->status = "Waiting for the desktop shortcut portal…";
        s->watch = g_bus_watch_name(G_BUS_TYPE_SESSION, PORTAL, G_BUS_NAME_WATCHER_FLAGS_AUTO_START,
                                   appeared, vanished, s, NULL);
    }
    return s;
}

GlobalShortcut *global_shortcut_new(GApplication *app, const char *path)
{
    return create_shortcut(app, path, FALSE);
}

GlobalShortcut *global_talk_shortcut_new(GApplication *app, const char *path,
                                         void (*pressed)(gboolean, gpointer), gpointer data)
{
    GlobalShortcut *s = create_shortcut(app, path, TRUE);
    s->talk_pressed = pressed;
    s->talk_context = data;
    return s;
}

void global_shortcut_free(GlobalShortcut *s)
{
    if (!s) return;
    reset(s);
    s->app = NULL;
    release(s);
}

int global_shortcut_digit(GlobalShortcut *s) { return s ? s->digit : 0; }
const char *global_shortcut_status(GlobalShortcut *s) { return s && s->status ? s->status : "Global shortcut is off."; }

void global_shortcut_configure(GlobalShortcut *s, int digit)
{
    if (!s || digit < 0 || digit > 9) return;
    reset(s);
    s->digit = digit;
    g_autofree char *dir = g_path_get_dirname(s->path);
    char value = '0' + digit;
    if (g_mkdir_with_parents(dir, 0700) || !g_file_set_contents_full(s->path, &value, 1,
            G_FILE_SET_CONTENTS_CONSISTENT, 0600, NULL)) {
        result(s, s->talk ? "Could not save the Talk shortcut. Hold F8 in Talk instead." :
                           "Could not save the global shortcut preference. Use the menu or Ctrl+Shift+J.");
        return;
    }
    result(s, digit ? "Waiting for the desktop shortcut portal…" : "Global shortcut is off.");
    if (digit)
        s->watch = g_bus_watch_name(G_BUS_TYPE_SESSION, PORTAL, G_BUS_NAME_WATCHER_FLAGS_AUTO_START,
                                   appeared, vanished, s, NULL);
}
