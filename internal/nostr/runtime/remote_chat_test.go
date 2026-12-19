package runtime

import (
	"context"
	"testing"
	"time"

	nostr "fiatjaf.com/nostr"
	"github.com/coder/websocket"
	"metiq/internal/testutil"
)

func TestRemoteChatEOSEIsNotTerminal(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	server, client := testutil.NewTestKeyPair(t), testutil.NewTestKeyPair(t)
	transport := RemoteChatTransport{Keyer: server.Keyer, PubKey: server.PublicKey}
	makeWrap := func(sender nostr.PubKey) nostr.Event {
		rumor := nostr.Event{Kind: KindRemoteChatInput, PubKey: sender, CreatedAt: nostr.Now(), Tags: nostr.Tags{{"p", server.PublicKey.Hex()}}, Content: `{"v":1,"message_id":"m01","session":"session-a","text":"hello"}`}
		rumor.ID = rumor.GetID()
		wrap, err := wrapPrivateRumor(ctx, client.Keyer, server.PublicKey, rumor, nil)
		if err != nil {
			t.Fatal(err)
		}
		return wrap
	}
	forged := makeWrap(server.PublicKey) // valid seal signed by client, forged rumor sender
	live := makeWrap(client.PublicKey)
	url := protectedFixture(t, ctx, func(conn *websocket.Conn, relay string) {
		auth := fixtureAUTH(t, ctx, conn, relay, "chat-eose")
		fixtureWrite(t, ctx, conn, []any{"OK", auth.ID.Hex(), true, ""})
		req, ok := fixtureRead(t, ctx, conn).(*nostr.ReqEnvelope)
		if !ok {
			t.Error("missing chat REQ")
			return
		}
		if len(req.Filters) != 1 {
			t.Error("expected one filter")
			return
		}
		f := req.Filters[0]
		if len(f.Kinds) != 1 || f.Kinds[0] != nostr.KindGiftWrap || f.Limit != 256 || f.Since == 0 || len(f.Tags["p"]) != 1 || f.Tags["p"][0] != server.PublicKey.Hex() {
			t.Errorf("unscoped filter: %+v", f)
		}
		sub := req.SubscriptionID
		fixtureWrite(t, ctx, conn, []any{"EOSE", sub})
		fixtureWrite(t, ctx, conn, nostr.EventEnvelope{SubscriptionID: &sub, Event: forged})
		fixtureWrite(t, ctx, conn, nostr.EventEnvelope{SubscriptionID: &sub, Event: live})
		fixtureWrite(t, ctx, conn, []any{"CLOSED", sub, "restricted: fixture done"})
		_, _, _ = conn.Read(ctx)
	})
	var received []nostr.Event
	eose, err := transport.listen(ctx, url, func(_ context.Context, rumor nostr.Event) error { received = append(received, rumor); return nil })
	if !eose || len(received) != 1 || received[0].PubKey != client.PublicKey || err == nil {
		t.Fatalf("EOSE=%t, events=%+v, err=%v", eose, received, err)
	}
}

func TestRemoteChatInputSchema(t *testing.T) {
	for _, bad := range []string{
		`{"v":1,"v":1,"message_id":"m01","session":"s","text":"hi"}`,
		`{"v":1,"message_id":"m01","session":"s","text":"hi","approve":true}`,
		`{"v":1,"message_id":"m01","session":"s","text":null}`,
		`{"v":2,"message_id":"m01","session":"s","text":"hi"}`,
	} {
		if _, err := DecodeRemoteChatInput(bad); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}
