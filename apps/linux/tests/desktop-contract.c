#include "desktop-features.generated.h"

#include <assert.h>
#include <string.h>

#define COUNT(a) (sizeof(a) / sizeof((a)[0]))

int main(void)
{
    bool history = false, blocked = false, chat = false, history_def = false;
    assert(METIQ_DESKTOP_PROTOCOL == 4);
    assert(strcmp(metiq_desktop_routes[0], METIQ_DESKTOP_ROUTE_overview) == 0);
    for (size_t i = 0; i < COUNT(metiq_desktop_methods); i++) {
        const MetiqDesktopMethodRule *m = &metiq_desktop_methods[i];
        if (strcmp(m->name, METIQ_DESKTOP_METHOD_chat_history) == 0) {
            assert(m->params_required);
            assert(m->request_def && strcmp(m->request_def, "ChatHistory") == 0);
            history = true;
        }
    }
    for (size_t i = 0; i < COUNT(metiq_desktop_events); i++) {
        const MetiqDesktopEventRule *e = &metiq_desktop_events[i];
        if (strcmp(e->name, METIQ_DESKTOP_EVENT_chat) == 0) {
            assert(e->payload_def && strcmp(e->payload_def, "Chat") == 0);
            chat = true;
        }
    }
    for (size_t i = 0; i < COUNT(metiq_desktop_schema_defs); i++) {
        const MetiqDesktopSchemaDef *s = &metiq_desktop_schema_defs[i];
        if (strcmp(s->name, "ChatHistory") == 0) {
            assert(strstr(s->json, "\"beforeCursor\""));
            history_def = true;
        }
    }
    for (size_t i = 0; i < COUNT(metiq_desktop_features); i++) {
        const MetiqDesktopFeatureRule *f = &metiq_desktop_features[i];
        if (strcmp(f->status, "planned") == 0 || strcmp(f->status, "unqualified") == 0) {
            assert(f->minimum_daemon_build == NULL);
            blocked = true;
        }
    }
    assert(history && blocked && chat && history_def);
    return 0;
}
