package runtime

import (
	"context"
	"encoding/binary"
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
	"metiq/internal/nostr/nip77"
	"metiq/internal/nostr/relaypool"
)

func TestReconcileRelayStateSharesAuthenticatedLiveSocket(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	key := nostr.Generate()
	evt := nostr.Event{Kind: 78, CreatedAt: nostr.Now()}
	if err := evt.Sign(key); err != nil {
		t.Fatal(err)
	}
	local := []nip77.Record{{Timestamp: evt.CreatedAt, ID: evt.ID}}
	// Force multiple rounds with a result larger than the NEG message limit.
	remote := make([]nip77.Record, 400)
	for i := range remote {
		remote[i].Timestamp = evt.CreatedAt + nostr.Timestamp(i)
		binary.BigEndian.PutUint64(remote[i].ID[:], uint64(i+1))
	}
	filter := nostr.Filter{Kinds: []nostr.Kind{78}}
	complete := make(chan error, 1)
	var sockets atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Upgrade") == "" {
			w.Header().Set("Content-Type", "application/nostr+json")
			_, _ = w.Write([]byte(`{"supported_nips":[42,70,77]}`))
			return
		}
		if sockets.Add(1) != 1 {
			t.Error("NEG or transfer opened a second socket")
			return
		}
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			complete <- err
			return
		}
		defer c.CloseNow()
		complete <- func() error {
			read := func(label string) ([]json.RawMessage, error) {
				var f []json.RawMessage
				if err := wsjson.Read(ctx, c, &f); err != nil {
					return nil, err
				}
				if len(f) < 2 || string(f[0]) != fmt.Sprintf("%q", label) {
					return nil, fmt.Errorf("wanted %s, got %s", label, f)
				}
				return f, nil
			}
			if err := wsjson.Write(ctx, c, []any{"AUTH", "memory"}); err != nil {
				return err
			}
			auth, err := read("AUTH")
			if err != nil {
				return err
			}
			var proof nostr.Event
			if json.Unmarshal(auth[1], &proof) != nil || proof.Kind != nostr.KindClientAuthentication || !proof.CheckID() || !proof.VerifySignature() {
				return fmt.Errorf("invalid AUTH: %s", auth)
			}
			if err := wsjson.Write(ctx, c, []any{"OK", proof.ID, true, ""}); err != nil {
				return err
			}
			req, err := read("REQ")
			if err != nil {
				return err
			}
			if err := wsjson.Write(ctx, c, []any{"EOSE", req[1]}); err != nil {
				return err
			}
			neg, err := read("NEG-OPEN")
			if err != nil {
				return err
			}
			frameOf := func(fields []json.RawMessage) (nip77.Frame, error) {
				raw, err := json.Marshal(fields)
				if err != nil {
					return nip77.Frame{}, err
				}
				return nip77.DecodeFrame(raw)
			}
			frame, err := frameOf(neg)
			if err != nil {
				return err
			}
			// A live EVENT arriving during negotiation belongs to the REQ, not NEG.
			if err := wsjson.Write(ctx, c, []any{"EVENT", req[1], evt}); err != nil {
				return err
			}
			responder, err := nip77.NewSession(remote, nip77.SessionOptions{FrameSizeLimit: 4096})
			if err != nil {
				return err
			}
			for round := 0; ; round++ {
				reply, err := responder.Reconcile(frame.Message)
				if err != nil {
					return err
				}
				msg, err := nip77.MessageFrame(frame.ID, reply.Next)
				if err != nil {
					return err
				}
				raw, err := nip77.EncodeFrame(msg)
				if err != nil {
					return err
				}
				if err := wsjson.Write(ctx, c, json.RawMessage(raw)); err != nil {
					return err
				}
				var incoming []json.RawMessage
				if err := wsjson.Read(ctx, c, &incoming); err != nil {
					return err
				}
				next, err := frameOf(incoming)
				if err != nil {
					return err
				}
				if next.ID != frame.ID {
					return fmt.Errorf("NEG ID changed: %q", next.ID)
				}
				if next.Kind == nip77.FrameClose {
					if round == 0 {
						return errors.New("fixture never exercised outbound NEG-MSG")
					}
					break
				}
				if next.Kind != nip77.FrameMsg {
					return fmt.Errorf("unexpected NEG frame %s", next.Kind)
				}
				frame = next
			}
			limited, err := read("NEG-OPEN")
			if err != nil {
				return err
			}
			if err := wsjson.Write(ctx, c, []any{"NEG-ERR", limited[1], "blocked: too many records", 42}); err != nil {
				return err
			}
			pub, err := read("EVENT")
			if err != nil {
				return err
			}
			var event nostr.Event
			if json.Unmarshal(pub[1], &event) != nil || event.ID != evt.ID {
				return fmt.Errorf("unexpected EVENT %s", pub)
			}
			for _, frame := range [][]any{{"AUTH", "renew"}, {"OK", event.ID, false, "auth-required: renew"}} {
				if err := wsjson.Write(ctx, c, frame); err != nil {
					return err
				}
			}
			var renewal nostr.Event
			var retired bool
			for range 2 {
				var f []json.RawMessage
				if err := wsjson.Read(ctx, c, &f); err != nil {
					return err
				}
				if len(f) != 2 {
					return fmt.Errorf("unexpected renewal frame: %s", f)
				}
				switch string(f[0]) {
				case `"AUTH"`:
					if json.Unmarshal(f[1], &renewal) != nil || renewal.Kind != nostr.KindClientAuthentication || !renewal.CheckID() || !renewal.VerifySignature() || renewal.ID == proof.ID {
						return fmt.Errorf("invalid renewal AUTH: %s", f)
					}
				case `"CLOSE"`:
					if string(f[1]) != string(req[1]) {
						return fmt.Errorf("wrong retired live request: %s", f)
					}
					retired = true
				default:
					return fmt.Errorf("application frame before replacement AUTH OK: %s", f)
				}
			}
			if !retired || renewal.ID == (nostr.ID{}) {
				return errors.New("old REQ retirement or replacement AUTH missing")
			}
			if err := wsjson.Write(ctx, c, []any{"EOSE", req[1]}); err != nil {
				return err
			}
			if err := wsjson.Write(ctx, c, []any{"OK", renewal.ID, true, ""}); err != nil {
				return err
			}
			retry, err := read("EVENT")
			if err != nil || string(retry[1]) != string(pub[1]) {
				return fmt.Errorf("wrong retried EVENT: %s (%v)", retry, err)
			}
			if err := wsjson.Write(ctx, c, []any{"OK", event.ID, true, "duplicate: already stored"}); err != nil {
				return err
			}
			fresh, err := read("REQ")
			if err != nil || len(fresh) != len(req) || string(fresh[1]) == string(req[1]) || string(fresh[2]) != string(req[2]) {
				return fmt.Errorf("wrong replacement REQ: %s (%v)", fresh, err)
			}
			if err := wsjson.Write(ctx, c, []any{"EOSE", fresh[1]}); err != nil {
				return err
			}
			fetch, err := read("REQ")
			if err != nil {
				return err
			}
			for _, frame := range [][]any{{"EVENT", fetch[1], evt}, {"EOSE", fetch[1]}} {
				if err := wsjson.Write(ctx, c, frame); err != nil {
					return err
				}
			}
			fetchClose, err := read("CLOSE")
			if err != nil || string(fetchClose[1]) != string(fetch[1]) {
				return fmt.Errorf("wrong fetch CLOSE: %s (%v)", fetchClose, err)
			}
			closeReq, err := read("CLOSE")
			if err != nil {
				return err
			}
			if string(closeReq[1]) != string(fresh[1]) {
				return fmt.Errorf("wrong CLOSE: %s", closeReq)
			}
			return nil
		}()
	}))
	defer srv.Close()
	pool, err := relaypool.NewAuthenticatedPool(func(_ context.Context, e *nostr.Event) error { return e.Sign(key) })
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close("test complete")
	live, stop := context.WithCancel(ctx)
	defer stop()
	updates, err := pool.SubscribeAuthenticatedRelay(live, "ws"+srv.URL[4:], filter)
	if err != nil {
		t.Fatal(err)
	}
	var relay *relaypool.AuthenticatedRelay
	for relay == nil {
		select {
		case u, ok := <-updates:
			if !ok || u.Err != nil {
				t.Fatalf("live stream: %+v", u)
			}
			if u.Kind == relaypool.RelayEOSE {
				relay = u.Relay
			}
		case err := <-complete:
			t.Fatalf("fixture stopped before EOSE: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	result, err := ReconcileRelayState(ctx, relay, filter, local, nip77.SyncOptions{FrameSizeLimit: 4096})
	if err != nil || len(result.RemoteOnly) != len(remote) || len(result.LocalOnly) != 1 || result.LocalOnly[0] != evt.ID {
		t.Fatalf("reconcile: local=%d remote=%d err=%v", len(result.LocalOnly), len(result.RemoteOnly), err)
	}
	for i, id := range result.RemoteOnly {
		if id != remote[i].ID {
			t.Fatalf("wrong remote ID at %d", i)
		}
	}
	select {
	case u := <-updates:
		if u.Kind != relaypool.RelayEvent || u.Event.ID != evt.ID {
			t.Fatalf("misrouted live event: %+v", u)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	_, err = ReconcileRelayState(ctx, relay, filter, local, nip77.SyncOptions{SubscriptionID: "limited"})
	var limit *nip77.RemoteError
	if !errors.As(err, &limit) || limit.ID != "limited" || limit.MaxRecords == nil || *limit.MaxRecords != 42 {
		t.Fatalf("expected typed record limit: %v", err)
	}
	ack, err := relay.Publish(ctx, evt)
	if err != nil || !ack.OK || ack.Reason != "duplicate: already stored" {
		t.Fatalf("publish OK: %+v, %v", ack, err)
	}
	var oldRequest, newRequest string
	for _, kind := range []relaypool.RelayUpdateKind{relaypool.RelayReauthenticating, relaypool.RelayRequested, relaypool.RelayEOSE} {
		select {
		case u := <-updates:
			if u.Kind != kind {
				t.Fatalf("expected renewal update %v, got %+v", kind, u)
			}
			switch kind {
			case relaypool.RelayReauthenticating:
				oldRequest = u.RequestID
			case relaypool.RelayRequested:
				newRequest = u.RequestID
			case relaypool.RelayEOSE:
				if u.RequestID == oldRequest || u.RequestID != newRequest {
					t.Fatalf("EOSE did not belong to renewed REQ: %+v", u)
				}
			}
		case err := <-complete:
			t.Fatalf("fixture stopped during renewal: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	var fetched []nostr.ID
	if err := relay.Fetch(ctx, nostr.Filter{IDs: []nostr.ID{evt.ID}}, func(event nostr.Event) bool {
		fetched = append(fetched, event.ID)
		return true
	}); err != nil || len(fetched) != 1 || fetched[0] != evt.ID {
		t.Fatalf("fetch on authenticated socket: %v (%v)", fetched, err)
	}
	stop()
	select {
	case err := <-complete:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}
