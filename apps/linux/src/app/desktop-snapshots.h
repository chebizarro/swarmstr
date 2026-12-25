#pragma once
#include <jansson.h>
#include <glib.h>

typedef struct {
    json_t *latest, *older;
    char *before;
} DesktopHistory;

void desktop_history_clear(DesktopHistory *history);
gboolean desktop_history_apply(DesktopHistory *, const char *session, const json_t *reply, const json_t *request);
gboolean desktop_history_prepend(DesktopHistory *, const char *session, const json_t *reply, const char *before);
json_t *desktop_history_display(const DesktopHistory *);
json_t *desktop_history_save(const DesktopHistory *);
json_t *desktop_sessions_save(const json_t *);
gboolean desktop_saved_session(const json_t *, const char *session);
