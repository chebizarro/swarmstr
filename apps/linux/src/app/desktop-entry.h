#pragma once
#include <gio/gio.h>

typedef struct {
    char *profile;
    const char *section;
    const char *feature;
    char *session;
} DesktopLink;
DesktopLink *desktop_link_parse(const char *);
void desktop_link_free(DesktopLink *);
G_DEFINE_AUTOPTR_CLEANUP_FUNC(DesktopLink, desktop_link_free)

typedef enum { LINK_WAIT, LINK_INERT, LINK_NAVIGATE } LinkResolution;
LinkResolution desktop_link_resolve(const DesktopLink *, gboolean loaded, gboolean known,
                                    gboolean authenticating, gboolean allowed, gboolean sessions_ready,
                                    gboolean sessions_allowed, gboolean has_session);

typedef struct GlobalShortcut GlobalShortcut;
GlobalShortcut *global_talk_shortcut_new(GApplication *, const char *config_path,
                                        void (*pressed)(gboolean, gpointer), gpointer data);
GlobalShortcut *global_shortcut_new(GApplication *, const char *config_path);
void global_shortcut_free(GlobalShortcut *);
int global_shortcut_digit(GlobalShortcut *);
const char *global_shortcut_status(GlobalShortcut *);
void global_shortcut_configure(GlobalShortcut *, int);
