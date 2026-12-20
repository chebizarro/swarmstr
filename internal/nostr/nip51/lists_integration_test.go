package nip51

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	nostr "fiatjaf.com/nostr"
	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"metiq/internal/nostr/relaypool"
	"metiq/internal/testutil"
)

func TestChangedNIP51Wire(t *testing.T) {
	url := testutil.NewTestRelay(t)
	kp := testutil.NewTestKeyPair(t)
	pool := relaypool.NewPool()
	defer pool.Close("test done")
	// The mock relay's OK and EOSE drive completion; the deadline only guards hangs.
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	now := nostr.Now()
	for _, tc := range []struct {
		kind          int
		d, tag, value string
	}{
		{KindMuteSet, "shared", "word", "spam"},
		{KindSubscribedMuteSets, "", "a", "30029:" + kp.PubKeyHex() + ":shared"},
		{KindFavoriteFollowSets, "", "a", "30000:" + kp.PubKeyHex() + ":favorites"},
		{KindInstalledSlashCommands, "", "a", "31992:" + kp.PubKeyHex() + ":help"},
		{KindMediaFollows, "", "p", kp.PubKeyHex()},      // 10020 is not a favorite-list fallback.
		{KindKindMuteSet, "shared", "p", kp.PubKeyHex()}, // Legacy kind retains its own meaning.
	} {
		for _, value := range []string{"older", tc.value} {
			created := now - 1
			if value == tc.value {
				created++
			}
			tags := nostr.Tags{{tc.tag, value}}
			if tc.d != "" {
				tags = append(tags, nostr.Tag{"d", tc.d})
			}
			ev := nostr.Event{Kind: nostr.Kind(tc.kind), CreatedAt: created, Tags: tags}
			if err := kp.Keyer.SignEvent(ctx, &ev); err != nil {
				t.Fatal(err)
			}
			if err := pool.PublishRelay(ctx, url, ev).Error; err != nil {
				t.Fatal(err)
			}
		}
		// Fetch can return a partial result on its own 10s deadline. Keep
		// the test watchdog earlier and reject that path even if it got an EVENT.
		fetchCtx, stopFetch := context.WithTimeout(ctx, 9*time.Second)
		got, err := Fetch(fetchCtx, pool, []string{url}, kp.PubKeyHex(), tc.kind, tc.d)
		watchdogErr := fetchCtx.Err()
		stopFetch()
		if watchdogErr != nil {
			t.Fatalf("kind %d: fetch did not complete before watchdog: %v", tc.kind, watchdogErr)
		}
		if err != nil || got.Kind != tc.kind || got.DTag != tc.d || len(got.Entries) != 1 || got.Entries[0].Tag != tc.tag || got.Entries[0].Value != tc.value {
			t.Fatalf("kind %d: got %+v, %v", tc.kind, got, err)
		}
	}
}

// ─── Publish + Fetch round-trip ─────────────────────────────────────────────

func TestPublishAndFetch_RoundTrip(t *testing.T) {
	url := testutil.NewTestRelay(t)
	kp := testutil.NewTestKeyPair(t)

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	pool := relaypool.NewPool()

	list := &List{
		Kind:  10000, // mute list
		DTag:  "",
		Title: "My Mute List",
		Entries: []ListEntry{
			{Tag: "p", Value: "deadbeef01234567deadbeef01234567deadbeef01234567deadbeef01234567"},
			{Tag: "t", Value: "spam"},
		},
	}

	eventID, err := Publish(ctx, pool, kp.Keyer, []string{url}, list)
	if err != nil {
		t.Fatalf("publish: %v", err)
	}
	if eventID == "" {
		t.Fatal("expected non-empty event ID")
	}

	// Fetch it back
	got, err := Fetch(ctx, pool, []string{url}, kp.PubKeyHex(), 10000, "")
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if got.Kind != 10000 {
		t.Errorf("kind: %d", got.Kind)
	}
	if got.Title != "My Mute List" {
		t.Errorf("title: %q", got.Title)
	}
	if len(got.Entries) != 2 {
		t.Fatalf("expected 2 entries, got %d", len(got.Entries))
	}

	// Check entries
	foundP, foundT := false, false
	for _, e := range got.Entries {
		if e.Tag == "p" && e.Value == "deadbeef01234567deadbeef01234567deadbeef01234567deadbeef01234567" {
			foundP = true
		}
		if e.Tag == "t" && e.Value == "spam" {
			foundT = true
		}
	}
	if !foundP {
		t.Error("missing p entry")
	}
	if !foundT {
		t.Error("missing t entry")
	}
}

// ─── Publish + Fetch with d-tag ─────────────────────────────────────────────

func TestPublishAndFetch_WithDTag(t *testing.T) {
	url := testutil.NewTestRelay(t)
	kp := testutil.NewTestKeyPair(t)

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	pool := relaypool.NewPool()

	list := &List{
		Kind: 30000, // categorized people list
		DTag: "friends",
		Entries: []ListEntry{
			{Tag: "p", Value: "aaaa01234567890abcdef01234567890abcdef01234567890abcdef01234567"},
		},
	}

	_, err := Publish(ctx, pool, kp.Keyer, []string{url}, list)
	if err != nil {
		t.Fatalf("publish: %v", err)
	}

	got, err := Fetch(ctx, pool, []string{url}, kp.PubKeyHex(), 30000, "friends")
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if got.DTag != "friends" {
		t.Errorf("dtag: %q", got.DTag)
	}
	if len(got.Entries) != 1 {
		t.Errorf("entries: %d", len(got.Entries))
	}
}

// ─── Fetch not found ─────────────────────────────────────────────────────────

func TestFetch_NotFound(t *testing.T) {
	url := testutil.NewTestRelay(t)
	kp := testutil.NewTestKeyPair(t)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	pool := relaypool.NewPool()

	_, err := Fetch(ctx, pool, []string{url}, kp.PubKeyHex(), 10000, "")
	if err == nil {
		t.Error("expected error for non-existent list")
	}
}

// ─── Fetch invalid pubkey ────────────────────────────────────────────────────

func TestFetch_InvalidPubKey(t *testing.T) {
	url := testutil.NewTestRelay(t)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	pool := relaypool.NewPool()

	_, err := Fetch(ctx, pool, []string{url}, "not-a-hex-pubkey", 10000, "")
	if err == nil {
		t.Error("expected error for invalid pubkey")
	}
}

// ─── Publish replaceable overwrites ──────────────────────────────────────────

func TestPublish_ReplaceableOverwrites(t *testing.T) {
	url := testutil.NewTestRelay(t)
	kp := testutil.NewTestKeyPair(t)

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	pool := relaypool.NewPool()

	// Publish first version
	list1 := &List{
		Kind:    10000,
		Entries: []ListEntry{{Tag: "p", Value: "aaaa01234567890abcdef01234567890abcdef01234567890abcdef01234567"}},
	}
	_, err := Publish(ctx, pool, kp.Keyer, []string{url}, list1)
	if err != nil {
		t.Fatalf("publish v1: %v", err)
	}

	// Nostr timestamps have second resolution (nostr.Now() returns seconds).
	// A replaceable event needs a strictly newer created_at to replace the
	// prior version on the relay.  We must advance the wall-clock by at
	// least one full second.  There is no protocol-level alternative to
	// this wait.
	time.Sleep(1100 * time.Millisecond)

	// Publish second version (should replace)
	list2 := &List{
		Kind:    10000,
		Entries: []ListEntry{{Tag: "t", Value: "updated"}},
	}
	_, err = Publish(ctx, pool, kp.Keyer, []string{url}, list2)
	if err != nil {
		t.Fatalf("publish v2: %v", err)
	}

	// Fetch should return the latest
	got, err := Fetch(ctx, pool, []string{url}, kp.PubKeyHex(), 10000, "")
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}

	// Should have the v2 entry, not v1
	if len(got.Entries) != 1 {
		t.Fatalf("expected 1 entry, got %d", len(got.Entries))
	}
	if got.Entries[0].Tag != "t" || got.Entries[0].Value != "updated" {
		t.Errorf("expected updated entry, got %v", got.Entries[0])
	}
}

// ─── Publish with petname and relay hints ────────────────────────────────────

func TestPublish_EntryWithRelayAndPetname(t *testing.T) {
	url := testutil.NewTestRelay(t)
	kp := testutil.NewTestKeyPair(t)

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	pool := relaypool.NewPool()

	list := &List{
		Kind: 30000,
		DTag: "buddies",
		Entries: []ListEntry{
			{
				Tag:     "p",
				Value:   "bbbb01234567890abcdef01234567890abcdef01234567890abcdef01234567",
				Relay:   "wss://relay.example",
				Petname: "alice",
			},
		},
	}

	_, err := Publish(ctx, pool, kp.Keyer, []string{url}, list)
	if err != nil {
		t.Fatalf("publish: %v", err)
	}

	got, err := Fetch(ctx, pool, []string{url}, kp.PubKeyHex(), 30000, "buddies")
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}

	if len(got.Entries) != 1 {
		t.Fatalf("expected 1 entry, got %d", len(got.Entries))
	}
	e := got.Entries[0]
	if e.Relay != "wss://relay.example" {
		t.Errorf("relay: %q", e.Relay)
	}
	if e.Petname != "alice" {
		t.Errorf("petname: %q", e.Petname)
	}
}

// ─── Subscribe live updates ──────────────────────────────────────────────────

func TestSubscribe_LiveUpdates(t *testing.T) {
	kp := testutil.NewTestKeyPair(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ready := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.CloseNow()
		var req []json.RawMessage
		if err := wsjson.Read(ctx, conn, &req); err != nil {
			t.Error(err)
			return
		}
		var f nostr.Filter
		if len(req) != 3 || string(req[0]) != `"REQ"` || json.Unmarshal(req[2], &f) != nil ||
			len(f.Authors) != 1 || f.Authors[0] != kp.PublicKey || len(f.Kinds) != 1 || f.Kinds[0] != 10000 {
			t.Errorf("wrong list REQ: %s", req)
			return
		}
		send := func(frame ...any) bool {
			if err := wsjson.Write(ctx, conn, frame); err != nil {
				t.Error(err)
				return false
			}
			return true
		}
		if !send("EOSE", req[1]) {
			return
		}
		close(ready)
		var published []json.RawMessage
		if err := wsjson.Read(ctx, conn, &published); err != nil {
			t.Error(err)
			return
		}
		var evt nostr.Event
		if len(published) != 2 || string(published[0]) != `"EVENT"` || json.Unmarshal(published[1], &evt) != nil {
			t.Errorf("wrong list EVENT: %s", published)
			return
		}
		if !send("OK", evt.ID.Hex(), true, "") || !send("EVENT", req[1], evt) ||
			!send("CLOSED", req[1], "restricted: fixture complete") {
			return
		}
		// Keep the shared socket open until the pool closes it.
		var extra []json.RawMessage
		if err := wsjson.Read(ctx, conn, &extra); err == nil {
			t.Errorf("unexpected frame: %s", extra)
		}
	}))
	defer srv.Close()
	url := "ws" + srv.URL[4:]
	pool := relaypool.NewPool()
	defer pool.Close("test done")
	store := NewListStore()
	done := make(chan struct{})
	go func() {
		defer close(done)
		subscribe(ctx, pool, store, []string{url}, []string{kp.PubKeyHex()}, []int{10000})
	}()
	select {
	case <-ready:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	const entry = "cccc01234567890abcdef01234567890abcdef01234567890abcdef01234567"
	list := &List{Kind: 10000, Entries: []ListEntry{{Tag: "p", Value: entry}}}
	id, err := Publish(ctx, pool, kp.Keyer, []string{url}, list)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	got, ok := store.Get(kp.PubKeyHex(), 10000, "")
	if !ok || got.EventID != id || len(got.Entries) != 1 || got.Entries[0].Value != entry {
		t.Fatalf("store did not receive live list update: %+v", got)
	}
}

// ─── Subscribe with no pubkeys/relays (no-op) ───────────────────────────────

func TestSubscribe_NoPubkeys(t *testing.T) {
	url := testutil.NewTestRelay(t)
	store := NewListStore()
	// Should return immediately without panic
	Subscribe(t.Context(), nil, store, []string{url}, nil, []int{10000})
}

func TestSubscribe_NoRelays(t *testing.T) {
	store := NewListStore()
	Subscribe(t.Context(), nil, store, nil, []string{"deadbeef"}, []int{10000})
}
