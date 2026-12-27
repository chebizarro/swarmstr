package nipab

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/nip44"
	"github.com/btcsuite/btcd/btcutil/bech32"
	"github.com/decred/dcrd/dcrec/secp256k1/v4"
)

const pairingRelay = "wss://pair.example/"

type fixtureClock struct {
	now    time.Time
	timers map[*fixtureTimer]struct{}
}
type fixtureTimer struct {
	due time.Time
	f   func()
}

func (c *fixtureClock) Now() time.Time { return c.now }
func (c *fixtureClock) AfterFunc(d time.Duration, f func()) func() {
	if c.timers == nil {
		c.timers = make(map[*fixtureTimer]struct{})
	}
	timer := &fixtureTimer{c.now.Add(d), f}
	c.timers[timer] = struct{}{}
	return func() { delete(c.timers, timer) }
}
func (c *fixtureClock) advance(n time.Duration) {
	c.now = c.now.Add(n)
	for timer := range c.timers {
		if !timer.due.After(c.now) {
			delete(c.timers, timer)
			timer.f()
		}
	}
}

// A synchronous fixture: Subscribe installs a REQ and returns at EOSE;
// Publish verifies the event, yields a positive OK and queues matching EVENT
// frames. Deliver explicitly crosses a frame barrier, never a sleep.
type fixtureRelay struct {
	t             *testing.T
	links         []*fixtureLink
	published     []nostr.Event
	beforePublish func(nostr.Event) error
}
type fixtureLink struct {
	relay  *fixtureRelay
	filter nostr.Filter
	auth   SignAuth
	queue  []nostr.Event
	closed bool
}

func (r *fixtureRelay) Subscribe(_ context.Context, relays []string, source bool, f nostr.Filter, auth SignAuth) (Link, error) {
	r.t.Helper()
	if len(relays) < 1 || relays[0] != pairingRelay || len(f.Kinds) != 1 || f.Kinds[0] != Kind || len(f.Tags["p"]) != 1 || f.Since == 0 || (source && len(f.Authors) != 0) || (!source && len(f.Authors) != 1) {
		r.t.Fatal("bad pairing REQ")
	}
	e, err := auth(relays[0], "fixture-challenge")
	if err != nil || e.Kind != nostr.KindClientAuthentication || !e.CheckID() || !e.VerifySignature() || e.PubKey.Hex() != f.Tags["p"][0] {
		r.t.Fatal("bad AUTH event", err)
	}
	l := &fixtureLink{relay: r, filter: f, auth: auth}
	r.links = append(r.links, l)
	return l, nil
}
func (l *fixtureLink) Close() { l.closed = true }
func (l *fixtureLink) Publish(ctx context.Context, e nostr.Event) error {
	l.relay.t.Helper()
	if err := ctx.Err(); err != nil {
		return err
	}
	if l.closed || e.Kind != Kind || len(e.Tags) != 1 || len(e.Tags[0]) != 2 || e.Tags[0][0] != "p" || !e.CheckID() || !e.VerifySignature() {
		l.relay.t.Fatal("invalid publication")
	}
	l.relay.published = append(l.relay.published, e)
	if l.relay.beforePublish != nil {
		if err := l.relay.beforePublish(e); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, sub := range l.relay.links {
		if !sub.closed && sub.filter.Matches(e) {
			sub.queue = append(sub.queue, e)
		}
	}
	return nil
}
func deliver(t *testing.T, s *Session, l *fixtureLink) error {
	t.Helper()
	if len(l.queue) == 0 {
		t.Fatal("expected EVENT frame")
	}
	e := l.queue[0]
	l.queue = l.queue[1:]
	return s.Receive(t.Context(), e)
}
func requireErr(t *testing.T, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("error = %v, want %v", err, want)
	}
}

func profile(t *testing.T) []byte {
	t.Helper()
	// Framing-only NIP-49 fixture; no passphrase or KDF belongs to this package.
	b := make([]byte, 91)
	b[0] = 2
	b[1] = 16
	words, err := bech32.ConvertBits(b, 8, 5, true)
	requireErr(t, err, nil)
	ncryptsec, err := bech32.Encode("ncryptsec", words)
	requireErr(t, err, nil)
	return fmt.Appendf(nil, `{"app":"%s","version":1,"data":{"agent":"%s","owner":"%s","relays":["wss://memory.example/"],"ncryptsec":"%s"}}`, Application, nostr.KeyOne.Public().Hex(), nostr.SecretKey{31: 2}.Public().Hex(), ncryptsec)
}

func fixture(t *testing.T, importer ImportPayload) (*fixtureClock, *fixtureRelay, *Session, *Session, string) {
	t.Helper()
	if importer == nil {
		importer = func(context.Context, []byte) error { t.Fatal("unexpected import"); return nil }
	}
	c := &fixtureClock{now: time.Unix(1798156800, 0)}
	r := &fixtureRelay{t: t}
	src, uri, err := StartSource(t.Context(), r, c, []string{pairingRelay})
	requireErr(t, err, nil)
	dst, err := StartTarget(t.Context(), r, c, uri, importer)
	requireErr(t, err, nil)
	t.Cleanup(func() { _ = src.Cancel(context.Background()); _ = dst.Cancel(context.Background()) })
	return c, r, src, dst, uri
}

func erased(t *testing.T, s *Session, l *fixtureLink, key *secp256k1.PrivateKey, sid, transcript []byte) {
	t.Helper()
	zero := func(b []byte) bool { return bytes.Equal(b, make([]byte, len(b))) }
	if !l.closed || !s.Deadline().IsZero() || s.key != nil || !key.Key.IsZero() || !zero(s.secret[:]) || !zero(s.code[:]) || !zero(sid) || !zero(transcript) || s.buffered != nil || s.seen != nil || s.importPayload != nil {
		t.Fatal("terminal session kept ceremony material or an open subscription")
	}
	_, err := l.auth(pairingRelay, "late")
	requireErr(t, err, ErrState)
}

func TestCeremonyFirstOfferDualConsentAndWipe(t *testing.T) {
	want := profile(t)
	send := bytes.Clone(want)
	var borrowed []byte
	imports := 0
	c, r, src, dst, uri := fixture(t, func(_ context.Context, raw []byte) error {
		if !bytes.Equal(raw, want) {
			t.Fatal("wrong custom payload")
		}
		imports++
		borrowed = raw
		return nil
	})
	sl, dl := r.links[0], r.links[1]
	offer := sl.queue[0]
	// Malformed and out-of-order traffic does not advance or extend the wait.
	invalid := offer
	invalid.ID[0] ^= 1
	waitUntil := src.Deadline()
	requireErr(t, src.Receive(t.Context(), invalid), nil)
	requireErr(t, dst.send(t.Context(), []byte(`{"type":"complete","success":true}`)), nil)
	sl.queue[0], sl.queue[1] = sl.queue[1], sl.queue[0]
	requireErr(t, deliver(t, src, sl), nil)
	if src.Status().State != Waiting || src.Deadline() != waitUntil {
		t.Fatal("invalid input advanced waiting")
	}
	requireErr(t, deliver(t, src, sl), nil)
	if src.Status().Code != dst.Status().Code || len(src.Status().Code) != 6 {
		t.Fatal("SAS mismatch")
	}
	challenger, err := StartTarget(t.Context(), r, c, uri, dst.importPayload)
	requireErr(t, err, nil)
	t.Cleanup(func() { _ = challenger.Cancel(context.Background()) })
	requireErr(t, src.Receive(t.Context(), offer), nil)
	later := sl.queue[0]
	requireErr(t, deliver(t, src, sl), nil)
	requireErr(t, src.Receive(t.Context(), later), nil)
	if src.Status().IgnoredOffers != 1 || src.peer != dst.pub {
		t.Fatal("first valid offer did not lock the peer")
	}
	if imports != 0 {
		t.Fatal("imported before comparison")
	}
	sk, ds := src.key, dst.key
	sid, sas := src.sid, src.transcript
	did, das := dst.sid, dst.transcript
	requireErr(t, src.Confirm(t.Context(), true, func(context.Context) ([]byte, error) { return send, nil }), nil)
	if !bytes.Equal(send, make([]byte, len(send))) {
		t.Fatal("source retained plaintext")
	}
	requireErr(t, deliver(t, dst, dl), nil)
	payload := dl.queue[0]
	requireErr(t, deliver(t, dst, dl), nil)
	requireErr(t, dst.Receive(t.Context(), payload), nil)
	if imports != 0 || dst.buffered == nil || len(sl.queue) != 0 {
		t.Fatal("target did not wait for explicit consent")
	}
	requireErr(t, dst.Confirm(t.Context(), true, nil), nil)
	if imports != 1 || !bytes.Equal(borrowed, make([]byte, len(borrowed))) || dst.Status().State != Complete {
		t.Fatal("payload not imported once and wiped")
	}
	ack := sl.queue[0]
	requireErr(t, deliver(t, src, sl), nil)
	requireErr(t, src.Receive(t.Context(), ack), nil)
	requireErr(t, dst.Receive(t.Context(), payload), nil)
	if src.Status().State != Complete || imports != 1 || src.Status().IgnoredOffers != 1 {
		t.Fatal("completion was not idempotent")
	}
	erased(t, src, sl, sk, sid, sas)
	erased(t, dst, dl, ds, did, das)
}

func TestDenialAndTranscriptMismatch(t *testing.T) {
	for _, test := range []string{"source mismatch", "target mismatch", "invalid transcript"} {
		t.Run(test, func(t *testing.T) {
			_, r, src, dst, _ := fixture(t, nil)
			sl, dl := r.links[0], r.links[1]
			requireErr(t, deliver(t, src, sl), nil)
			sk, dk := src.key, dst.key
			sid, st, did, dt := src.sid, src.transcript, dst.sid, dst.transcript
			switch test {
			case "source mismatch":
				requireErr(t, src.Confirm(t.Context(), false, func(context.Context) ([]byte, error) { t.Fatal("prepared payload after mismatch"); return nil, nil }), ErrMismatch)
				requireErr(t, deliver(t, dst, dl), ErrMismatch)
			case "target mismatch":
				requireErr(t, dst.Confirm(t.Context(), false, nil), ErrMismatch)
				requireErr(t, deliver(t, src, sl), ErrMismatch)
			case "invalid transcript":
				requireErr(t, src.send(t.Context(), []byte(`{"type":"sas-confirm","transcript_hash":"`+strings.Repeat("0", 64)+`"}`)), nil)
				requireErr(t, deliver(t, dst, dl), ErrMismatch)
				requireErr(t, deliver(t, src, sl), ErrMismatch)
			}
			erased(t, src, sl, sk, sid, st)
			erased(t, dst, dl, dk, did, dt)
		})
	}
}

func TestStepExpiryAndUnknownResult(t *testing.T) {
	t.Run("step", func(t *testing.T) {
		c, r, src, _, _ := fixture(t, nil)
		k, sid := src.key, src.sid
		c.advance(StepLimit - time.Nanosecond)
		requireErr(t, src.Expire(t.Context()), nil)
		c.advance(time.Nanosecond)
		requireErr(t, deliver(t, src, r.links[0]), ErrTimeout) // timer/frame tie expires first
		if src.Status().State != Failed || src.Status().IgnoredOffers != 0 {
			t.Fatal(src.Status())
		}
		erased(t, src, r.links[0], k, sid, nil)
	})
	t.Run("in-flight OK wait expires", func(t *testing.T) {
		c, r, src, _, _ := fixture(t, nil)
		sl := r.links[0]
		requireErr(t, deliver(t, src, sl), nil)
		k, sid, tr := src.key, src.sid, src.transcript
		r.beforePublish = func(nostr.Event) error { c.advance(StepLimit); return nil }
		requireErr(t, src.Confirm(t.Context(), true, func(context.Context) ([]byte, error) { return profile(t), nil }), ErrTimeout)
		if len(r.published) != 2 || len(c.timers) != 0 {
			t.Fatal("expired OK wait left pending I/O or sent a payload")
		}
		erased(t, src, sl, k, sid, tr)
	})
	t.Run("unknown without complete", func(t *testing.T) {
		c, r, src, _, _ := fixture(t, nil)
		sl := r.links[0]
		requireErr(t, deliver(t, src, sl), nil)
		requireErr(t, src.Confirm(t.Context(), true, func(context.Context) ([]byte, error) { return profile(t), nil }), nil)
		before := len(r.published)
		k, sid, st := src.key, src.sid, src.transcript
		c.advance(StepLimit)
		requireErr(t, src.Expire(t.Context()), ErrUnknown)
		if src.Status().State != Unknown || len(r.published) != before {
			t.Fatal("missing ACK was made definitive or resent")
		}
		erased(t, src, sl, k, sid, st)
	})
}

func TestAbsoluteSessionExpiry(t *testing.T) {
	c := &fixtureClock{now: time.Unix(1798156800, 0)}
	r := &fixtureRelay{t: t}
	src, uri, err := StartSource(t.Context(), r, c, []string{pairingRelay})
	requireErr(t, err, nil)
	t.Cleanup(func() { _ = src.Cancel(context.Background()) })
	// Sending the target offer consumes 29 seconds. Its following steps run
	// independently from the source, as on distinct devices.
	r.beforePublish = func(nostr.Event) error { c.advance(29 * time.Second); return nil }
	dst, err := StartTarget(t.Context(), r, c, uri, func(context.Context, []byte) error { t.Fatal("expired payload imported"); return nil })
	requireErr(t, err, nil)
	t.Cleanup(func() { _ = dst.Cancel(context.Background()) })
	r.beforePublish = nil
	requireErr(t, deliver(t, src, r.links[0]), nil)
	c.advance(29 * time.Second)
	requireErr(t, src.send(t.Context(), appendHex([]byte(`{"type":"sas-confirm","transcript_hash":"`), src.transcript)), nil)
	requireErr(t, deliver(t, dst, r.links[1]), nil)
	c.advance(29 * time.Second)
	requireErr(t, dst.Confirm(t.Context(), true, nil), nil)
	// This target has visited the same number of states as the draft. Check
	// the absolute cap directly when an otherwise valid step starts late.
	c.advance(29 * time.Second)
	dst.advance(Transferring)
	if got := dst.Deadline().Sub(dst.start); got != SessionLimit {
		t.Fatalf("absolute deadline = %v", got)
	}
	k, sid, tr := dst.key, dst.sid, dst.transcript
	c.advance(4 * time.Second)
	requireErr(t, dst.Expire(t.Context()), ErrTimeout)
	erased(t, dst, r.links[1], k, sid, tr)
}

func TestAcknowledgementFailureAndRelayClose(t *testing.T) {
	for _, reason := range []string{"storage rejected", "OK false", "CLOSED"} {
		t.Run(reason, func(t *testing.T) {
			_, r, src, dst, _ := fixture(t, func(context.Context, []byte) error { return errors.New("no storage") })
			sl, dl := r.links[0], r.links[1]
			requireErr(t, deliver(t, src, sl), nil)
			k, sid, tr := src.key, src.sid, src.transcript
			if reason == "CLOSED" {
				src.RelayFailed(errors.New("restricted: fixture"))
				requireErr(t, src.Status().Err, ErrTransport)
				erased(t, src, sl, k, sid, tr)
				return
			}
			if reason == "OK false" {
				r.beforePublish = func(nostr.Event) error { return errors.New("restricted: fixture") }
			}
			err := src.Confirm(t.Context(), true, func(context.Context) ([]byte, error) { return profile(t), nil })
			if reason == "OK false" {
				requireErr(t, err, ErrTransport)
				if !strings.Contains(err.Error(), "restricted: fixture") {
					t.Fatal(err)
				}
				erased(t, src, sl, k, sid, tr)
				return
			}
			requireErr(t, err, nil)
			requireErr(t, dst.Confirm(t.Context(), true, nil), nil)
			requireErr(t, deliver(t, dst, dl), nil)
			requireErr(t, deliver(t, dst, dl), ErrRejected)
			requireErr(t, deliver(t, src, sl), ErrRejected)
			erased(t, src, sl, k, sid, tr)
		})
	}
}

func TestDraftVectorsAndNIP44Interop(t *testing.T) {
	decode := func(s string) []byte { b, err := hex.DecodeString(s); requireErr(t, err, nil); return b }
	sec := decode("a1b2c3d4e5f6a7b8c9d0e1f2a3b4c5d6e7f8a9b0c1d2e3f4a5b6c7d8e9f0a1b2")
	prv := secp256k1.PrivKeyFromBytes(decode("7f4c11a9c9d1e3b5a7f2e4d6c8b0a2f4e6d8c0b2a4f6e8d0c2b4a6f8e0d2c4b5"))
	source := nostr.PubKey(prv.PubKey().SerializeCompressed()[1:])
	target := nostr.PubKey(decode("89a9fa762105d0aee2b19678246fe7b823aabbc4f4bf691a1ce8a70fcd36d6e4"))
	sid := derive(sec, nil, "nostr-pair-session-id")
	if hex.EncodeToString(sid) != "fb357d0f8e8d5a5ba3b2a91cb18c119e1567b07ffa38cdebb73e68df78f5a380" {
		t.Fatal("session ID vector failed")
	}
	shared, err := sharedKey(prv, target)
	requireErr(t, err, nil)
	if hex.EncodeToString(shared) != "9b4b6d6990713d89d6d9982e506ee1bbcde6f05c54d9d2978696e8a7274d4408" {
		t.Fatal("ECDH vector failed")
	}
	code, transcript := sas(shared, sec, sid, source, target)
	if string(code[:]) != "863346" || hex.EncodeToString(transcript) != "d662818ff8911fc60a2d025f8b8b4756107104e85888dd202d28db5ca2cf28d3" {
		t.Fatal("SAS/transcript vector failed")
	}
	key, err := hkdfConversation(shared)
	requireErr(t, err, nil)
	sdk, err := nip44.GenerateConversationKey(target, nostr.SecretKey(prv.Serialize()))
	requireErr(t, err, nil)
	if !bytes.Equal(key, sdk[:]) {
		t.Fatal("NIP-44 conversation key mismatch")
	}
	for _, n := range []int{1, 32, 33, 255, 256, 257, 4095, 65535} {
		txt := strings.Repeat("x", n)
		cipher, err := seal([]byte(txt), key)
		requireErr(t, err, nil)
		got, err := nip44.Decrypt(cipher, sdk)
		requireErr(t, err, nil)
		if got != txt {
			t.Fatal("SDK could not decrypt frame")
		}
		cipher, err = nip44.Encrypt(txt, sdk)
		requireErr(t, err, nil)
		frame, plain, err := open(cipher, key)
		requireErr(t, err, nil)
		if string(plain) != txt {
			t.Fatal("could not decrypt SDK frame")
		}
		clear(frame)
		encoded, err := base64.StdEncoding.DecodeString(cipher)
		requireErr(t, err, nil)
		encoded[0] = 1
		_, _, err = open(base64.StdEncoding.EncodeToString(encoded), key)
		requireErr(t, err, errCiphertext)
	}
}
