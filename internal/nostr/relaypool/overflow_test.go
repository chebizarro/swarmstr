package relaypool

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	nostr "fiatjaf.com/nostr"
)

func floodMailbox(r scriptedRelay, id json.RawMessage, padding nostr.Event) bool {
	// Cross the byte cap even with the first frame already in the consumer.
	for range maxQueuedFrameBytes/len(padding.Content) + 3 {
		if !r.send("EVENT", id, padding) {
			return false
		}
	}
	return true
}

func expectOverflowClose(t *testing.T, r scriptedRelay, id json.RawMessage) bool {
	t.Helper()
	label, frame := r.read()
	if label != "CLOSE" || len(frame) != 2 || string(frame[1]) != string(id) {
		t.Errorf("got %s, want CLOSE of only the overflowing subscription %s", frame, id)
		return false
	}
	return true
}

func TestPoolIsolatesAndResumesOverflowedSubscription(t *testing.T) {
	for _, backfill := range []bool{false, true} {
		name := "live"
		if backfill {
			name = "before EOSE"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			ts := nostr.Now() - 100
			initialSince := ts - 10
			firstTime, paddingTime, missedTime := ts, ts+1, ts+2
			if backfill {
				// An incomplete backfill can arrive newest-first. Advancing from
				// firstTime would skip the older event that overflowed.
				firstTime, paddingTime, missedTime = ts+20, ts+10, ts
			}
			first := fixtureEvent(t, 1, firstTime, "first")
			padding := fixtureEvent(t, 1, paddingTime, strings.Repeat("x", 192<<10))
			missed := fixtureEvent(t, 1, missedTime, "missed")
			fresh := fixtureEvent(t, 1, ts+21, "fresh")
			healthy := fixtureEvent(t, 2, ts, "other subscriber")
			pub := fixtureEvent(t, 3, ts, "pending publish")
			ready := make(chan struct{})
			p, url, accepts := mockPool(t, ctx, func(r scriptedRelay, attempt int32) {
				if attempt != 1 {
					t.Errorf("overflow reconnected socket: generation %d", attempt)
					r.drain()
					return
				}
				reqs := readRequests(t, r, 2)
				if reqs == nil {
					return
				}
				slow, other := reqs[1][1], reqs[2][1]
				if (!backfill && !r.send("EOSE", slow)) || !r.send("EOSE", other) || !r.send("EVENT", slow, first) {
					return
				}
				close(ready)
				label, frame := r.read()
				var evt nostr.Event
				if label != "EVENT" || len(frame) != 2 || json.Unmarshal(frame[1], &evt) != nil || evt.ID != pub.ID {
					t.Errorf("expected pending publish, got %s", frame)
					return
				}
				if !floodMailbox(r, slow, padding) || !expectOverflowClose(t, r, slow) {
					return
				}
				// Treat the late frame as already in flight on the old ID. No slow
				// events are consumed until both the healthy event and the OK arrive.
				if !r.send("EVENT", slow, missed) || !r.send("EVENT", other, healthy) || !r.send("OK", pub.ID.Hex(), true, "stored") {
					return
				}
				label, frame = r.read()
				var filter nostr.Filter
				wantSince := padding.CreatedAt - 2
				if backfill {
					wantSince = initialSince
				}
				if label != "REQ" || len(frame) != 3 || string(frame[1]) == string(slow) ||
					json.Unmarshal(frame[2], &filter) != nil || filter.Since != wantSince ||
					len(filter.Kinds) != 1 || filter.Kinds[0] != 1 {
					t.Errorf("overflow retry should use fresh ID and since=%d: %s", wantSince, frame)
					return
				}
				newID := frame[1]
				if !r.send("EVENT", newID, first) || !r.send("EVENT", newID, padding) ||
					!r.send("EVENT", newID, missed) || !r.send("EOSE", newID) || !r.send("EVENT", newID, fresh) {
					return
				}
				r.drain()
			})
			slow := p.SubscribeRelay(ctx, url, nostr.Filter{Kinds: []nostr.Kind{1}, Since: initialSince})
			other := p.SubscribeRelay(ctx, url, nostr.Filter{Kinds: []nostr.Kind{2}, Since: initialSince})
			select {
			case <-ready:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			pending := p.PublishMany(ctx, []string{url}, pub)
			checkEvent(t, ctx, other, healthy)
			if ack, ok := <-pending; !ok || ack.Error != nil || ack.Message != "stored" {
				t.Fatalf("publish affected by overflow: %+v", ack)
			}
			checkEvent(t, ctx, slow, first)
			checkEvent(t, ctx, slow, padding)
			checkEvent(t, ctx, slow, missed)
			checkEvent(t, ctx, slow, fresh)
			if got := accepts.Load(); got != 1 {
				t.Fatalf("accepted %d sockets, want one", got)
			}
		})
	}
}

func TestPoolFetchOverflowSurfacesError(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	first := fixtureEvent(t, 1, nostr.Now(), "first backfill frame")
	padding := fixtureEvent(t, 1, first.CreatedAt, strings.Repeat("x", 192<<10))
	overflowClosed := make(chan struct{})
	p, url, accepts := mockPool(t, ctx, func(r scriptedRelay, attempt int32) {
		if attempt != 1 {
			t.Errorf("fetch overflow reconnected socket: generation %d", attempt)
			r.drain()
			return
		}
		reqs := readRequests(t, r, 1)
		if reqs == nil {
			return
		}
		id := reqs[1][1]
		if !r.send("EVENT", id, first) || !floodMailbox(r, id, padding) || !expectOverflowClose(t, r, id) {
			return
		}
		// EOSE belongs to the failed request; it cannot mask the overflow.
		if !r.send("EOSE", id) {
			return
		}
		close(overflowClosed)
		r.drain()
	})
	done := make(chan error, 1)
	go func() {
		done <- p.FetchRelay(ctx, url, nostr.Filter{Kinds: []nostr.Kind{1}}, func(event nostr.Event) bool {
			if event.ID == first.ID {
				select {
				case <-overflowClosed:
				case <-ctx.Done():
					return false
				}
			}
			return true
		})
	}()
	select {
	case err := <-done:
		if !errors.Is(err, ErrSubscriptionOverflow) {
			t.Fatalf("fetch returned %v, want explicit overflow", err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if got := accepts.Load(); got != 1 {
		t.Fatalf("accepted %d sockets, want one", got)
	}
}
