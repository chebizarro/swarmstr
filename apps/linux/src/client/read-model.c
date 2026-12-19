#include "private.h"
#include <string.h>

gboolean metiq_chat_preview_apply(MetiqChatPreview *p, guint64 generation, const json_t *chat)
{
    if (!generation || p->terminal || p->interrupted || !valid("Chat", chat))
        return FALSE;
    const char *session = str(chat, "sessionKey"), *run = str(chat, "runId");
    const char *state = str(chat, "state");
    gint64 seq = json_integer_value(get(chat, "seq"));
    if (p->generation && (p->generation != generation || strcmp(p->session, session) ||
                          strcmp(p->run, run) || seq <= p->seq))
        return FALSE;
    if (!p->generation) {
        p->generation = generation;
        p->session = g_strdup(session);
        p->run = g_strdup(run);
        p->text = g_strdup("");
    }
    if (!strcmp(state, "delta")) {
        const char *delta = str(chat, "deltaText");
        gboolean replace = json_is_true(get(chat, "replace"));
        if (strlen(delta) + (replace ? 0 : strlen(p->text)) > FRAME_MAX) {
            p->interrupted = TRUE;
            return FALSE;
        }
        gchar *text = replace ? g_strdup(delta) : g_strconcat(p->text, delta, NULL);
        g_free(p->text);
        p->text = text;
    }
    g_free(p->state);
    p->state = g_strdup(state);
    p->seq = seq;
    p->terminal = strcmp(state, "status") && strcmp(state, "delta");
    return TRUE;
}

void metiq_chat_preview_interrupt(MetiqChatPreview *p)
{
    if (p->generation && !p->terminal) p->interrupted = TRUE;
}

void metiq_chat_preview_clear(MetiqChatPreview *p)
{
    g_free(p->session);
    g_free(p->run);
    g_free(p->text);
    g_free(p->state);
    *p = (MetiqChatPreview){0};
}

json_t *metiq_history_params(MetiqClient *client, const gchar *session, const json_t *prev)
{
    if (!session || !*session) return NULL;
    json_t *params = json_pack("{s:s}", "sessionKey", session);
    if (json_is_true(get(get(metiq_client_hello(client), "features"), "chatHistoryDelta")) &&
        !g_strcmp0(str(prev, "sessionKey"), session) && str(prev, "deltaCursor")) {
        json_object_set(params, "cursor", get(prev, "deltaCursor"));
        if (json_is_object(get(prev, "stateRevision")))
            json_object_set(params, "knownState", get(prev, "stateRevision"));
    }
    return params;
}
