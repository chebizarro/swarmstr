#include <nostr-event.h>
#include <nostr-filter.h>
#include <nostr-keys.h>
#include <nostr-relay.h>
#include <nostr-subscription.h>
#include <nostr/nip11/nip11.h>
#include <nostr/nip46/nip46_client.h>
#include <nostr/nip46/nip46_uri.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <time.h>

static void require(int ok, const char *step)
{
    if (!ok) { fprintf(stderr, "FAIL %s\n", step); exit(1); }
}

static void *receive(GoChannel *channel)
{
    void *item = NULL;
    require(go_channel_receive(channel, &item) == 0, "channel receive");
    return item;
}

static void auth_sign(NostrRelayAuthRequest *request, void *secret)
{
    NostrEvent *event = nostr_event_copy(nostr_relay_auth_request_get_event(request));
    require(event && !nostr_event_sign(event, secret), "sign AUTH");
    require(nostr_relay_auth_request_complete(request, event, NULL), "send AUTH");
    nostr_event_free(event);
}

static void auth_result(NostrRelay *relay, const NostrRelayAuthResult *result, void *channel)
{
    (void)relay;
    require(result->state == NOSTR_RELAY_AUTH_STATE_ACCEPTED && !strcmp(result->challenge, "w57-challenge") &&
            !strcmp(result->reason, "auth accepted"), "AUTH matching OK flag and message");
    require(!go_channel_send(channel, NULL), "AUTH result delivery");
}

struct dispositions { const char *id; GoChannel *ack; };

static void publish_result(const char *id, bool ok, const char *reason, void *data)
{
    struct dispositions *d = data;
    if (strcmp(id, d->id)) return;
    require(!strcmp(reason, ok ? "stored: fixture" : "auth-required: publish"), "EVENT OK message");
    require(!go_channel_send(d->ack, (void *)(intptr_t)(ok ? 1 : -1)), "EVENT OK delivery");
}

static void state(NostrRelay *relay, NostrRelayConnectionState old_state,
                  NostrRelayConnectionState new_state, void *channel)
{
    (void)old_state;
    if (new_state == NOSTR_RELAY_STATE_BACKOFF)
        require(!go_channel_send(channel, (void *)(intptr_t)nostr_relay_get_reconnect_attempt(relay)),
                "BACKOFF delivery");
}

static void event(NostrSubscription *sub, const char *author, const char *content)
{
    NostrEvent *ev = receive(nostr_subscription_get_events_channel(sub));
    require(ev && nostr_event_validate(ev, NULL) == NOSTR_EVENT_VALIDATION_OK &&
            !strcmp(ev->pubkey, author) && ev->kind == 1 && !strcmp(ev->content, content), "verified EVENT in order");
    nostr_event_free(ev);
}

static void backfill(NostrSubscription *sub, const char *author, const char *a, const char *b)
{
    event(sub, author, a);
    event(sub, author, b); // The relay repeats a before b. No duplicate may displace b.
    receive(nostr_subscription_get_eose_channel(sub));
}

static void relay_probe(const char *url, const char *author)
{
    char metadata_url[128];
    require(!strncmp(url, "ws://127.0.0.1:", strlen("ws://127.0.0.1:")) &&
            strlen(url) + 2 < sizeof metadata_url, "local relay URL");
    snprintf(metadata_url, sizeof metadata_url, "http%s", url + 2);
    RelayInformationDocument *info = nostr_nip11_fetch_info(metadata_url);
    require(info && info->limitation && info->limitation->auth_required && !info->limitation->payment_required,
            "NIP-11 relay eligibility");
    bool supports_auth = false;
    for (int i = 0; i < info->supported_nips_count; i++) supports_auth |= info->supported_nips[i] == 42;
    require(supports_auth, "NIP-11 declares NIP-42 support");
    nostr_nip11_free_info(info);
    char *key = nostr_key_generate_private(), *pub = key ? nostr_key_get_public(key) : NULL;
    require(pub != NULL, "ephemeral relay key");
    NostrEvent *pub_event = nostr_event_new();
    require(pub_event != NULL, "publish event");
    nostr_event_set_kind(pub_event, 1);
    nostr_event_set_created_at(pub_event, time(NULL));
    nostr_event_set_content(pub_event, "w57 publication");
    require(!nostr_event_sign(pub_event, key), "sign publication");
    GoChannel *auth = go_channel_create(1), *retries = go_channel_create(4);
    struct dispositions d = {pub_event->id, go_channel_create(2)};
    NostrRelay *relay = nostr_relay_new(NULL, url, NULL);
    NostrRelayReconnectPolicy policy = {.initial_delay_ms = 100, .max_delay_ms = 400};
    require(relay && auth && retries && d.ack && nostr_relay_set_reconnect_policy(relay, &policy), "relay setup");
    nostr_relay_set_ok_callback(relay, publish_result, &d);
    nostr_relay_set_state_callback(relay, state, retries);
    nostr_relay_set_auth_result_callback_full(relay, auth_result, auth, NULL);
    require(nostr_relay_set_auth_signer_full(relay, NOSTR_RELAY_AUTH_ON_DEMAND, 1, pub, auth_sign, key, NULL), "register AUTH signer");
    require(nostr_relay_connect(relay, NULL) && nostr_relay_wait_established(relay, 5000, NULL), "WebSocket established");
    NostrFilter *filter = nostr_filter_new();
    NostrFilters *filters = nostr_filters_new();
    int kind = 1;
    require(filter && filters, "filter allocation");
    nostr_filter_set_kinds(filter, &kind, 1);
    nostr_filter_set_authors(filter, &author, 1);
    nostr_filter_set_limit(filter, 8);
    nostr_filter_set_since_i64(filter, time(NULL) - 60);
    require(nostr_filters_add(filters, filter), "scoped filter");
    nostr_filter_free(filter);
    NostrSubscription *sub = nostr_relay_prepare_subscription(relay, NULL, filters);
    require(sub && nostr_subscription_fire(sub, NULL), "initial REQ");
    char *closed = receive(nostr_subscription_get_closed_channel(sub));
    require(closed && !strcmp(closed, "auth-required: subscribe"), "CLOSED reason");
    free(closed);
    nostr_relay_publish(relay, pub_event);
    require((intptr_t)receive(d.ack) == -1, "negative publication OK");
    receive(auth);
    // CLOSED terminates this subscription; do not refire the closed handle.
    nostr_subscription_free(sub);
    sub = nostr_relay_prepare_subscription(relay, NULL, filters);
    require(sub && nostr_subscription_fire(sub, NULL), "new REQ after AUTH acceptance");
    nostr_relay_publish(relay, pub_event);
    require((intptr_t)receive(d.ack) == 1, "positive retry OK");
    backfill(sub, author, "history", "history tail");
    event(sub, author, "realtime");
    puts("history complete");
    fflush(stdout);
    require((intptr_t)receive(retries) == 1 && (intptr_t)receive(retries) == 2, "exponential backoff attempts");
    backfill(sub, author, "reconnect", "reconnect tail");
    Error *close_error = NULL;
    nostr_subscription_close(sub, &close_error);
    require(!close_error, "send CLOSE");
    require(getchar() == '\n', "relay observed CLOSE");
    nostr_subscription_free(sub);
    require(nostr_relay_close(relay, NULL), "relay close");
    nostr_filters_free(filters);
    nostr_relay_free(relay);
    go_channel_unref(d.ack);
    go_channel_unref(auth);
    go_channel_unref(retries);
    nostr_event_free(pub_event);
    free(key);
    free(pub);
    fputs("PASS relay recovery\n", stderr);
}

static void signer_closed(NostrNip46Session *session, const char *result, const char *error, void *data)
{
    (void)session;
    require(!result && error && strstr(error, "restricted: signer subscription closed"),
            "pending signer RPC must surface the terminal CLOSED reason, not a timeout");
    free((void *)error);
    require(!go_channel_send(data, NULL), "terminal signer outcome");
}

static void signer_probe(const char *mode, const char *input, const char *expected)
{
    NostrNip46Session *session = nostr_nip46_client_new();
    require(session != NULL, "new signer session");
    const int invite = !strcmp(mode, "invite");
    if (invite) {
        const char *relays[] = {input};
        char *uri = NULL, *peer = NULL;
        NostrNip46ConnectURI parsed;
        require(!nostr_nip46_client_new_qr_session(session, relays, 1, "get_public_key,sign_event:1", NULL, &uri) &&
                !nostr_nip46_uri_parse_connect(uri, &parsed), "create QR invite");
        require(!nostr_nip46_client_start(session), "start invite session");
        puts(uri); // Private pipe to the isolated signer fixture, never logged.
        fflush(stdout);
        require(!nostr_nip46_client_await_connect(session, parsed.secret, 6000, &peer) && peer, "signer-initiated pairing");
        nostr_nip46_uri_connect_free(&parsed);
        free(peer);
        free(uri);
    } else {
        require(!nostr_nip46_client_connect(session, input, "get_public_key,sign_event:1"), "configure bunker");
        require(!nostr_nip46_client_start(session), "start bunker session");
        char *result = NULL;
        require(!nostr_nip46_client_connect_rpc(session, "fixture-secret", "get_public_key,sign_event:1", &result),
                "client-initiated pairing");
        free(result);
    }
    if (!strcmp(mode, "bunker-closed")) {
        GoChannel *terminal = go_channel_create(1);
        require(terminal != NULL, "terminal result channel");
        // A deadline is a failure bound, never a successful CLOSED outcome.
        nostr_nip46_client_set_timeout(session, 3000);
        nostr_nip46_client_get_public_key_rpc_async(session, signer_closed, terminal);
        receive(terminal);
        nostr_nip46_session_free(session);
        go_channel_unref(terminal);
        fputs("PASS signer CLOSED\n", stderr);
        return;
    }
    char *pub = NULL, *signed_json = NULL;
    require(!nostr_nip46_client_get_public_key_rpc(session, &pub) && pub && !strcmp(pub, expected), "remote identity");
    const char *event_json = "{\"kind\":1,\"created_at\":1700000000,\"tags\":[],\"content\":\"loopback fixture\"}";
    require(!nostr_nip46_client_sign_event(session, event_json, &signed_json) && signed_json, "remote signing");
    NostrEvent *ev = nostr_event_new();
    require(ev && nostr_event_deserialize_signed(ev, signed_json, NULL) == NOSTR_EVENT_VALIDATION_OK &&
            nostr_event_validate(ev, NULL) == NOSTR_EVENT_VALIDATION_OK && !strcmp(ev->pubkey, expected) &&
            ev->kind == 1 && ev->created_at == 1700000000 && !strcmp(ev->content, "loopback fixture"), "verify remote signature");
    nostr_event_free(ev);
    free(pub);
    free(signed_json);
    nostr_nip46_session_free(session);
    fprintf(stderr, "PASS signer %s\n", mode);
}

int main(int argc, char **argv)
{
    if (argc != 4) return 2;
    if (!strcmp(argv[1], "relay")) relay_probe(argv[2], argv[3]);
    else if (!strcmp(argv[1], "bunker") || !strcmp(argv[1], "invite") || !strcmp(argv[1], "bunker-closed"))
        signer_probe(argv[1], argv[2], argv[3]);
    else return 2;
    return 0;
}
