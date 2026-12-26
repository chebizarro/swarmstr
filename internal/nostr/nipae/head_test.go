package nipae

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/nip44"
	cascadia "git.sharegap.net/cascadia/cascadia-go"
)

var fixtureNow = time.Unix(1700000100, 0)

type fixture struct {
	Validator
	secret nostr.SecretKey
	key    [32]byte
}

func readFixture(t *testing.T, name string, out any) {
	t.Helper()
	data, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, out); err != nil {
		t.Fatal(err)
	}
}

func loadFixture(t *testing.T) fixture {
	t.Helper()
	var vec struct {
		AgentSecret string `json:"agent_secret_key"`
		OwnerSecret string `json:"owner_secret_key"`
		Agent       string `json:"agent_public_key"`
		Owner       string `json:"owner_public_key"`
		Key         string `json:"conversation_key"`
		Vectors     []struct{ Slug, D string }
	}
	readFixture(t, "derivation-vectors.json", &vec)
	secret := nostr.MustSecretKeyFromHex(vec.AgentSecret)
	ownerSecret := nostr.MustSecretKeyFromHex(vec.OwnerSecret)
	agent, owner := nostr.MustPubKeyFromHex(vec.Agent), nostr.MustPubKeyFromHex(vec.Owner)
	key, err := nip44.GenerateConversationKey(owner, secret)
	if err != nil || hex.EncodeToString(key[:]) != vec.Key {
		t.Fatalf("agent conversation key does not match fixture: %v", err)
	}
	ownerKey, err := nip44.GenerateConversationKey(agent, ownerSecret)
	if err != nil || ownerKey != key {
		t.Fatalf("owner conversation key does not match fixture: %v", err)
	}
	for _, v := range vec.Vectors {
		for _, k := range [][32]byte{key, ownerKey} {
			if got, err := DeriveAddress(k, v.Slug); err != nil || got != v.D {
				t.Fatalf("derive %q = %q, %v; want %q", v.Slug, got, err, v.D)
			}
		}
	}
	return fixture{secret: secret, key: key, Validator: Validator{
		Agent: agent, Owner: owner,
		Decrypt: func(_ context.Context, ciphertext string) (string, error) { return nip44.Decrypt(ciphertext, key) },
		Derive:  func(_ context.Context, slug string) (string, error) { return DeriveAddress(key, slug) },
	}}
}

func TestBuzzEventVectors(t *testing.T) {
	f := loadFixture(t)
	var v struct {
		Events []struct {
			Event            nostr.Event
			Plaintext, Nonce string
		}
	}
	readFixture(t, "buzz-events.json", &v)
	if len(v.Events) != 4 {
		t.Fatalf("got %d events, want 4", len(v.Events))
	}
	var candidates []*Candidate
	for _, tc := range v.Events {
		plaintext, err := f.Decrypt(t.Context(), tc.Event.Content)
		if err != nil || plaintext != tc.Plaintext {
			t.Fatalf("published ciphertext mismatch: %v", err)
		}
		nonce, err := hex.DecodeString(tc.Nonce)
		if err != nil {
			t.Fatal(err)
		}
		ciphertext, err := nip44.Encrypt(tc.Plaintext, f.key, nip44.WithCustomNonce(nonce))
		if err != nil || ciphertext != tc.Event.Content {
			t.Fatalf("fixture encryption mismatch: %v", err)
		}
		candidate, err := f.Validate(t.Context(), tc.Event, fixtureNow)
		if err != nil || !candidate.Verified() {
			t.Fatalf("fixture event not verified: %v", err)
		}
		candidates = append(candidates, candidate)
	}
	if got := candidates[3].Body(); got.Slug != CoreSlug || got.Profile != "test agent. see [[mem/example]] and [[mem/notes/2026-05-12]]." {
		t.Fatalf("unexpected core body: %#v", got)
	}
	got := SelectHead(candidates[0].Address(), candidates...)
	if got.Head != candidates[2] || !got.Head.Body().IsTombstone() || got.Unverified != nil {
		t.Fatal("newer tombstone did not supersede the write")
	}
}

func (f fixture) event(t *testing.T, slug, plaintext string) nostr.Event {
	t.Helper()
	d, err := DeriveAddress(f.key, slug)
	if err != nil {
		t.Fatal(err)
	}
	ciphertext, err := nip44.Encrypt(plaintext, f.key)
	if err != nil {
		t.Fatal(err)
	}
	evt := nostr.Event{Kind: cascadia.NIPAE_AGENT_ENGRAM, CreatedAt: nostr.Timestamp(fixtureNow.Unix()), Content: ciphertext,
		Tags: nostr.Tags{{cascadia.TagD, d}, {cascadia.TagP, f.Owner.Hex()}, {cascadia.TagAlt, "encrypted agent memory record"}, {cascadia.TagProtected}},
	}
	if err := evt.Sign(f.secret); err != nil {
		t.Fatal(err)
	}
	return evt
}

func TestValidateRejectsEnvelopeBeforeDecrypting(t *testing.T) {
	f := loadFixture(t)
	for _, tc := range []struct {
		name    string
		mutate  func(*nostr.Event)
		corrupt func(*testing.T, *nostr.Event)
	}{
		{name: "missing d", mutate: func(e *nostr.Event) { e.Tags = e.Tags[1:] }},
		{name: "missing p", mutate: func(e *nostr.Event) { e.Tags = e.Tags[:1] }},
		{name: "duplicate d", mutate: func(e *nostr.Event) { e.Tags = append(e.Tags, e.Tags[0]) }},
		{name: "duplicate empty p", mutate: func(e *nostr.Event) { e.Tags = append(e.Tags, nostr.Tag{cascadia.TagP}) }},
		{name: "valueless d", mutate: func(e *nostr.Event) { e.Tags[0] = e.Tags[0][:1] }},
		{name: "valueless p", mutate: func(e *nostr.Event) { e.Tags[1] = e.Tags[1][:1] }},
		{name: "uppercase d", mutate: func(e *nostr.Event) { e.Tags[0][1] = strings.ToUpper(e.Tags[0][1]) }},
		{name: "wrong owner", mutate: func(e *nostr.Event) { e.Tags[1][1] = f.Agent.Hex() }},
		{name: "wrong kind", mutate: func(e *nostr.Event) { e.Kind = cascadia.NIP78_APP_DATA_REGULAR }},
		{name: "too far in future", mutate: func(e *nostr.Event) { e.CreatedAt += 601 }},
		{name: "negative time", mutate: func(e *nostr.Event) { e.CreatedAt = -1 }},
		{name: "wrong signer", corrupt: func(t *testing.T, e *nostr.Event) {
			if err := e.Sign(nostr.MustSecretKeyFromHex(fmt.Sprintf("%064x", 2))); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "tampered ID", corrupt: func(t *testing.T, e *nostr.Event) { e.ID[0] ^= 1 }},
		{name: "tampered signature", corrupt: func(t *testing.T, e *nostr.Event) { e.Sig[0] ^= 1 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			evt := f.event(t, "core", `{"slug":"core","profile":"hello"}`)
			if tc.mutate != nil {
				tc.mutate(&evt)
				if err := evt.Sign(f.secret); err != nil {
					t.Fatal(err)
				}
			}
			if tc.corrupt != nil {
				tc.corrupt(t, &evt)
			}
			v := f.Validator
			v.Decrypt = func(context.Context, string) (string, error) {
				t.Fatal("invalid envelope reached decryption")
				return "", nil
			}
			if c, err := v.Validate(t.Context(), evt, fixtureNow); c != nil || err == nil {
				t.Fatalf("invalid envelope accepted: %v", err)
			}
		})
	}
}

func TestValidateRejectsInvalidContent(t *testing.T) {
	f := loadFixture(t)
	v := f.Validator
	for _, body := range []string{
		`{"slug":"mem/other","value":"wrong address"}`,
		`{"slug":"mem/example","value":true}`,
		`{"slug":"mem/example","value":null,"extra":[{"a":1,"a":2}]}`,
	} {
		evt := f.event(t, "mem/example", body)
		if c, err := v.Validate(t.Context(), evt, fixtureNow); c != nil || err == nil {
			t.Errorf("invalid body accepted: %v", err)
		}
	}
	evt := f.event(t, "core", `{"slug":"core","profile":"ok"}`)
	bad := evt
	bad.Content = "not NIP-44"
	if err := bad.Sign(f.secret); err != nil {
		t.Fatal(err)
	}
	if c, err := v.Validate(t.Context(), bad, fixtureNow); c != nil || err == nil {
		t.Errorf("invalid ciphertext accepted: %v", err)
	}
	// Simulate a remote key holder returning more than the application limit.
	v.Decrypt = func(context.Context, string) (string, error) {
		return `{"slug":"core","profile":"` + strings.Repeat("a", MaxPlaintextBytes) + `"}`, nil
	}
	if c, err := v.Validate(t.Context(), evt, fixtureNow); c != nil || !errors.Is(err, ErrPlaintextTooLarge) {
		t.Fatalf("oversize result: %v", err)
	}
}

func TestSelectHeadTieAndUnverified(t *testing.T) {
	f := loadFixture(t)
	evt1 := f.event(t, "mem/example", `{"slug":"mem/example","value":"first"}`)
	evt2 := f.event(t, "mem/example", `{"slug":"mem/example","value":"second"}`)
	evt3 := f.event(t, "mem/example", `{"slug":"mem/example","value":null}`)
	evt3.CreatedAt += 600
	if err := evt3.Sign(f.secret); err != nil {
		t.Fatal(err)
	}
	validate := func(v Validator, evt nostr.Event) *Candidate {
		t.Helper()
		c, err := v.Validate(t.Context(), evt, fixtureNow)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	c1, c2 := validate(f.Validator, evt1), validate(f.Validator, evt2)
	low := c1
	if bytes.Compare(evt1.ID[:], evt2.ID[:]) > 0 {
		low = c2
	}
	if SelectHead(c1.Address(), c1, c2, c2).Head != low || SelectHead(c1.Address(), c2, c1).Head != low {
		t.Fatal("tie did not converge on lowest event ID")
	}
	v := f.Validator
	v.Derive = nil
	unchecked := validate(v, evt3)
	if unchecked.Verified() {
		t.Fatal("unchecked candidate marked valid")
	}
	got := SelectHead(c1.Address(), c1, unchecked, c2)
	if got.Head != low || got.Unverified != unchecked || SelectHead(c1.Address(), unchecked).Head != nil {
		t.Fatal("unchecked candidate affected head selection")
	}
	other := c1.Address()
	other.Owner = f.Agent
	if got := SelectHead(other, c1, unchecked); got.Head != nil || got.Unverified != nil {
		t.Fatal("candidate crossed memory spaces")
	}
	v.Derive = func(context.Context, string) (string, error) {
		return "", fmt.Errorf("remote method: %w", ErrDerivationUnavailable)
	}
	if validate(v, evt3).Verified() {
		t.Fatal("unsupported derivation marked valid")
	}
	v.Derive = func(context.Context, string) (string, error) { return "", context.DeadlineExceeded }
	if c, err := v.Validate(t.Context(), evt3, fixtureNow); c != nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("temporary error misclassified: %v", err)
	}
	verified := validate(f.Validator, evt3)
	if got := SelectHead(c1.Address(), c1, c2, verified); got.Head != verified || !got.Head.Body().IsTombstone() {
		t.Fatal("verified newer tombstone did not win")
	}
}
