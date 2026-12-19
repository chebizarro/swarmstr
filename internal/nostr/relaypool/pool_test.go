package relaypool

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	nostr "fiatjaf.com/nostr"
	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

func TestExtendedClosedAuthRetry(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	sk := nostr.Generate()
	var script = make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(script)
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer c.CloseNow()
		send := func(fields ...any) bool {
			if err := wsjson.Write(ctx, c, fields); err != nil {
				t.Error(err)
				return false
			}
			return true
		}
		read := func(label string) []json.RawMessage {
			var fields []json.RawMessage
			if err := wsjson.Read(ctx, c, &fields); err != nil {
				t.Error(err)
				return nil
			}
			if len(fields) < 2 || string(fields[0]) != `"`+label+`"` {
				t.Errorf("want %s, got %s", label, fields)
				return nil
			}
			return fields
		}
		req := read("REQ")
		if req == nil {
			return
		}
		if !send("CLOSED", req[1], "auth-required: sign in", map[string]int{"detail": 1}) || !send("AUTH", "bound challenge") {
			return
		}
		auth := read("AUTH")
		if auth == nil {
			return
		}
		var evt nostr.Event
		if err := json.Unmarshal(auth[1], &evt); err != nil || !evt.CheckID() || !evt.VerifySignature() || evt.Kind != nostr.KindClientAuthentication || !evt.Tags.ContainsAny("relay", []string{"ws://" + r.Host}) || !evt.Tags.ContainsAny("challenge", []string{"bound challenge"}) {
			t.Errorf("invalid AUTH: %v, %+v", err, evt)
			return
		}
		if !send("OK", nostr.ZeroID.Hex(), true, "") || !send("OK", evt.ID.Hex(), true, "") {
			return
		}
		retry := read("REQ")
		if retry == nil {
			return
		}
		if string(retry[1]) == string(req[1]) || string(retry[2]) != string(req[2]) {
			t.Errorf("invalid re-REQ: %s -> %s", req, retry)
			return
		}
		if !send("CLOSED", retry[1], "restricted: denied", map[string]int{"detail": 2}) {
			return
		}
		var extra []json.RawMessage
		if err := wsjson.Read(ctx, c, &extra); err == nil {
			t.Errorf("unexpected frame %s", extra)
		}
	}))
	defer srv.Close()
	p := NewPool()
	defer p.Close("test")
	p.AuthRequiredHandler = func(_ context.Context, evt *nostr.Event) error { return evt.Sign(sk) }
	events, closed := p.SubscribeManyNotifyClosed(ctx, []string{"ws" + srv.URL[4:]}, nostr.Filter{Kinds: []nostr.Kind{1}}, nostr.SubscriptionOptions{})
	first, ok := <-closed
	if !ok || !first.HandledAuth || first.Detail == nil || first.Detail.Prefix != "auth-required" || string(first.Detail.Parameter) != `{"detail":1}` {
		t.Fatalf("AUTH CLOSED: %+v", first)
	}
	last, ok := <-closed
	if !ok || last.HandledAuth || last.Reason != "restricted: denied" || last.Detail == nil || string(last.Detail.Parameter) != `{"detail":2}` {
		t.Fatalf("terminal CLOSED: %+v", last)
	}
	if _, ok := <-events; ok {
		t.Fatal("unexpected event")
	}
	p.Close("finish fixture")
	<-script
}

func TestPublishOKMessageAndRateLimit(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	evt := nostr.Event{Kind: 1, CreatedAt: nostr.Now(), Content: "fixture"}
	if err := evt.Sign(nostr.Generate()); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer c.CloseNow()
		var first time.Time
		for i := 0; i < 2; i++ {
			var req []json.RawMessage
			if err := wsjson.Read(ctx, c, &req); err != nil {
				t.Error(err)
				return
			}
			var published nostr.Event
			if len(req) != 2 || string(req[0]) != `"EVENT"` || json.Unmarshal(req[1], &published) != nil || published.ID != evt.ID {
				t.Errorf("unexpected EVENT: %s", req)
				return
			}
			if i == 0 {
				first = time.Now()
			} else if time.Since(first) < time.Second {
				t.Error("rate limited EVENT replayed without backoff")
			}
			reason := "rate-limited: slow down"
			if i == 1 {
				reason = "duplicate: already stored"
			}
			if err := wsjson.Write(ctx, c, []any{"OK", evt.ID.Hex(), i == 1, reason, map[string]int{"extension": 1}}); err != nil {
				t.Error(err)
				return
			}
		}
		var extra []json.RawMessage
		if err := wsjson.Read(ctx, c, &extra); err == nil {
			t.Errorf("unexpected frame %s", extra)
		}
	}))
	defer srv.Close()
	p := NewPool()
	defer p.Close("test")
	results := p.PublishMany(ctx, []string{strings.Replace(srv.URL, "http", "ws", 1)}, evt)
	got, ok := <-results
	if !ok || got.Error != nil || got.Message != "duplicate: already stored" {
		t.Fatalf("publish result: %+v", got)
	}
	if _, ok := <-results; ok {
		t.Fatal("extra publish result")
	}
}
