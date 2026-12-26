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
				return
			}
			if err := wsjson.Write(ctx, c, []any{"AUTH", "drop-during-auth"}); err != nil {
				t.Error(err)
				return
			}
			for {
				var f []json.RawMessage
				if err := wsjson.Read(ctx, c, &f); err != nil {
					t.Error(err)
					return
				}
				if len(f) == 2 && string(f[0]) == `"AUTH"` {
					break
				}
				if len(f) != 2 || string(f[0]) != `"CLOSE"` {
					t.Errorf("unexpected frame while re-authenticating: %s", f)
					return
				}
			}
			return // transport drops before AUTH OK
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
	if got := next(RelayReauthenticating); got.RequestID != first.RequestID {
		t.Fatal(got)
	}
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

func TestAuthenticatedReconnectBackoff(t *testing.T) {
	e := endpoint{}
	now := time.Unix(100, 0)
	for _, ceiling := range []time.Duration{250 * time.Millisecond, 500 * time.Millisecond, time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 30 * time.Second, 30 * time.Second, 30 * time.Second} {
		e.scheduleRetry(now)
		if d := e.retryAt.Sub(now); d < ceiling/2 || d >= ceiling {
			t.Fatalf("retry %v outside burst window [%v,%v)", d, ceiling/2, ceiling)
		}
		now = e.retryAt
	}
}

func TestAuthenticatedEOSEGeneration(t *testing.T) {
	for _, tc := range []struct {
		name     string
		triggers []string
	}{
		{"initial", nil}, {"challenge", []string{"challenge"}}, {"closed", []string{"closed"}}, {"challenge-then-closed", []string{"challenge", "closed"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			key := nostr.Generate()
			evt := nostr.Event{Kind: 78, CreatedAt: nostr.Now(), Content: "valid backfill"}
			if err := evt.Sign(key); err != nil {
				t.Fatal(err)
			}
			errs := make(chan error, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				c, err := websocket.Accept(w, req, nil)
				if err != nil {
					errs <- err
					return
				}
				defer c.CloseNow()
				write := func(frame ...any) error { return wsjson.Write(ctx, c, frame) }
				read := func(want string) ([]json.RawMessage, error) {
					var f []json.RawMessage
					if err := wsjson.Read(ctx, c, &f); err != nil {
						return nil, err
					}
					if len(f) < 2 || string(f[0]) != fmt.Sprintf("%q", want) {
						return nil, fmt.Errorf("want %s, got %s", want, f)
					}
					return f, nil
				}
				errs <- func() error {
					if err := write("EOSE", "sub:1"); err != nil {
						return err
					}
					id, err := fixtureAuth(ctx, c, "first")
					if err != nil {
						return err
					}
					if err := write("EOSE", "sub:1"); err != nil {
						return err
					}
					if err := write("OK", id, true, ""); err != nil {
						return err
					}
					req, err := read("REQ")
					if err != nil {
						return err
					}
					challenge := "first"
					for _, trigger := range tc.triggers {
						old := req[1]
						if trigger == "challenge" {
							if err := write("AUTH", "replacement"); err != nil {
								return err
							}
						} else if err := write("CLOSED", old, "auth-required: authenticate again"); err != nil {
							return err
						}
						if err := write("EOSE", old); err != nil {
							return err
						}
						if trigger == "challenge" {
							if _, err := read("CLOSE"); err != nil {
								return err
							}
						}
						f, err := read("AUTH")
						if err != nil {
							return err
						}
						var auth nostr.Event
						if err := json.Unmarshal(f[1], &auth); err != nil {
							return err
						}
						if trigger == "challenge" {
							challenge = "replacement"
						}
						if auth.Kind != nostr.KindClientAuthentication || !auth.CheckID() || !auth.VerifySignature() || auth.Tags.Find("challenge") == nil || auth.Tags.Find("challenge")[1] != challenge {
							return fmt.Errorf("unexpected re-authentication: %s", f)
						}
						if err := write("EOSE", old); err != nil {
							return err
						}
						if err := write("OK", auth.ID, true, ""); err != nil {
							return err
						}
						req, err = read("REQ")
						if err != nil {
							return err
						}
						if string(req[1]) == string(old) {
							return fmt.Errorf("reused request ID %s", old)
						}
						if err := write("EOSE", old); err != nil {
							return err
						}
					}
					if err := write("EVENT", req[1], evt); err != nil {
						return err
					}
					if err := write("EOSE", req[1]); err != nil {
						return err
					}
					_, err = read("CLOSE")
					return err
				}()
			}))
			defer srv.Close()
			p, err := NewAuthenticatedPool(func(_ context.Context, e *nostr.Event) error { return e.Sign(key) })
			if err != nil {
				t.Fatal(err)
			}
			defer p.Close("test complete")
			subCtx, stop := context.WithCancel(ctx)
			defer stop()
			updates, err := p.SubscribeAuthenticatedRelay(subCtx, "ws"+srv.URL[4:], nostr.Filter{Kinds: []nostr.Kind{78}, Authors: []nostr.PubKey{evt.PubKey}})
			if err != nil {
				t.Fatal(err)
			}
			next := func(want RelayUpdateKind) RelayUpdate {
				t.Helper()
				select {
				case u := <-updates:
					if u.Kind != want {
						t.Fatalf("want update %v, got %+v", want, u)
					}
					return u
				case err := <-errs:
					t.Fatalf("fixture ended before update %v: %v", want, err)
				case <-ctx.Done():
					t.Fatalf("waiting for update %v: %v", want, ctx.Err())
				}
				return RelayUpdate{}
			}
			req := next(RelayRequested)
			for range tc.triggers {
				if got := next(RelayReauthenticating); got.RequestID != req.RequestID {
					t.Fatal(got)
				}
				req = next(RelayRequested)
			}
			if got := next(RelayEvent); got.RequestID != req.RequestID || got.Event.ID != evt.ID {
				t.Fatal(got)
			}
			if got := next(RelayEOSE); got.RequestID != req.RequestID {
				t.Fatal(got)
			}
			stop()
			select {
			case err := <-errs:
				if err != nil {
					t.Fatal(err)
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		})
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
