package nipab

import (
	"context"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"sync"
	"time"

	"fiatjaf.com/nostr"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	"metiq/internal/nostr/events"
)

const (
	SessionLimit = 120 * time.Second
	StepLimit    = 30 * time.Second
	Kind         = nostr.Kind(events.NIPAB_DEVICE_PAIRING)
)

var (
	ErrTimeout   = errors.New("pairing expired")
	ErrUnknown   = errors.New("transfer sent; verify on the target device")
	ErrMismatch  = errors.New("pairing codes do not match")
	ErrDenied    = errors.New("pairing denied")
	ErrPeerAbort = errors.New("peer aborted pairing")
	ErrRejected  = errors.New("target did not import the pairing payload")
	ErrState     = errors.New("operation is not valid in the current pairing state")
	ErrTransport = errors.New("pairing relay unavailable")
)

// Transport is supplied by the daemon. Subscribe issues a scoped REQ on the
// invitation's relays. It returns only once at least one is ready (EOSE or
// first EVENT), retaining any first EVENT for delivery to Receive. The source
// listens on all usable invitation relays; the target can choose the first
// ready one. The adapter owns NIP-11, AUTH, CLOSED and reconnect/backoff.
// Callers dispatch Receive and RelayFailed outside adapter calls.
type Transport interface {
	Subscribe(ctx context.Context, relays []string, source bool, filter nostr.Filter, auth SignAuth) (Link, error)
}

// SignAuth signs only NIP-42 challenges for the invitation relays. It can be
// called concurrently by the adapter, and fails once the ceremony is over.
type SignAuth func(relay, challenge string) (nostr.Event, error)

// Link owns the pairing REQs, not the shared relay connections. Publish
// returns nil only on a positive OK; errors should carry the relay OK reason.
// The adapter routes the source's reply where the peer can receive it (e.g.
// fan out to the ready relays). A retry/failover of a target offer, if used,
// must reuse the identical signed event. The adapter must honor cancellation.
// RelayRejection reports a negative OK. Message is the relay's OK text.
type RelayRejection struct{ Message string }

func (e *RelayRejection) Error() string { return "pairing event rejected: " + e.Message }

type Link interface {
	Publish(context.Context, nostr.Event) error
	Close()
}

type State string

const (
	Waiting      State = "waiting"
	Compare      State = "compare"
	Transferring State = "transferring"
	Complete     State = "complete"
	Failed       State = "failed"
	Unknown      State = "unknown"
)

type Status struct {
	State         State
	Code          string
	IgnoredOffers uint64
	Err           error
}

// Clock supplies ceremony time, including cancellation of in-flight I/O.
// AfterFunc must arrange for f to run at or after d; the returned function
// stops the timer. The callback may be invoked from another goroutine.
type Clock interface {
	Now() time.Time
	AfterFunc(d time.Duration, f func()) func()
}

// SystemClock is the production clock. Tests can supply a manual clock.
type SystemClock struct{}

func (SystemClock) Now() time.Time { return time.Now() }
func (SystemClock) AfterFunc(d time.Duration, f func()) func() {
	t := time.AfterFunc(d, f)
	return func() { t.Stop() }
}

// PreparePayload hands ownership of its serialized custom payload buffer to
// the session, which clears it. It runs only after source consent.
type PreparePayload func(context.Context) ([]byte, error)

// ImportPayload receives a borrowed, validated custom payload after both
// transcript verification and local consent. It must not retain the slice.
// Return nil only after committing the import to secure storage.
type ImportPayload func(context.Context, []byte) error

// Session is a serialized event-driven state machine. The caller dispatches
// relay events and user actions, arms one timer at Deadline (rearm after each
// dispatch), calls Expire on that timer and Cancel on shutdown. Deadline is
// zero when terminal. I/O and app callbacks receive a context cancelled at
// the current deadline and must return promptly when it is cancelled. They
// must not call back into the session. No relay connections are owned here.
type Session struct {
	clock                   Clock
	start, deadline         time.Time
	source                  bool
	relays                  []string
	pub, peer               nostr.PubKey
	authMu                  sync.Mutex // protects key against concurrent AUTH and terminal erase
	key                     *secp256k1.PrivateKey
	secret                  [32]byte
	sid, transcript         []byte
	code                    [6]byte
	state                   State
	terminalErr             error
	link                    Link
	seen                    map[nostr.ID]struct{}
	ignored                 uint64
	verified, consent, sent bool
	buffered                *nostr.Event
	importPayload           ImportPayload
}

func StartSource(ctx context.Context, t Transport, clock Clock, relays []string) (*Session, string, error) {
	s, err := newSession(clock, relays, true)
	if err != nil {
		return nil, "", err
	}
	rand.Read(s.secret[:])
	inv := Invitation{PublicKey: s.pub, Secret: s.secret, Relays: s.relays}
	defer inv.Clear()
	uri, err := inv.URI()
	if err == nil {
		err = s.subscribe(ctx, t)
	}
	if err != nil {
		s.finish(Failed, err)
		return nil, "", err
	}
	// Nothing was exposed during subscription startup. Start the source's
	// ceremony clock when handing the URI to the caller for display.
	s.start = s.clock.Now()
	s.advance(Waiting)
	return s, uri, nil
}

func StartTarget(ctx context.Context, t Transport, clock Clock, uri string, importer ImportPayload) (*Session, error) {
	if importer == nil {
		return nil, ErrPayload
	}
	inv, err := ParseURI(uri)
	if err != nil {
		return nil, err
	}
	defer inv.Clear()
	s, err := newSession(clock, inv.Relays, false)
	if err != nil {
		return nil, err
	}
	s.secret, s.peer, s.importPayload = inv.Secret, inv.PublicKey, importer
	if err = s.subscribe(ctx, t); err != nil {
		s.finish(Failed, err)
		return nil, err
	}
	if err = s.bind(); err != nil {
		s.finish(Failed, err)
		return nil, err
	}
	offer := append(make([]byte, 0, 128), `{"type":"offer","version":1,"session_id":"`...)
	offer = appendHex(offer, s.sid)
	defer clear(offer)
	if err = s.expiryOr(ctx, s.send(ctx, offer)); err != nil {
		if !s.deadline.IsZero() {
			s.finish(Failed, err)
		}
		return nil, err
	}
	s.advance(Compare)
	return s, nil
}

func newSession(clock Clock, relays []string, source bool) (*Session, error) {
	key, err := secp256k1.GeneratePrivateKey()
	if err != nil {
		return nil, err
	}
	start := clock.Now()
	return &Session{clock: clock, start: start, deadline: start.Add(StepLimit), source: source, relays: slices.Clone(relays), key: key, pub: nostr.PubKey(schnorr.SerializePubKey(key.PubKey())), state: Waiting, seen: make(map[nostr.ID]struct{})}, nil
}

func (s *Session) subscribe(ctx context.Context, t Transport) error {
	f := nostr.Filter{Kinds: []nostr.Kind{Kind}, Tags: nostr.TagMap{"p": {s.pub.Hex()}}, Since: nostr.Timestamp(s.start.Add(-60 * time.Second).Unix())}
	if !s.source {
		f.Authors = []nostr.PubKey{s.peer}
	}
	s.sid = derive(s.secret[:], nil, "nostr-pair-session-id")
	op, stop := s.operation(ctx)
	defer stop()
	link, err := t.Subscribe(op, slices.Clone(s.relays), s.source, f, s.signAuth)
	if err != nil {
		if expired := s.Expire(ctx); expired != nil {
			return expired
		}
		return errors.Join(ErrTransport, err)
	}
	s.link = link
	return s.Expire(ctx)
}

func (s *Session) signAuth(relay, challenge string) (nostr.Event, error) {
	s.authMu.Lock()
	defer s.authMu.Unlock()
	if s.key == nil || challenge == "" || !slices.ContainsFunc(s.relays, func(invited string) bool { return nostr.NormalizeURL(invited) == nostr.NormalizeURL(relay) }) {
		return nostr.Event{}, ErrState
	}
	e := nostr.Event{Kind: nostr.KindClientAuthentication, Tags: nostr.Tags{{"relay", relay}, {"challenge", challenge}}, CreatedAt: nostr.Timestamp(s.clock.Now().Unix())}
	err := s.sign(&e)
	return e, err
}

func (s *Session) sign(e *nostr.Event) error {
	e.PubKey = s.pub
	e.SetID()
	sig, err := schnorr.Sign(s.key, e.ID[:])
	if err != nil {
		return err
	}
	e.Sig = [64]byte(sig.Serialize())
	return nil
}

func (s *Session) bind() error {
	shared, err := sharedKey(s.key, s.peer)
	if err != nil {
		return err
	}
	defer clear(shared)
	a, b := s.pub, s.peer
	if !s.source {
		a, b = b, a
	}
	s.code, s.transcript = sas(shared, s.secret[:], s.sid, a, b)
	return nil
}

func (s *Session) Status() Status {
	st := Status{State: s.state, IgnoredOffers: s.ignored, Err: s.terminalErr}
	if s.state == Compare {
		st.Code = string(s.code[:])
	}
	return st
}

func (s *Session) Deadline() time.Time { return s.deadline }

func (s *Session) operation(ctx context.Context) (context.Context, func()) {
	op, cancel := context.WithCancel(ctx)
	d := s.deadline.Sub(s.clock.Now())
	if d <= 0 {
		cancel()
		return op, cancel
	}
	stop := s.clock.AfterFunc(d, cancel)
	return op, func() { stop(); cancel() }
}

func (s *Session) advance(state State) {
	s.state = state
	s.deadline = minTime(s.start.Add(SessionLimit), s.clock.Now().Add(StepLimit))
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func (s *Session) finish(state State, err error) {
	s.state, s.terminalErr, s.deadline = state, err, time.Time{}
	s.authMu.Lock()
	if s.key != nil {
		s.key.Zero()
		s.key = nil
	}
	s.authMu.Unlock()
	clear(s.secret[:])
	clear(s.sid)
	clear(s.transcript)
	clear(s.code[:])
	s.sid, s.transcript, s.seen, s.buffered, s.importPayload = nil, nil, nil, nil, nil
	if s.link != nil {
		s.link.Close()
		s.link = nil
	}
}

// Expire handles the clock edge, not a relay completion. After payload send,
// a missing completion is ambiguous and the payload is never retransmitted.
func (s *Session) Expire(ctx context.Context) error {
	if s.deadline.IsZero() || s.clock.Now().Before(s.deadline) {
		return nil
	}
	if s.sent {
		s.finish(Unknown, ErrUnknown)
		return ErrUnknown
	}
	return s.abort(ctx, "timeout", ErrTimeout)
}

func (s *Session) Cancel(ctx context.Context) error {
	if s.deadline.IsZero() {
		return nil
	}
	if s.sent {
		s.finish(Unknown, ErrUnknown)
		return ErrUnknown
	}
	return s.abort(ctx, "user_denied", ErrDenied)
}

// RelayFailed is the terminal loss of all routes (not a single reconnect).
func (s *Session) RelayFailed(err error) {
	if s.deadline.IsZero() {
		return
	}
	if s.sent {
		s.finish(Unknown, ErrUnknown)
		return
	}
	s.finish(Failed, errors.Join(ErrTransport, err))
}

func (s *Session) abort(ctx context.Context, reason string, err error) error {
	if s.link != nil && s.peer != nostr.ZeroPK {
		_ = s.send(ctx, []byte(`{"type":"abort","reason":"`+reason+`"}`))
	}
	s.finish(Failed, err)
	return err
}

func (s *Session) send(ctx context.Context, plain []byte) error {
	shared, err := sharedKey(s.key, s.peer)
	if err != nil {
		return err
	}
	defer clear(shared)
	key, err := hkdfConversation(shared)
	if err != nil {
		return err
	}
	defer clear(key)
	content, err := seal(plain, key)
	if err != nil {
		return err
	}
	// Obscure when the pairing step happened, within the draft's window.
	jitter, err := rand.Int(rand.Reader, big.NewInt(31))
	if err != nil {
		return err
	}
	e := nostr.Event{Kind: Kind, CreatedAt: nostr.Timestamp(s.clock.Now().Unix() - jitter.Int64()), Tags: nostr.Tags{{"p", s.peer.Hex()}}, Content: content}
	if err = s.sign(&e); err != nil {
		return err
	}
	op, stop := s.operation(ctx)
	defer stop()
	err = s.link.Publish(op, e)
	var rejected *RelayRejection
	if jitter.Sign() != 0 && errors.As(err, &rejected) && strings.HasPrefix(rejected.Message, "invalid: event creation date") && s.clock.Now().Before(s.deadline) {
		// The relay explicitly rejected the jittered timestamp. This is not
		// a retry for a lost acknowledgement or a different relay.
		e.CreatedAt = nostr.Timestamp(s.clock.Now().Unix())
		if err = s.sign(&e); err == nil {
			err = s.link.Publish(op, e)
		}
	}
	if err != nil {
		return errors.Join(ErrTransport, err)
	}
	return nil
}

func hkdfConversation(shared []byte) ([]byte, error) {
	return hkdf.Extract(sha256.New, shared, []byte("nip44-v2"))
}

func appendHex(dst, value []byte) []byte {
	// Callers provide only fixed-size protocol fields, not arbitrary JSON.
	return append(hex.AppendEncode(dst, value), '"', '}')
}

func matchesHex(raw, expected []byte) bool {
	b := unquote(raw)
	defer clear(b)
	if !canonicalHex(string(b), len(expected)) {
		return false
	}
	var decoded [32]byte
	defer clear(decoded[:])
	_, err := hex.Decode(decoded[:], b)
	return err == nil && hmac.Equal(decoded[:], expected)
}

func verifySignature(e nostr.Event) bool {
	// The SDK's verifier reduces the signature's s scalar. Reject an
	// out-of-range encoding before passing it to the verifier.
	var scalar secp256k1.ModNScalar
	return !scalar.SetByteSlice(e.Sig[32:]) && e.VerifySignature()
}

func (s *Session) openEvent(e nostr.Event) ([]byte, []byte, error) {
	shared, err := sharedKey(s.key, e.PubKey)
	if err != nil {
		return nil, nil, err
	}
	defer clear(shared)
	key, err := hkdfConversation(shared)
	if err != nil {
		return nil, nil, err
	}
	defer clear(key)
	return open(e.Content, key)
}

// Receive consumes a relay EVENT. Ignored or invalid events neither change
// the state nor extend the timer. A valid later offer only affects the count.
func (s *Session) Receive(ctx context.Context, e nostr.Event) error {
	if s.deadline.IsZero() {
		return nil
	}
	if err := s.Expire(ctx); err != nil {
		return err
	}
	if _, dup := s.seen[e.ID]; dup {
		return nil
	}
	if e.Kind != Kind || e.PubKey == s.pub || e.PubKey == nostr.ZeroPK || (!s.source && e.PubKey != s.peer) ||
		len(e.Content) < minContent || len(e.Content) > maxContent || e.CreatedAt < nostr.Timestamp(s.start.Add(-60*time.Second).Unix()) || e.CreatedAt > nostr.Timestamp(s.clock.Now().Add(60*time.Second).Unix()) ||
		!slices.ContainsFunc(e.Tags, func(t nostr.Tag) bool { return len(t) >= 2 && t[0] == "p" && t[1] == s.pub.Hex() }) || !e.CheckID() || !verifySignature(e) {
		return nil
	}
	frame, plain, err := s.openEvent(e)
	if err != nil {
		return nil
	}
	defer clear(frame)
	// Classify without extracting the payload field before dual consent.
	typ := unquote(fields(plain, "type")["type"])
	kind := string(typ)
	defer clear(typ)
	if kind == "payload" && !s.source && s.verified && !s.consent {
		if s.buffered == nil {
			s.seen[e.ID] = struct{}{}
			s.buffered = &e
		}
		return nil
	}
	if kind == "payload" && (s.source || !s.verified) {
		return nil
	}
	msg := object(plain)
	switch kind {
	case "offer":
		if !s.source || !matchesHex(msg["session_id"], s.sid) {
			return nil
		}
		s.seen[e.ID] = struct{}{}
		if string(msg["version"]) != "1" {
			return ErrVersion
		}
		if s.peer != nostr.ZeroPK {
			s.ignored++
			return nil
		}
		s.peer = e.PubKey
		if err = s.bind(); err != nil {
			return s.abort(ctx, "protocol_error", err)
		}
		s.advance(Compare)
	case "abort":
		if e.PubKey != s.peer {
			return nil
		}
		reason := unquote(msg["reason"])
		defer clear(reason)
		switch string(reason) {
		case "sas_mismatch":
			err = ErrMismatch
		case "user_denied":
			err = ErrDenied
		case "timeout":
			err = ErrTimeout
		default:
			err = ErrPeerAbort
		}
		s.finish(Failed, err)
		return err
	case "sas-confirm":
		if s.source || s.verified {
			return nil
		}
		if !matchesHex(msg["transcript_hash"], s.transcript) {
			return s.abort(ctx, "sas_mismatch", ErrMismatch)
		}
		s.seen[e.ID] = struct{}{}
		s.verified = true
		if s.consent {
			s.advance(Transferring)
		} else {
			s.advance(Compare)
		}
	case "payload":
		if s.source || !s.verified || s.buffered != nil {
			return nil
		}
		s.seen[e.ID] = struct{}{}
		return s.consume(ctx, msg)
	case "complete":
		if !s.source || !s.sent || e.PubKey != s.peer {
			return nil
		}
		switch string(msg["success"]) {
		case "true":
			s.finish(Complete, nil)
		case "false":
			s.finish(Failed, ErrRejected)
			return ErrRejected
		}
	}
	return nil
}

// Confirm records the user's comparison. A source must supply prepare;
// a target passes nil. A mismatch cannot produce or import a payload.
func (s *Session) Confirm(ctx context.Context, matches bool, prepare PreparePayload) error {
	return s.ConfirmTransfer(ctx, matches, prepare, nil)
}

// ConfirmTransfer lets the application durably record a source disclosure
// after key encryption and SAS confirmation, before sending the payload.
func (s *Session) ConfirmTransfer(ctx context.Context, matches bool, prepare PreparePayload, beforeSend func(context.Context) error) error {
	if err := s.Expire(ctx); err != nil {
		return err
	}
	if s.state != Compare || s.consent {
		return ErrState
	}
	if !matches {
		return s.abort(ctx, "sas_mismatch", ErrMismatch)
	}
	s.consent = true
	clear(s.code[:])
	if !s.source {
		s.advance(Transferring)
		if !s.verified || s.buffered == nil {
			return nil
		}
		frame, plain, err := s.openEvent(*s.buffered)
		if err != nil {
			return s.abort(ctx, "protocol_error", err)
		}
		defer clear(frame)
		msg := object(plain)
		s.buffered = nil
		if !stringIs(msg["type"], "payload") {
			return nil
		}
		return s.consume(ctx, msg)
	}
	if prepare == nil {
		return s.abort(ctx, "protocol_error", ErrPayload)
	}
	s.advance(Transferring)
	op, stop := s.operation(ctx)
	raw, err := prepare(op)
	stop()
	defer clear(raw)
	if err = s.expiryOr(ctx, err); err != nil {
		if errors.Is(err, ErrTimeout) {
			return err
		}
		return s.abort(ctx, "protocol_error", ErrPayload)
	}
	if err = ValidatePayload(raw); err != nil {
		return s.abort(ctx, "protocol_error", err)
	}
	if err = s.Expire(ctx); err != nil {
		return err
	}
	confirmation := append(make([]byte, 0, 128), `{"type":"sas-confirm","transcript_hash":"`...)
	confirmation = appendHex(confirmation, s.transcript)
	err = s.send(ctx, confirmation)
	clear(confirmation)
	if err = s.expiryOr(ctx, err); err != nil {
		if !s.deadline.IsZero() {
			s.RelayFailed(err)
		}
		return err
	}
	if beforeSend != nil {
		op, stop := s.operation(ctx)
		err := beforeSend(op)
		stop()
		if err = s.expiryOr(ctx, err); err != nil {
			return s.abort(ctx, "protocol_error", ErrPayload)
		}
	}
	msg := payloadMessage(raw)
	defer clear(msg)
	s.sent = true // a missing OK does not establish that the target never got it
	if err = s.send(ctx, msg); err != nil {
		s.finish(Unknown, ErrUnknown)
		return errors.Join(ErrUnknown, err)
	}
	if err = s.Expire(ctx); err != nil {
		return err
	}
	s.advance(Transferring)
	return nil
}

func (s *Session) expiryOr(ctx context.Context, err error) error {
	if expired := s.Expire(ctx); expired != nil {
		return expired
	}
	return err
}

func (s *Session) consume(ctx context.Context, msg map[string][]byte) error {
	raw := unquote(msg["payload"])
	defer clear(raw)
	success := false
	if stringIs(msg["payload_type"], "custom") && ValidatePayload(raw) == nil {
		if err := s.Expire(ctx); err != nil {
			return err
		}
		op, stop := s.operation(ctx)
		if op.Err() == nil {
			success = s.importPayload(op, raw) == nil
		}
		stop()
	}
	if !success {
		if err := s.Expire(ctx); err != nil {
			return err
		}
	}
	clear(raw)
	ackErr := s.send(ctx, fmt.Appendf(nil, `{"type":"complete","success":%t}`, success))
	if success {
		s.finish(Complete, nil)
		return ackErr
	} // import committed regardless of advisory ack
	s.finish(Failed, ErrRejected)
	return errors.Join(ErrRejected, ackErr)
}
