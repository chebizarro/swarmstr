package runtime

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	nostr "fiatjaf.com/nostr"
	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"metiq/internal/testutil"
)

func TestProtectedRelayAUTHAndExtendedCLOSED(t *testing.T) {
	for _, reason := range []string{"auth-required: expired", "restricted: denied", "rate-limited: slow down"} {
		t.Run(reason, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			key := testutil.NewTestKeyPair(t)
			evt := nostr.Event{Kind: 30078, CreatedAt: nostr.Now(), Tags: nostr.Tags{{"d", "fixture"}}}
			key.SignEvent(t, &evt)
			wantAccepted := !strings.HasPrefix(reason, "restricted:")
			wantOK := "stored"
			if !wantAccepted {
				wantOK = reason
			}
			url := protectedFixture(t, ctx, func(conn *websocket.Conn, relay string) {
				auth := fixtureAUTH(t, ctx, conn, relay, "fresh")
				if auth.PubKey != evt.PubKey {
					t.Error("unexpected AUTH signer")
				}
				fixtureWrite(t, ctx, conn, []any{"OK", evt.ID.Hex(), true, "not the AUTH id"})
				fixtureWrite(t, ctx, conn, []any{"OK", auth.ID.Hex(), true, "authenticated"})
				publish, ok := fixtureRead(t, ctx, conn).(*nostr.EventEnvelope)
				if !ok || publish.Event.ID != evt.ID {
					t.Errorf("EVENT = %+v", publish)
					return
				}
				fixtureWrite(t, ctx, conn, []any{"OK", evt.ID.Hex(), wantAccepted, wantOK})
				req, ok := fixtureRead(t, ctx, conn).(*nostr.ReqEnvelope)
				if !ok || req.SubscriptionID == "" {
					t.Errorf("REQ = %+v", req)
					return
				}
				fixtureWrite(t, ctx, conn, []any{"CLOSED", req.SubscriptionID, reason, "250"})
				_, _, _ = conn.Read(ctx)
			})
			conn, err := DialProtectedRelay(ctx, url, key.Keyer)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			ack, err := conn.Publish(ctx, evt)
			if err != nil || ack.OK != wantAccepted || ack.Reason != wantOK {
				t.Fatalf("publish = %+v, %v", ack, err)
			}
			err = conn.Subscribe(ctx, nostr.Filter{Kinds: []nostr.Kind{30078}}, func(*nostr.Event) bool { t.Error("unexpected event"); return true })
			var closed *RelayClosedError
			prefix, _, _ := strings.Cut(reason, ":")
			if !errors.As(err, &closed) || closed.Reason != reason || closed.Prefix != prefix || string(closed.Parameter) != `"250"` {
				t.Fatalf("CLOSED = %#v, %v", closed, err)
			}
		})
	}
}

func TestProtectedRelayAUTHRejectionDoesNotReuseReadiness(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	key := testutil.NewTestKeyPair(t)
	var connections atomic.Int32
	url := protectedFixture(t, ctx, func(conn *websocket.Conn, relay string) {
		accept := connections.Add(1) == 1
		challenge := "initial"
		if !accept {
			challenge = "reconnect"
		}
		auth := fixtureAUTH(t, ctx, conn, relay, challenge)
		fixtureWrite(t, ctx, conn, []any{"OK", auth.ID.Hex(), accept, "restricted: test"})
		if _, data, err := conn.Read(ctx); err == nil {
			t.Errorf("unexpected application frame: %s", data)
		}
	})
	for _, accept := range []bool{true, false} {
		conn, err := DialProtectedRelay(ctx, url, key.Keyer)
		if conn != nil {
			conn.Close()
		}
		if accept && err != nil || !accept && (conn != nil || err == nil || !strings.Contains(err.Error(), "restricted:")) {
			t.Fatalf("accept=%v: relay=%v, err=%v", accept, conn, err)
		}
	}
}

func protectedFixture(t *testing.T, ctx context.Context, serve func(*websocket.Conn, string)) string {
	t.Helper()
	var handlers sync.WaitGroup
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handlers.Add(1)
		defer handlers.Done()
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.CloseNow()
		serve(conn, "ws://"+r.Host)
	}))
	t.Cleanup(func() {
		server.Close()
		handlers.Wait()
	})
	return "ws" + strings.TrimPrefix(server.URL, "http")
}

func fixtureAUTH(t *testing.T, ctx context.Context, conn *websocket.Conn, relay, challenge string) nostr.Event {
	t.Helper()
	fixtureWrite(t, ctx, conn, []any{"AUTH", challenge})
	envelope, ok := fixtureRead(t, ctx, conn).(*nostr.AuthEnvelope)
	if !ok {
		t.Errorf("AUTH read: %+v", envelope)
		return nostr.Event{}
	}
	evt := envelope.Event
	if evt.Kind != nostr.KindClientAuthentication || !evt.CheckID() || !evt.VerifySignature() || !evt.Tags.ContainsAny("relay", []string{relay}) || !evt.Tags.ContainsAny("challenge", []string{challenge}) {
		t.Errorf("bad AUTH: %+v", evt)
	}
	return evt
}

func fixtureRead(t *testing.T, ctx context.Context, conn *websocket.Conn) nostr.Envelope {
	t.Helper()
	_, data, err := conn.Read(ctx)
	if err != nil {
		t.Error(err)
		return nil
	}
	env, err := nostr.ParseMessage(string(data))
	if err != nil {
		t.Error(err)
	}
	return env
}

func fixtureWrite(t *testing.T, ctx context.Context, conn *websocket.Conn, frame any) {
	t.Helper()
	if err := wsjson.Write(ctx, conn, frame); err != nil {
		t.Error(err)
	}
}
