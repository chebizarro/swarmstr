#include "desktop-entry.h"
#include "desktop-features.generated.h"
#include <string.h>

static const struct { const char *section, *feature; } routes[] = {
    {METIQ_DESKTOP_ROUTE_overview, METIQ_DESKTOP_FEATURE_daemon_health},
    {METIQ_DESKTOP_ROUTE_chat, METIQ_DESKTOP_FEATURE_history},
    {METIQ_DESKTOP_ROUTE_tasks, METIQ_DESKTOP_FEATURE_task_read},
    {METIQ_DESKTOP_ROUTE_routines, METIQ_DESKTOP_FEATURE_routine_read},
    {METIQ_DESKTOP_ROUTE_library, METIQ_DESKTOP_FEATURE_artifact_library},
    {METIQ_DESKTOP_ROUTE_capabilities, METIQ_DESKTOP_FEATURE_plugins_read},
    {METIQ_DESKTOP_ROUTE_connections, METIQ_DESKTOP_FEATURE_channels_read},
    {METIQ_DESKTOP_ROUTE_settings, METIQ_DESKTOP_FEATURE_typed_settings_read},
    {METIQ_DESKTOP_ROUTE_diagnostics, METIQ_DESKTOP_FEATURE_capability_report},
    {METIQ_DESKTOP_ROUTE_workspace, METIQ_DESKTOP_FEATURE_worktree_list}
};

DesktopLink *desktop_link_parse(const char *raw)
{
    const char prefix[] = "metiq://open?";
    if (!raw || strlen(raw) > 2048 || !g_str_has_prefix(raw, prefix)) return NULL;
    for (const unsigned char *c = (const unsigned char *)raw; *c; c++)
        if (*c < 33 || *c > 126 || *c == '#') return NULL;
    g_auto(GStrv) fields = g_strsplit(raw + sizeof(prefix) - 1, "&", -1);
    g_autofree char *profile = NULL, *section = NULL, *session = NULL;
    for (guint i = 0; fields[i]; i++) {
        const char *eq = strchr(fields[i], '=');
        if (!eq || strchr(eq + 1, '=')) return NULL;
        g_autofree char *key = g_uri_unescape_segment(fields[i], eq, NULL);
        g_autofree char *value = g_uri_unescape_string(eq + 1, NULL);
        if (!key || !value || !*value) return NULL;
        char **slot = !strcmp(key, "profile") ? &profile : !strcmp(key, "section") ? &section :
                      !strcmp(key, "session") ? &session : NULL;
        if (!slot || *slot) return NULL;
        *slot = g_steal_pointer(&value);
    }
    if (!profile || !section || !g_uuid_string_is_valid(profile)) return NULL;
    if (session && (strcmp(section, METIQ_DESKTOP_ROUTE_chat) || strlen(session) > 512 ||
        !g_ascii_strncasecmp(session, "nsec1", 5) || !g_ascii_strncasecmp(session, "ncryptsec1", 10) ||
        !g_regex_match_simple("\\A(?:[A-Za-z0-9_-]+|agent:[A-Za-z0-9_-][A-Za-z0-9_.-]*(?::[A-Za-z0-9_-][A-Za-z0-9_.-]*)+)\\z",
                              session, G_REGEX_RAW, 0))) return NULL;
    for (guint i = 0; i < G_N_ELEMENTS(routes); i++) {
        if (strcmp(section, routes[i].section)) continue;
        DesktopLink *link = g_new0(DesktopLink, 1);
        *link = (DesktopLink){g_ascii_strdown(profile, -1), routes[i].section, routes[i].feature,
                              g_steal_pointer(&session)};
        return link;
    }
    return NULL;
}

void desktop_link_free(DesktopLink *link)
{
    if (!link) return;
    g_free(link->profile);
    g_free(link->session);
    g_free(link);
}

LinkResolution desktop_link_resolve(const DesktopLink *link, gboolean loaded, gboolean known,
                                    gboolean authenticating, gboolean allowed, gboolean sessions_ready,
                                    gboolean sessions_allowed, gboolean has_session)
{
    if (!link) return LINK_INERT;
    if (!loaded) return LINK_WAIT;
    if (!known) return LINK_INERT;
    if (authenticating) return LINK_WAIT;
    if (!allowed) return LINK_INERT;
    if (!link->session) return LINK_NAVIGATE;
    if (!sessions_allowed) return LINK_INERT;
    if (!sessions_ready) return LINK_WAIT;
    return has_session ? LINK_NAVIGATE : LINK_INERT;
}
