#include "wire.h"
#include <nostr-keys.h>
#include <nostr/nip44/nip44.h>
#include <sodium.h>
#include <string.h>

/* Public test key (scalar 1). Never access a signer service or vault. */
static const char key[] = "0000000000000000000000000000000000000000000000000000000000000001";
static gboolean sign_event(gpointer p, NostrEvent *event) {
    (void)p;
    return nostr_event_sign(event, key) == 0;
}

static gboolean fixture_encrypt(gpointer p, const char *other, const char *text, char **out) {
    const guint8 *sk = p;
    guint8 peer[32];
    return !sodium_hex2bin(peer, sizeof peer, other, 64, NULL, NULL, NULL) &&
        !nostr_nip44_encrypt_v2(sk, peer, (const guint8 *)text, strlen(text), out);
}

static gboolean decrypt(gpointer p, const char *other, const char *text, guint8 **out, gsize *n) {
    const guint8 *sk = p;
    guint8 peer[32];
    return !sodium_hex2bin(peer, sizeof peer, other, 64, NULL, NULL, NULL) &&
        !nostr_nip44_decrypt_v2(sk, peer, text, out, n);
}

typedef struct {
    const char *mode;
    GMainLoop *loop;
    char *mid;
    guint live, backfill, runs, acks, closes;
} Fixture;

static void run(MetiqRelayChat *c, const MetiqRelayRun *snap, gpointer p) {
    (void)c;
    Fixture *f = p;
    g_assert_cmpstr(f->mode, ==, "exchange");
    g_assert_cmpstr(snap->message_id, ==, f->mid);
    g_assert_cmpstr(snap->run_id, ==, "fixture-run");
    switch (++f->runs) {
    case 1:
        g_assert_cmpstr(snap->state, ==, "status");
        g_assert_true(snap->backfill);
        g_assert_cmpuint(f->acks, ==, 1);
        break;
    case 2:
        g_assert_cmpstr(snap->state, ==, "delta");
        g_assert_cmpstr(snap->text, ==, "draft");
        g_assert_false(snap->backfill);
        break;
    case 3:
        g_assert_cmpstr(snap->state, ==, "final");
        g_assert_cmpstr(snap->text, ==, "hello back");
        g_assert_false(snap->backfill);
        break;
    default: g_assert_not_reached();
    }
}

static void notice(MetiqRelayChat *c, MetiqRelayNotice kind, const char *url,
                   const char *mid, const char *reason, const char *parameter, gpointer p) {
    (void)url;
    Fixture *f = p;
    g_autoptr(GError) err = NULL;
    gboolean exchange = !strcmp(f->mode, "exchange");
    gboolean cleanup = !strcmp(f->mode, "cleanup");
    if (kind == METIQ_RELAY_BACKFILL) {
        g_assert_cmpuint(++f->backfill, ==, 1);
        if (exchange || cleanup) {
            f->mid = metiq_relay_chat_send(c, "hello \"Go\" ☃", &err);
            g_assert_no_error(err);
            g_assert_nonnull(f->mid);
        }
    } else if (kind == METIQ_RELAY_LIVE) {
        g_assert_cmpuint(++f->live, ==, 1);
        if (cleanup) {
            g_assert_cmpuint(f->acks, ==, 1);
            g_assert_cmpuint(f->runs, ==, 0);
            metiq_relay_chat_stop(c);
            g_main_loop_quit(f->loop);
        }
    } else if (kind == METIQ_RELAY_PUBLISH_OK || kind == METIQ_RELAY_PUBLISH_REJECTED) {
        g_assert_true(exchange || cleanup);
        g_assert_cmpstr(mid, ==, f->mid);
        g_assert_cmpuint(++f->acks, ==, 1);
        g_assert_cmpint(kind, ==, cleanup ? METIQ_RELAY_PUBLISH_OK : METIQ_RELAY_PUBLISH_REJECTED);
        if (cleanup) g_assert_cmpstr(reason, ==, "stored: relay only");
        else g_assert_cmpstr(reason, ==, "rate-limited: fixture rejects the ACK");
        g_assert_cmpuint(f->runs, ==, 0);
    } else if (kind == METIQ_RELAY_CLOSED) {
        g_assert_cmpuint(++f->closes, ==, 1);
        if (exchange) {
            g_assert_null(parameter);
            g_assert_cmpstr(reason, ==, "restricted: policy fixture: preserve suffix");
            g_assert_cmpuint(f->runs, ==, 3);
            g_assert_cmpuint(f->live, ==, 1);
            metiq_relay_chat_stop(c);
            g_main_loop_quit(f->loop);
        } else {
            g_assert_cmpstr(reason, ==, "rate-limited: reconnect fixture");
            g_assert_cmpstr(parameter, ==, "\"extended parameter\"");
        }
    } else if (kind == METIQ_RELAY_AUTH_REJECTED) {
        g_assert_false(exchange || cleanup);
        g_assert_cmpuint(f->closes, ==, 1);
        g_assert_cmpstr(reason, ==, "restricted: second socket denied");
        g_assert_null(metiq_relay_chat_send(c, "must not send", &err));
        g_assert_error(err, G_IO_ERROR, G_IO_ERROR_NOT_CONNECTED);
        metiq_relay_chat_stop(c);
        g_main_loop_quit(f->loop);
    } else if (kind == METIQ_RELAY_INELIGIBLE && !strcmp(f->mode, "ineligible")) {
        g_assert_cmpuint(f->backfill, ==, 0);
        metiq_relay_chat_stop(c);
        g_main_loop_quit(f->loop);
    } else {
        g_error("unexpected relay notice %d: %s", kind, reason);
    }
}

int main(int argc, char **argv) {
    g_assert_cmpint(argc, ==, 4);
    g_assert_cmpint(sodium_init(), >=, 0);
    guint8 sk[32];
    g_assert_cmpint(sodium_hex2bin(sk, sizeof sk, key, 64, NULL, NULL, NULL), ==, 0);
    g_autofree char *self = nostr_key_get_public(key);
    g_autoptr(GMainLoop) loop = g_main_loop_new(NULL, FALSE);
    Fixture fixture = { .mode = argv[1], .loop = loop };
    const char *urls[] = { argv[2], NULL };
    MetiqRelaySigner signer = { sign_event, fixture_encrypt, decrypt, sk };
    MetiqRelayCallbacks cb = { notice, run, &fixture };
    g_autoptr(GError) err = NULL;
    g_assert_null(metiq_relay_chat_new(self, argv[3], "session-a", urls, &signer, &cb, &err));
    g_assert_error(err, G_IO_ERROR, G_IO_ERROR_NOT_SUPPORTED);
    g_clear_error(&err);
    g_autoptr(MetiqRelayChat) chat = chat_fixture_new(self, argv[3], "session-a", urls, &signer, &cb, &err);
    g_assert_no_error(err);
    g_assert_nonnull(chat);
    g_assert_null(metiq_relay_chat_send(chat, "before AUTH", &err));
    g_assert_error(err, G_IO_ERROR, G_IO_ERROR_NOT_CONNECTED);
    metiq_relay_chat_start(chat);
    g_main_loop_run(loop);
    metiq_relay_chat_stop(chat);
    g_free(fixture.mid);
    sodium_memzero(sk, sizeof sk);
    return 0;
}
