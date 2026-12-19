#pragma once

#include "metiq-relay-chat.h"
#include <jansson.h>
#include <nostr-tag.h>
#include <stdlib.h>

G_DEFINE_AUTOPTR_CLEANUP_FUNC(NostrEvent, nostr_event_free)
G_DEFINE_AUTOPTR_CLEANUP_FUNC(json_t, json_decref)

#define CHAT_INPUT 1450
#define CHAT_RUN 1451
#define CHAT_WRAP 1059
#define CHAT_HISTORY (72 * 60 * 60)
#define CHAT_MAX_FRAME (256 * 1024)

static inline gint64 chat_now(void) { return g_get_real_time() / G_USEC_PER_SEC; }
static inline gboolean chat_current(gint64 ts) {
    gint64 now = chat_now();
    return ts >= now - CHAT_HISTORY && ts <= now + 300;
}
static inline const char *chat_str(const json_t *value) {
    return json_string_value(value);
}

gboolean chat_id(const char *s);
gboolean chat_input_text(const char *s);
NostrEvent *chat_parse_event(json_t *, gboolean signed_event);
NostrEvent *chat_event(int kind, const char *pubkey, gint64 timestamp,
                       NostrTags *tags, const char *content);
gboolean chat_sign(const MetiqRelaySigner *, NostrEvent *);
json_t *chat_wrap_input(const MetiqRelaySigner *, const char *self, const char *daemon,
                        const char *session, const char *mid, const char *text, char id[65]);
json_t *chat_unwrap_run(const MetiqRelaySigner *, const NostrEvent *, const char *self,
                        const char *daemon, const char *session, char rumor_id[65]);
gboolean chat_recipient(const NostrEvent *, const char *pubkey);

/* Test-only entry point in the fixture build. Both HTTP and WS are confined
 * to literal 127.0.0.1; exercises the same discovery and session machinery. */
#ifdef METIQ_RELAY_FIXTURE
MetiqRelayChat *chat_fixture_new(const char *, const char *, const char *, const char *const *,
                                 const MetiqRelaySigner *, const MetiqRelayCallbacks *, GError **);
#endif
