package state

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	nostr "fiatjaf.com/nostr"
	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

func TestConfigProjectionRequiresEOSEAndAcceptingOK(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var closed, reject atomic.Bool
	var stored atomic.Pointer[nostr.Event]
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		for {
			var frame []json.RawMessage
			if wsjson.Read(ctx, conn, &frame) != nil || len(frame) < 2 {
				return
			}
			switch string(frame[0]) {
			case `"REQ"`:
				var filter nostr.Filter
				if len(frame) != 3 || json.Unmarshal(frame[2], &filter) != nil || len(filter.Authors) != 1 || len(filter.Kinds) != 1 || len(filter.Tags["d"]) != 1 || filter.Tags["d"][0] != "metiq:config" {
					t.Error("invalid config projection filter")
					return
				}
				if closed.Load() {
					if wsjson.Write(ctx, conn, []any{"CLOSED", frame[1], "restricted: fixture"}) != nil {
						return
					}
					continue
				}
				if head := stored.Load(); head != nil {
					if wsjson.Write(ctx, conn, []any{"EVENT", frame[1], head}) != nil {
						return
					}
				}
				if wsjson.Write(ctx, conn, []any{"EOSE", frame[1]}) != nil {
					return
				}
			case `"EVENT"`:
				var event nostr.Event
				if json.Unmarshal(frame[1], &event) != nil || !event.CheckID() || !event.VerifySignature() {
					t.Error("invalid signed projection")
					return
				}
				if reject.Load() {
					if wsjson.Write(ctx, conn, []any{"OK", event.ID.Hex(), false, "blocked: fixture"}) != nil {
						return
					}
				} else {
					stored.Store(&event)
					if wsjson.Write(ctx, conn, []any{"OK", event.ID.Hex(), true, "saved"}) != nil {
						return
					}
				}
			}
		}
	}))
	defer relay.Close()
	endpoint := "ws" + strings.TrimPrefix(relay.URL, "http")
	signer := newStateTestKeyer(t)
	author, err := signer.GetPublicKey(ctx)
	if err != nil {
		t.Fatal(err)
	}
	store, err := NewNostrStore(signer, []string{endpoint})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	repo := NewDocsRepository(store, author.Hex())
	closed.Store(true)
	if _, _, err := repo.ConfigProjectionHead(ctx, endpoint); err == nil || errors.Is(err, ErrNotFound) {
		t.Fatalf("CLOSED misreported as empty: %v", err)
	}
	closed.Store(false)
	if _, _, err := repo.ConfigProjectionHead(ctx, endpoint); !errors.Is(err, ErrNotFound) {
		t.Fatalf("empty EOSE: %v", err)
	}
	doc := ConfigDoc{Version: 1, DM: DMPolicy{Policy: "pairing"}}
	reject.Store(true)
	seenOK := false
	progress := func(event Event, accepted bool) bool {
		if event.ID == "" {
			t.Fatal("unsigned projection")
		}
		seenOK = seenOK || accepted
		return true
	}
	event, accepted, rejected, err := repo.PublishConfigProjection(ctx, doc, []string{endpoint}, 0, progress)
	if accepted || !rejected || seenOK || err == nil || event.ID == "" {
		t.Fatalf("rejected OK: accepted=%v rejected=%v progress=%v err=%v", accepted, rejected, seenOK, err)
	}
	reject.Store(false)
	event, accepted, rejected, err = repo.PublishConfigProjection(ctx, doc, []string{endpoint}, event.CreatedAt, progress)
	if !accepted || rejected || !seenOK || err != nil {
		t.Fatalf("accepting OK: accepted=%v rejected=%v progress=%v err=%v", accepted, rejected, seenOK, err)
	}
	got, head, err := repo.ConfigProjectionHead(ctx, endpoint)
	if err != nil || head.ID != event.ID || got.Hash() != doc.Hash() {
		t.Fatalf("projection mismatch: %v", err)
	}
}
