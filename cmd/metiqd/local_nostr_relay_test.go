package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"

	"fiatjaf.com/nostr"
	"github.com/gorilla/websocket"
	"metiq/internal/nostr/events"
)

type localNostrRelay struct {
	t      *testing.T
	server *httptest.Server

	mu     sync.RWMutex
	events []nostr.Event

	// Only the task authority fixture asks for live delivery. The other
	// daemon fixtures retain their stored-only behavior.
	taskReady     chan struct{}
	taskSubs      map[*websocket.Conn]string
	wireMu        sync.Mutex
	taskReconnect *taskReconnectBarrier
}

type taskReconnectBarrier struct {
	ctx          context.Context
	published    chan struct{}
	snapshotSent chan struct{}
	allowEOSE    chan struct{}
}

// Retire the live socket and hold its successor's snapshot until the test
// publishes an edit over a separate connection during the gap.
func (r *localNostrRelay) disconnectTaskStream(ctx context.Context) *taskReconnectBarrier {
	r.t.Helper()
	r.wireMu.Lock()
	defer r.wireMu.Unlock()
	if len(r.taskSubs) != 1 {
		r.t.Fatalf("want one live task subscription, got %d", len(r.taskSubs))
	}
	b := &taskReconnectBarrier{ctx: ctx, published: make(chan struct{}), snapshotSent: make(chan struct{}), allowEOSE: make(chan struct{})}
	r.taskReconnect = b
	for conn := range r.taskSubs {
		delete(r.taskSubs, conn)
		if err := conn.Close(); err != nil {
			r.t.Fatal(err)
		}
	}
	return b
}

func newLocalNostrRelay(t *testing.T) *localNostrRelay {
	t.Helper()
	return newLocalNostrRelayWithTaskStream(t, nil)
}

func newLocalNostrRelayWithTaskStream(t *testing.T, ready chan struct{}) *localNostrRelay {
	t.Helper()
	r := &localNostrRelay{t: t, taskReady: ready, taskSubs: map[*websocket.Conn]string{}}
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	r.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		conn, err := upgrader.Upgrade(w, req, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		if r.taskReady != nil {
			defer func() { r.wireMu.Lock(); delete(r.taskSubs, conn); r.wireMu.Unlock() }()
		}
		for {
			_, payload, err := conn.ReadMessage()
			if err != nil {
				return
			}
			if err := r.handleMessage(conn, payload); err != nil {
				if r.taskReady != nil {
					r.wireMu.Lock()
				}
				_ = conn.WriteJSON([]any{"NOTICE", err.Error()})
				if r.taskReady != nil {
					r.wireMu.Unlock()
				}
			}
		}
	}))
	return r
}

func (r *localNostrRelay) Close() {
	if r != nil && r.server != nil {
		r.server.Close()
	}
}

func (r *localNostrRelay) URL() string {
	if r == nil || r.server == nil {
		return ""
	}
	return "ws" + strings.TrimPrefix(r.server.URL, "http")
}

func (r *localNostrRelay) handleMessage(conn *websocket.Conn, payload []byte) error {
	var frame []json.RawMessage
	if err := json.Unmarshal(payload, &frame); err != nil {
		return err
	}
	if len(frame) == 0 {
		return nil
	}
	var kind string
	if err := json.Unmarshal(frame[0], &kind); err != nil {
		return err
	}
	if r.taskReady != nil {
		r.wireMu.Lock()
		defer r.wireMu.Unlock()
	}
	switch kind {
	case "EVENT":
		if len(frame) < 2 {
			return nil
		}
		var evt nostr.Event
		if err := json.Unmarshal(frame[1], &evt); err != nil {
			return err
		}
		if !evt.CheckID() {
			return conn.WriteJSON([]any{"OK", evt.ID.Hex(), false, "invalid event id"})
		}
		if !evt.VerifySignature() {
			return conn.WriteJSON([]any{"OK", evt.ID.Hex(), false, "invalid signature"})
		}
		if !r.storeEvent(evt) {
			return conn.WriteJSON([]any{"OK", evt.ID.Hex(), true, "duplicate: already have this event"})
		}
		if err := conn.WriteJSON([]any{"OK", evt.ID.Hex(), true, ""}); err != nil {
			return err
		}
		for sub, id := range r.taskSubs {
			// Deliberately also deliver foreign-author events: the daemon must
			// enforce the author filter even if a relay does not.
			if err := sub.WriteJSON([]any{"EVENT", id, evt}); err != nil {
				return err
			}
		}
		return nil
	case "REQ":
		if len(frame) < 3 {
			return nil
		}
		var subID string
		if err := json.Unmarshal(frame[1], &subID); err != nil {
			return err
		}
		filters := make([]nostr.Filter, 0, len(frame)-2)
		for _, raw := range frame[2:] {
			var f nostr.Filter
			if err := json.Unmarshal(raw, &f); err != nil {
				return err
			}
			filters = append(filters, f)
		}
		taskStream := r.taskReady != nil && len(filters) == 1 && len(filters[0].Authors) == 1 &&
			len(filters[0].Kinds) == 1 && filters[0].Kinds[0] == nostr.Kind(events.KindAppData) &&
			len(filters[0].Tags["t"]) == 1 && filters[0].Tags["t"][0] == "task"
		var barrier *taskReconnectBarrier
		if taskStream {
			if filters[0].LimitZero || filters[0].Limit != 0 || filters[0].Since != 0 || filters[0].Until != 0 {
				return fmt.Errorf("unexpected cutoff in task snapshot filter: %+v", filters[0])
			}
			barrier, r.taskReconnect = r.taskReconnect, nil
			if barrier != nil {
				r.wireMu.Unlock()
				select {
				case <-barrier.published:
				case <-barrier.ctx.Done():
				}
				r.wireMu.Lock()
				if err := barrier.ctx.Err(); err != nil {
					return err
				}
			}
		}

		for _, evt := range r.matchingEvents(filters) {
			if err := conn.WriteJSON([]any{"EVENT", subID, evt}); err != nil {
				return err
			}
		}
		if barrier != nil {
			close(barrier.snapshotSent)
			select {
			case <-barrier.allowEOSE:
			case <-barrier.ctx.Done():
				return barrier.ctx.Err()
			}
		}
		if err := conn.WriteJSON([]any{"EOSE", subID}); err != nil {
			return err
		}
		if taskStream {
			r.taskSubs[conn] = subID
			select {
			case r.taskReady <- struct{}{}:
			default:
			}
		}
		return nil
	case "CLOSE":
		if len(frame) >= 2 {
			var id string
			if json.Unmarshal(frame[1], &id) == nil && r.taskSubs[conn] == id {
				delete(r.taskSubs, conn)
			}
		}
		return nil
	default:
		return nil
	}
}

func (r *localNostrRelay) storeEvent(evt nostr.Event) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, existing := range r.events {
		if existing.ID == evt.ID {
			return false
		}
	}
	r.events = append(r.events, evt)
	return true
}

func (r *localNostrRelay) matchingEvents(filters []nostr.Filter) []nostr.Event {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if len(filters) == 0 {
		return nil
	}
	matches := make([]nostr.Event, 0)
	seen := make(map[string]struct{})
	for _, filter := range filters {
		if filter.LimitZero {
			continue
		}
		count := 0
		for i := len(r.events) - 1; i >= 0; i-- {
			evt := r.events[i]
			if !filter.Matches(evt) {
				continue
			}
			id := evt.ID.Hex()
			if _, ok := seen[id]; ok {
				continue
			}
			seen[id] = struct{}{}
			matches = append(matches, evt)
			count++
			if filter.Limit > 0 && count >= filter.Limit {
				break
			}
		}
	}
	sort.Slice(matches, func(i, j int) bool {
		if matches[i].CreatedAt == matches[j].CreatedAt {
			return matches[i].ID.Hex() > matches[j].ID.Hex()
		}
		return matches[i].CreatedAt > matches[j].CreatedAt
	})
	return matches
}
