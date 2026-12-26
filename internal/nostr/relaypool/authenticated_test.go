package relaypool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	nostr "fiatjaf.com/nostr"
	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

func TestAuthenticatedSubscriptionAcrossReconnect(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	key := nostr.Generate()
	filter := nostr.Filter{Kinds: []nostr.Kind{78}, Since: nostr.Now() - 120, LimitZero: true}
	head := nostr.Filter{Kinds: []nostr.Kind{30174}, LimitZero: true}
	stored := nostr.Event{Kind: 78, CreatedAt: nostr.Now(), Content: "stored"}
	late := nostr.Event{Kind: 78, CreatedAt: stored.CreatedAt - 60, Content: "late"}
	for _, evt := range []*nostr.Event{&stored, &late} {
		if err := evt.Sign(key); err != nil {
			t.Fatal(err)
		}
	}
	drop := make(chan struct{})
	var generation atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		g := generation.Add(1)
		c, err := websocket.Accept(w, req, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer c.CloseNow()
		id, err := fixtureAuth(ctx, c, fmt.Sprint(g))
		if err != nil {
			t.Error(err)
			return
		}
		if err := wsjson.Write(ctx, c, []any{"OK", id, true, ""}); err != nil {
			t.Error(err)
			return
		}
		var reqFrame []json.RawMessage
		f1, _ := json.Marshal(filter)
		f2, _ := json.Marshal(head)
		if err := wsjson.Read(ctx, c, &reqFrame); err != nil || len(reqFrame) != 4 || string(reqFrame[0]) != `"REQ"` || string(reqFrame[2]) != string(f1) || string(reqFrame[3]) != string(f2) {
			t.Errorf("generation %d REQ: %s (%v), want filters %s %s", g, reqFrame, err, f1, f2)
			return
		}
		evt := stored
		if g == 2 {
			evt = late
		}
		frames := [][]any{{"EVENT", reqFrame[1], evt}, {"EVENT", reqFrame[1], evt}, {"EOSE", reqFrame[1]}, {"EOSE", reqFrame[1]}}
		for _, frame := range frames {
			if err := wsjson.Write(ctx, c, frame); err != nil {
				t.Error(err)
				return
			}
		}
		if g == 1 {
			select {
			case <-drop:
			case <-ctx.Done():
			}
			return
		}
		if err := wsjson.Write(ctx, c, []any{"CLOSED", reqFrame[1], "restricted: denied", 7}); err != nil {
			t.Error(err)
		}
	}))
	defer srv.Close()
	p, err := NewAuthenticatedPool(func(_ context.Context, e *nostr.Event) error { return e.Sign(key) })
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close("test complete")
	updates, err := p.SubscribeAuthenticatedRelay(ctx, "ws"+srv.URL[4:], filter, head)
	if err != nil {
		t.Fatal(err)
	}
	next := func(kind RelayUpdateKind) RelayUpdate {
		t.Helper()
		select {
		case got, ok := <-updates:
			if !ok || got.Kind != kind {
				t.Fatalf("got %+v (open=%t), want %v", got, ok, kind)
			}
			return got
		case <-ctx.Done():
			t.Fatalf("missing %v: %v", kind, ctx.Err())
			return RelayUpdate{}
		}
	}
	first := next(RelayRequested)
	if got := next(RelayEvent); got.Event.ID != stored.ID || got.RequestID != first.RequestID {
		t.Fatalf("stored update: %+v", got)
	}
	if got := next(RelayEOSE); got.RequestID != first.RequestID {
		t.Fatal(got)
	}
	close(drop)
	if got := next(RelayDisconnected); got.Err == nil || got.Relay != first.Relay {
		t.Fatal(got)
	}
	second := next(RelayRequested)
	if second.Relay == first.Relay {
		t.Fatal("did not reconnect")
	}
	if got := next(RelayEvent); got.Event.ID != late.ID {
		t.Fatal(got)
	}
	if got := next(RelayEOSE); got.RequestID != second.RequestID {
		t.Fatal(got)
	}
	terminal := next(RelayTerminal)
	var closed *RelayClosedError
	if !errors.As(terminal.Err, &closed) || closed != terminal.Closed || closed.Prefix != "restricted" || closed.Reason != "restricted: denied" || string(closed.Parameter) != "7" || closed.Subscription != second.RequestID {
		t.Fatalf("terminal: %+v", terminal)
	}
	if _, ok := <-updates; ok {
		t.Fatal("terminal CLOSED did not end stream")
	}
}

func TestAuthenticatedPoolFailsClosedOnRejectedAUTH(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	checked := make(chan error, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			checked <- err
			return
		}
		defer c.CloseNow()
		id, err := fixtureAuth(ctx, c, "deny")
		if err == nil {
			err = wsjson.Write(ctx, c, []any{"OK", nostr.ID{}, true, "not the AUTH acknowledgement"})
		}
		if err == nil {
			err = wsjson.Write(ctx, c, []any{"OK", id, false, "blocked: test"})
		}
		if err != nil {
			checked <- err
			return
		}
		var frame []json.RawMessage
		if err = wsjson.Read(ctx, c, &frame); err == nil || ctx.Err() != nil {
			checked <- fmt.Errorf("expected socket retirement without application frame, got %s: %v", frame, err)
			return
		}
		checked <- nil
	}))
	defer srv.Close()
	key := nostr.Generate()
	p, err := NewAuthenticatedPool(func(_ context.Context, e *nostr.Event) error { return e.Sign(key) })
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close("test complete")
	evt := nostr.Event{Kind: 78, CreatedAt: nostr.Now()}
	if err := evt.Sign(key); err != nil {
		t.Fatal(err)
	}
	result := p.PublishRelay(ctx, "ws"+srv.URL[4:], evt)
	if result.Error == nil || result.Acknowledged {
		t.Fatalf("unexpected publish result: %+v", result)
	}
	select {
	case err := <-checked:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func fixtureAuth(ctx context.Context, c *websocket.Conn, challenge string) (nostr.ID, error) {
	if err := wsjson.Write(ctx, c, []any{"AUTH", challenge}); err != nil {
		return nostr.ID{}, err
	}
	var frame []json.RawMessage
	if err := wsjson.Read(ctx, c, &frame); err != nil {
		return nostr.ID{}, err
	}
	var evt nostr.Event
	if len(frame) != 2 || string(frame[0]) != `"AUTH"` || json.Unmarshal(frame[1], &evt) != nil || evt.Kind != nostr.KindClientAuthentication || !evt.CheckID() || !evt.VerifySignature() {
		return nostr.ID{}, fmt.Errorf("first frame was not signed AUTH: %s", frame)
	}
	for _, tag := range evt.Tags {
		if len(tag) == 2 && tag[0] == "challenge" && tag[1] == challenge {
			return evt.ID, nil
		}
	}
	return nostr.ID{}, fmt.Errorf("AUTH did not sign challenge %q", challenge)
}
