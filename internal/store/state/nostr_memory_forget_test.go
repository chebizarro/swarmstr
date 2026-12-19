package state

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"fiatjaf.com/nostr"
	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"metiq/internal/nostr/events"
)

func TestNostrMemoryForgetEOSEAndAcknowledgements(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	keyer := newStateTestKeyer(t)
	at := time.Now().Unix()
	addr := "metiq:txsnap:fixture:snap:manifest"
	source := nostr.Event{Kind: toNostrKind(events.KindAppData), CreatedAt: nostr.Timestamp(at), Tags: nostr.Tags{{"d", addr}, {"session", protectedTagValue("fixture")}}, Content: "fixture transcript"}
	if err := keyer.SignEvent(ctx, &source); err != nil {
		t.Fatal(err)
	}
	var closeInventory, rejectDelete atomic.Bool
	deleted := make(chan nostr.Event, 2)
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		conn, err := websocket.Accept(w, req, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		for {
			var fields []json.RawMessage
			if wsjson.Read(ctx, conn, &fields) != nil {
				return
			}
			if len(fields) < 2 {
				return
			}
			switch string(fields[0]) {
			case `"REQ"`:
				id := fields[1]
				if closeInventory.Load() {
					if wsjson.Write(ctx, conn, []any{"CLOSED", id, "restricted: fixture"}) != nil {
						return
					}
				} else {
					if wsjson.Write(ctx, conn, []any{"EVENT", id, source}) != nil {
						return
					}
					if wsjson.Write(ctx, conn, []any{"EOSE", id}) != nil {
						return
					}
				}
			case `"EVENT"`:
				var e nostr.Event
				if json.Unmarshal(fields[1], &e) != nil {
					return
				}
				deleted <- e
				if rejectDelete.Load() {
					if wsjson.Write(ctx, conn, []any{"OK", e.ID.Hex(), false, "blocked: fixture"}) != nil {
						return
					}
				} else {
					if wsjson.Write(ctx, conn, []any{"OK", e.ID.Hex(), true, "accepted"}) != nil {
						return
					}
				}
			}
		}
	}))
	defer relay.Close()
	store, err := NewNostrStore(keyer, []string{"ws" + strings.TrimPrefix(relay.URL, "http")})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	closeInventory.Store(true)
	if _, err := store.SessionMemoryAddresses(ctx, []string{"fixture"}, at); err == nil || !strings.Contains(err.Error(), "restricted: fixture") {
		t.Fatalf("CLOSED became success: %v", err)
	}
	closeInventory.Store(false)
	addresses, err := store.SessionMemoryAddresses(ctx, []string{"fixture"}, at)
	if err != nil || !reflect.DeepEqual(addresses, []string{addr}) {
		t.Fatalf("inventory: %v %v", addresses, err)
	}
	rejectDelete.Store(true)
	if err := store.DeleteMemoryAddresses(ctx, addresses, at); err == nil || !strings.Contains(err.Error(), "blocked: fixture") {
		t.Fatalf("negative OK became success: %v", err)
	}
	rejectDelete.Store(false)
	if err := store.DeleteMemoryAddresses(ctx, addresses, at); err != nil {
		t.Fatal(err)
	}
	first, second := <-deleted, <-deleted
	if first.ID != second.ID || second.Kind != nostr.KindDeletion || !second.CheckID() || !second.VerifySignature() {
		t.Fatalf("non-idempotent or invalid deletion: %v %v", first.ID, second.ID)
	}
	want := "30078:" + source.PubKey.Hex() + ":" + addr
	if len(second.Tags) < 2 || !slicesEqualStringPair(second.Tags[0], "a", want) {
		t.Fatalf("NIP-09 target tags: %v", second.Tags)
	}
}

func slicesEqualStringPair(tag nostr.Tag, k, v string) bool {
	return len(tag) == 2 && tag[0] == k && tag[1] == v
}
