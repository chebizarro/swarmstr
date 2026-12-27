package relaypool

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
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

func TestLiveSubscriptionHealthAcrossInternalReconnect(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var generation atomic.Int32
	drop := make(chan struct{})
	deny := make(chan struct{})
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g := generation.Add(1)
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.CloseNow()
		var req []json.RawMessage
		if err := wsjson.Read(ctx, conn, &req); err != nil || len(req) != 3 || string(req[0]) != `"REQ"` {
			t.Errorf("live REQ: %s %v", req, err)
			return
		}
		if err := wsjson.Write(ctx, conn, []any{"EOSE", req[1]}); err != nil {
			t.Error(err)
			return
		}
		if g == 1 {
			select {
			case <-drop:
			case <-ctx.Done():
			}
			return
		}
		select {
		case <-deny:
		case <-ctx.Done():
			return
		}
		if err := wsjson.Write(ctx, conn, []any{"CLOSED", req[1], "restricted: denied"}); err != nil {
			t.Error(err)
		}
	}))
	defer relay.Close()
	p := NewPool()
	defer p.Close("test complete")
	changes := make(chan SubscriptionHealth, 8)
	sub := p.SubscribeRelayWithHealth(ctx, "ws"+relay.URL[4:], nostr.Filter{Kinds: []nostr.Kind{1}}, func(health SubscriptionHealth) { changes <- health })
	defer sub.Unsub()
	require := func(want SubscriptionHealth) {
		t.Helper()
		select {
		case got := <-changes:
			if got != want {
				t.Fatalf("health %q, want %q", got, want)
			}
		case <-ctx.Done():
			t.Fatalf("missing health %q", want)
		}
	}
	require(SubscriptionConnected)
	select {
	case <-sub.EndOfStoredEvents:
	case <-ctx.Done():
		t.Fatal("legacy single-relay EOSE did not close")
	}
	close(drop)
	require(SubscriptionDisconnected)
	require(SubscriptionConnected)
	select {
	case <-sub.EndOfStoredEvents: // Still the original, one-shot signal.
	default:
		t.Fatal("legacy EOSE signal reset")
	}
	close(deny)
	require(SubscriptionAuthFailed)
	select {
	case reason := <-sub.ClosedReason:
		if reason != "restricted: denied" {
			t.Fatalf("terminal CLOSED: %q", reason)
		}
	case <-ctx.Done():
		t.Fatal("missing terminal CLOSED")
	}
}

func TestWatchRelaySnapshotUsesSameFilterOnEachConnection(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	key := nostr.Generate()
	var generation atomic.Int32
	firstLive := make(chan struct{})
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g := generation.Add(1)
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.CloseNow()
		var req []json.RawMessage
		if err := wsjson.Read(ctx, conn, &req); err != nil || len(req) != 3 || string(req[0]) != `"REQ"` {
			t.Errorf("live REQ: %s %v", req, err)
			return
		}
		var filter nostr.Filter
		if err := json.Unmarshal(req[2], &filter); err != nil || filter.LimitZero || filter.Since != 0 || len(filter.Authors) != 1 {
			t.Errorf("unexpected snapshot filter: %s %v", req[2], err)
			return
		}
		event := func(content string) nostr.Event {
			e := nostr.Event{Kind: 1, CreatedAt: nostr.Now(), Content: content}
			if err := e.Sign(key); err != nil {
				t.Error(err)
			}
			return e
		}
		frames := [][]any{{"EVENT", req[1], event("stored")}, {"EOSE", req[1]}, {"EVENT", req[1], event(fmt.Sprintf("live-%d", g))}}
		for _, frame := range frames {
			if err := wsjson.Write(ctx, conn, frame); err != nil {
				t.Error(err)
				return
			}
		}
		if g == 1 {
			select {
			case <-firstLive:
			case <-ctx.Done():
			}
			return
		} // Reconnect after the first live event is consumed.
		var closeFrame []json.RawMessage
		_ = wsjson.Read(ctx, conn, &closeFrame)
	}))
	defer relay.Close()
	p := NewPool()
	defer p.Close("test done")
	var pk nostr.PubKey
	proof := nostr.Event{Kind: 1, CreatedAt: nostr.Now()}
	if err := proof.Sign(key); err != nil {
		t.Fatal(err)
	}
	pk = proof.PubKey
	got := []string{}
	p.WatchRelaySnapshot(ctx, "ws"+relay.URL[4:], nostr.Filter{Kinds: []nostr.Kind{1}, Authors: []nostr.PubKey{pk}}, func() { got = append(got, "REQ") }, func(e nostr.Event) {
		got = append(got, e.Content)
		if e.Content == "live-1" {
			close(firstLive)
		}
		if len(got) == 8 {
			cancel()
		}
	}, func() { got = append(got, "EOSE") }, func(rc RelayClosed) { t.Errorf("unexpected CLOSED: %v", rc.Err) })
	if want := []string{"REQ", "stored", "EOSE", "live-1", "REQ", "stored", "EOSE", "live-2"}; !slices.Equal(got, want) {
		t.Fatalf("wire order: got %v want %v", got, want)
	}
}
