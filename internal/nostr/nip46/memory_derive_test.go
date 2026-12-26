package nip46

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/nip44"
	"metiq/internal/nostr/nipae"
	"metiq/internal/nostr/nostrhex"
)

type memorySignerFixture struct {
	client, signer nostr.PubKey
	channel        [32]byte
	transportKey   nostr.SecretKey
	requests       chan Request
	replies        chan nostr.Event
	ready          chan struct{}
}

func newMemorySignerFixture(t *testing.T) (*Client, *memorySignerFixture) {
	t.Helper()
	local, remote := nostr.Generate(), nostr.Generate()
	key, err := nip44.GenerateConversationKey(local.Public(), remote)
	if err != nil {
		t.Fatal(err)
	}
	f := &memorySignerFixture{
		client: local.Public(), signer: remote.Public(), channel: key, transportKey: remote,
		requests: make(chan Request), replies: make(chan nostr.Event, 1), ready: make(chan struct{}, 1),
	}
	f.ready <- struct{}{} // initial response REQ has reached EOSE
	c, err := NewClient(t.Context(), ClientOptions{ClientKey: local, RemoteSigner: remote.Public(), Relays: []string{"wss://relay.example"}, Transport: f})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	return c, f
}

func (f *memorySignerFixture) Subscribe(_ context.Context, _ []string, filter nostr.Filter) Subscription {
	if !reflect.DeepEqual(filter.Kinds, []nostr.Kind{Kind}) || !reflect.DeepEqual(filter.Authors, []nostr.PubKey{f.signer}) ||
		!reflect.DeepEqual(filter.Tags, nostr.TagMap{"p": {f.client.Hex()}}) {
		panic("unscoped response filter")
	}
	return Subscription{Events: f.replies, Ready: f.ready}
}

func (f *memorySignerFixture) Publish(ctx context.Context, _ []string, event nostr.Event) error {
	if event.PubKey != f.client || !event.CheckID() || !event.VerifySignature() || !hasPTag(event.Tags, f.signer.Hex()) {
		return errors.New("invalid signer request event")
	}
	body, err := nip44.Decrypt(event.Content, f.channel)
	if err != nil {
		return err
	}
	var req Request
	if len(body) > MaxRequestBytes || json.Unmarshal([]byte(body), &req) != nil {
		return errors.New("invalid signer request")
	}
	select {
	case f.requests <- req:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (f *memorySignerFixture) reply(t *testing.T, r Response) {
	t.Helper()
	body, err := encodeJSON(r)
	if err != nil {
		t.Fatal(err)
	}
	enc, err := nip44.Encrypt(body, f.channel)
	if err != nil {
		t.Fatal(err)
	}
	e := nostr.Event{Kind: Kind, CreatedAt: nostr.Now(), Tags: nostr.Tags{{"p", f.client.Hex()}}, Content: enc}
	if err := e.Sign(f.transportKey); err != nil {
		t.Fatal(err)
	}
	f.replies <- e
}

func memoryFixtureNext[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(5 * time.Second):
		t.Fatal("fixture barrier not reached")
	}
	panic("unreachable")
}

func TestMemoryDeriveProfileVectors(t *testing.T) {
	// Verbatim fixture from cascadia-nips schemas/memory/derivation-vectors.json.
	var v struct {
		Secret string `json:"agent_secret_key"`
		Owner  string `json:"owner_public_key"`
		Cases  []struct {
			Slug     string
			D        string
			Request  Request
			Response Response
		} `json:"vectors"`
	}
	raw, err := os.ReadFile("testdata/nip-cas-0012-derivation.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	var agent nostr.SecretKey
	sec, err := hex.DecodeString(v.Secret)
	if err != nil || len(sec) != len(agent) {
		t.Fatal("invalid fixture secret")
	}
	copy(agent[:], sec)
	owner, err := nostrhex.PubKey(v.Owner)
	if err != nil {
		t.Fatal(err)
	}
	client, fixture := newMemorySignerFixture(t)
	for _, tc := range v.Cases {
		t.Run(tc.Slug, func(t *testing.T) {
			reply := make(chan error, 1)
			go func() {
				d, err := client.DeriveMemoryAddress(t.Context(), owner, tc.Slug)
				if err == nil && d != tc.D {
					err = fmt.Errorf("derived %s; want %s", d, tc.D)
				}
				reply <- err
			}()
			req := memoryFixtureNext(t, fixture.requests)
			if req.Method != tc.Request.Method || !reflect.DeepEqual(req.Params, tc.Request.Params) {
				t.Fatalf("unexpected request: %+v", req)
			}
			// Test-only signer: derive from the agent key, not the independent
			// transport key. Only the keyed hash crosses the NIP-46 channel.
			key, err := nip44.GenerateConversationKey(owner, agent)
			if err != nil {
				t.Fatal(err)
			}
			mac := hmac.New(sha256.New, key[:])
			mac.Write([]byte(req.Params[1] + "\x00" + req.Params[2]))
			result := hex.EncodeToString(mac.Sum(nil))
			if result != tc.Response.Result {
				t.Fatal("fixture does not match profile")
			}
			fixture.reply(t, Response{ID: req.ID, Result: result})
			if err := memoryFixtureNext(t, reply); err != nil {
				t.Fatal(err)
			}
		})
	}
	if len(v.Cases) == 0 {
		t.Fatal("empty profile")
	}
}

func TestMemoryDeriveRefusalAndRequestLimit(t *testing.T) {
	c, f := newMemorySignerFixture(t)
	for _, msg := range []string{"unsupported NIP-46 method", "session revoked"} {
		reply := make(chan error, 1)
		go func() {
			_, err := c.DeriveMemoryAddress(t.Context(), f.client, "core")
			reply <- err
		}()
		req := memoryFixtureNext(t, f.requests)
		f.reply(t, Response{ID: req.ID, Error: msg})
		err := memoryFixtureNext(t, reply)
		var rpc *RPCError
		if msg == "session revoked" {
			if !errors.As(err, &rpc) || rpc.Message != msg {
				t.Fatalf("refusal lost: %v", err)
			}
		} else if !errors.Is(err, nipae.ErrDerivationUnavailable) {
			t.Fatalf("unsupported method lost: %v", err)
		}
	}
	// Escaped serialized request can exceed the limit despite a short input.
	if _, err := c.Encrypt(t.Context(), strings.Repeat("\\", MaxRequestBytes/2), f.client); !errors.Is(err, nipae.ErrPlaintextTooLarge) {
		t.Fatalf("oversize request was not refused: %v", err)
	}
}

func TestMemorySignerResendsSameRequestOnBackoffAndEOSE(t *testing.T) {
	c, f := newMemorySignerFixture(t)
	memoryFixtureNext(t, c.subReady)
	r := c.RequestRecovery()
	type armed struct {
		after time.Duration
		tick  chan time.Time
	}
	arms := make(chan armed)
	now := time.Date(2026, 12, 26, 0, 0, 0, 0, time.UTC)
	r.now = func() time.Time { return now }
	r.jitter = func(d time.Duration) time.Duration { return d }
	r.timer = func(d time.Duration) (<-chan time.Time, func()) {
		a := armed{d, make(chan time.Time, 1)}
		arms <- a
		return a.tick, func() {}
	}
	reply := make(chan error, 1)
	go func() {
		_, err := c.DeriveMemoryAddress(r.Context(t.Context()), f.client, "core")
		reply <- err
	}()
	first := memoryFixtureNext(t, f.requests)
	tick := memoryFixtureNext(t, arms)
	if tick.after != 30*time.Second || r.Status().NextResend != now.Add(tick.after) {
		t.Fatal("wrong initial retry")
	}
	tick.tick <- now.Add(tick.after)
	check := func() {
		t.Helper()
		if req := memoryFixtureNext(t, f.requests); !reflect.DeepEqual(first, req) {
			t.Fatalf("new request instead of resend: %+v", req)
		}
	}
	check()
	tick = memoryFixtureNext(t, arms)
	for _, want := range []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 15 * time.Minute, 15 * time.Minute} {
		if tick.after != want {
			t.Fatalf("backoff: %v, want %v", tick.after, want)
		}
		tick.tick <- now.Add(tick.after)
		check()
		tick = memoryFixtureNext(t, arms)
	}
	select {
	case f.ready <- struct{}{}:
	case <-time.After(5 * time.Second):
		t.Fatal("response consumer did not observe EOSE")
	}
	check()
	memoryFixtureNext(t, arms)
	r.Resend()
	check()
	memoryFixtureNext(t, arms)
	select {
	case err := <-reply:
		t.Fatalf("request completed without a reply: %v", err)
	default:
	}
	f.reply(t, Response{ID: first.ID, Result: strings.Repeat("a", 64)})
	if err := memoryFixtureNext(t, reply); err != nil {
		t.Fatal(err)
	}
	if got := r.Status(); !got.Reachable || got.LastReply != now || !got.NextResend.IsZero() {
		t.Fatalf("status: %+v", got)
	}
}

func TestMemorySignerUnansweredRequestDoesNotBlockDaemonRPC(t *testing.T) {
	c, f := newMemorySignerFixture(t)
	memoryFixtureNext(t, c.subReady)
	r := c.RequestRecovery()
	derived := make(chan error, 1)
	go func() {
		_, err := c.DeriveMemoryAddress(r.Context(t.Context()), f.client, "core")
		derived <- err
	}()
	pending := memoryFixtureNext(t, f.requests)
	ping := make(chan error, 1)
	go func() { ping <- c.Ping(t.Context()) }()
	ordinary := memoryFixtureNext(t, f.requests)
	if ordinary.Method != MethodPing || ordinary.ID == pending.ID {
		t.Fatalf("invalid daemon RPC %+v", ordinary)
	}
	f.reply(t, Response{ID: ordinary.ID, Result: "pong"})
	if err := memoryFixtureNext(t, ping); err != nil {
		t.Fatal(err)
	}
	resent := memoryFixtureNext(t, f.requests)
	if !reflect.DeepEqual(pending, resent) {
		t.Fatalf("wrong pending resend: %+v", resent)
	}
	f.reply(t, Response{ID: pending.ID, Result: strings.Repeat("a", 64)})
	if err := memoryFixtureNext(t, derived); err != nil {
		t.Fatal(err)
	}
}

func TestMemoryDerivePermissionIsLabelScoped(t *testing.T) {
	want := MethodNIP44Derive + ":" + MemoryDeriveLabel
	p, err := ParsePermissions(want)
	if err != nil || p.Empty() || p.String() != want || p.Allows(MethodNIP44Derive, 0) {
		t.Fatalf("not a label-scoped permission: %v %q", err, p.String())
	}
	for _, bad := range []string{MethodNIP44Derive, MethodNIP44Derive + ":other"} {
		if _, err := ParsePermissions(bad); err == nil {
			t.Fatalf("accepted %q", bad)
		}
	}
}
