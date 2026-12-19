package runtime

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"fiatjaf.com/nostr"
	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"metiq/internal/nostr/events"
	"metiq/internal/nostr/publish"
	"metiq/internal/testutil"
)

func TestNIP01LimitZeroAndEmptyFilters(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	kp := testutil.NewTestKeyPair(t)
	relay := testutil.MustRelayConnect(t, testutil.NewTestRelay(t))
	old := nostr.Event{Kind: nostr.KindTextNote, CreatedAt: nostr.Now(), Content: "stored"}
	kp.SignEvent(t, &old)
	if err := relay.Publish(ctx, old); err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{`{"kinds":[]}`, `{"authors":[]}`, `{"ids":[]}`, `{"#p":[]}`} {
		var filter nostr.Filter
		if err := json.Unmarshal([]byte(raw), &filter); err != nil {
			t.Fatal(err)
		}
		if filter.Matches(old) {
			t.Fatalf("%s matched stored event", raw)
		}
	}
	sub, err := relay.Subscribe(ctx, nostr.Filter{Kinds: []nostr.Kind{nostr.KindTextNote}, Authors: []nostr.PubKey{kp.PublicKey}, LimitZero: true}, nostr.SubscriptionOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Unsub()
	select {
	case ev := <-sub.Events:
		t.Fatalf("limit:0 returned stored event: %v", ev)
	case <-sub.EndOfStoredEvents:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	live := nostr.Event{Kind: nostr.KindTextNote, CreatedAt: nostr.Now(), Content: "live"}
	kp.SignEvent(t, &live)
	if err := relay.Publish(ctx, live); err != nil {
		t.Fatal(err)
	}
	select {
	case ev := <-sub.Events:
		if ev.ID != live.ID {
			t.Fatalf("got %v, want live event", ev)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func TestNIP01OKAndClosedReasons(t *testing.T) {
	id := strings.Repeat("a", 64)
	for _, suffix := range []string{"", `,"1000"`} {
		env, err := nostr.ParseMessage(`["OK","` + id + `",false,"rate-limited: slow down"` + suffix + `]`)
		if err != nil {
			t.Fatal(err)
		}
		ok := env.(*nostr.OKEnvelope)
		if ok.EventID.Hex() != id || ok.OK || ok.Reason != "rate-limited: slow down" {
			t.Fatalf("bad OK: %+v", ok)
		}
	}
	env, err := nostr.ParseMessage(`["CLOSED","s1","restricted: not permitted"]`)
	if err != nil {
		t.Fatal(err)
	}
	closed := env.(*nostr.ClosedEnvelope)
	if closed.SubscriptionID != "s1" || closed.Reason != "restricted: not permitted" {
		t.Fatalf("bad CLOSED: %+v", closed)
	}
}

// This fixture verifies the pinned client's reactive AUTH fallback, not pre-AUTH privacy.
func TestNIP42ChallengeBoundNIP78Retry(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	const challenge = "socket-challenge"
	kp := testutil.NewTestKeyPair(t)
	evt := nostr.Event{Kind: nostr.Kind(events.KindAppData), CreatedAt: nostr.Now(), Tags: nostr.Tags{{"d", "fixture"}}, Content: "not private fixture data"}
	kp.SignEvent(t, &evt)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Accept") == "application/nostr+json" {
			_ = json.NewEncoder(w).Encode(map[string]any{"supported_nips": []int{11, 42, 78}, "limitation": map[string]bool{"auth_required": true}})
			return
		}
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.CloseNow()
		send := func(frame ...any) bool {
			if err := wsjson.Write(ctx, conn, frame); err != nil {
				t.Error(err)
				return false
			}
			return true
		}
		read := func(label string) *nostr.Event {
			var frame []json.RawMessage
			if err := wsjson.Read(ctx, conn, &frame); err != nil {
				t.Error(err)
				return nil
			}
			if len(frame) != 2 || string(frame[0]) != `"`+label+`"` {
				t.Errorf("expected %s, got %s", label, frame)
				return nil
			}
			var ev nostr.Event
			if err := json.Unmarshal(frame[1], &ev); err != nil || !ev.CheckID() || !ev.VerifySignature() || ev.PubKey != kp.PublicKey {
				t.Errorf("invalid %s: %v", label, err)
				return nil
			}
			return &ev
		}
		if !send("AUTH", challenge) {
			return
		}
		if first := read("EVENT"); first == nil || first.ID != evt.ID {
			t.Error("wrong initial EVENT")
			return
		}
		if !send("OK", evt.ID.Hex(), false, "auth-required: owner must authenticate") {
			return
		}
		auth := read("AUTH")
		if auth == nil {
			return
		}
		relayURL := "ws://" + r.Host
		if auth.Kind != nostr.KindClientAuthentication || auth.CreatedAt < nostr.Now()-5 || auth.CreatedAt > nostr.Now()+5 || auth.Content != "" || len(auth.Tags) != 2 || !auth.Tags.ContainsAny("challenge", []string{challenge}) || !auth.Tags.ContainsAny("relay", []string{relayURL}) {
			t.Errorf("AUTH is not bound to this relay and challenge: %+v", auth)
			return
		}
		if !send("OK", auth.ID.Hex(), true, "") {
			return
		}
		if second := read("EVENT"); second == nil || second.ID != evt.ID {
			t.Error("wrong authenticated EVENT")
			return
		}
		if !send("OK", evt.ID.Hex(), true, "") {
			return
		}
		// Hold the connection open until the client closes it, so the final OK
		// is consumed before teardown (no server-initiated close racing the OK).
		var drain []json.RawMessage
		_ = wsjson.Read(ctx, conn, &drain)
	}))
	defer srv.Close()
	url := "ws" + srv.URL[4:]
	info, err := RelayInfoWithClient(ctx, srv.Client(), url, 0)
	if err != nil || !info.Supports(42) || !info.Limitation.AuthRequired {
		t.Fatalf("relay info: %+v, %v", info, err)
	}
	pool := NewPoolNIP42(kp.Keyer)
	pool.RelayOptions.AuthHandler = nil // isolate the on-rejection path from eager AUTH
	defer pool.Close("test done")
	report, err := publish.PublishToAny(ctx, pool, []string{url}, evt)
	if err != nil || report.Accepted != 1 {
		t.Fatalf("publish: %+v, %v", report, err)
	}
}

func TestNIP92ProfileImageMetadataWire(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	url := testutil.NewTestRelay(t)
	kp := testutil.NewTestKeyPair(t)
	pool := nostr.NewPool()
	defer pool.Close("test done")
	const image = "https://example.test/picture"
	ev := nostr.Event{Kind: nostr.KindProfileMetadata, CreatedAt: nostr.Now() - 1, Content: `{"picture":"` + image + `"}`}
	kp.SignEvent(t, &ev)
	if _, err := publish.PublishToAny(ctx, pool, []string{url}, ev); err != nil {
		t.Fatal(err)
	}
	got, ok, err := FetchIdentityBoundProfile(ctx, pool, []string{url}, kp.PublicKey)
	if err != nil || !ok || got.Content.Picture != image || len(got.ImageMetadata) != 0 {
		t.Fatalf("legacy profile: %+v, %t, %v", got, ok, err)
	}
	ev.CreatedAt++
	ev.Tags = nostr.Tags{{"imeta", "url " + image, "fallback https://example.test/mirror", "fallback https://example.test/other"}, {"imeta", "url " + image + "-unrelated"}}
	kp.SignEvent(t, &ev)
	if _, err := publish.PublishToAny(ctx, pool, []string{url}, ev); err != nil {
		t.Fatal(err)
	}
	got, ok, err = FetchIdentityBoundProfile(ctx, pool, []string{url}, kp.PublicKey)
	if err != nil || !ok || len(got.ImageMetadata) != 1 || len(got.ImageMetadata[0]) != 4 {
		t.Fatalf("profile: %+v, %t, %v", got, ok, err)
	}
	if tags := profileImageTags(got.ImageMetadata, "https://example.test/new", ""); len(tags) != 0 {
		t.Fatalf("retained obsolete picture tags: %v", tags)
	}
}
