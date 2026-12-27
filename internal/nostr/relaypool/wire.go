package relaypool

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"metiq/internal/nostr/nostrhex"

	nostr "fiatjaf.com/nostr"
	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

// RelayClosedError preserves both legacy and extended NIP-01 CLOSED reasons.
type RelayClosedError struct {
	Subscription string
	Reason       string
	Prefix       string
	Parameter    json.RawMessage
}

func (e *RelayClosedError) Error() string {
	return fmt.Sprintf("relay CLOSED %q: %s", e.Subscription, e.Reason)
}

// ProtectedRelay is one authenticated connection. It supports one outstanding
// operation at a time; neither AUTH nor an application frame migrates across
// connections. Use a new dial after disconnection.
type ProtectedRelay struct {
	conn      *websocket.Conn
	challenge string
}

// DialProtectedRelay returns the positive AUTH-ready signal: a connection
// that received OK true for its own signed challenge. There is no unauthenticated
// fallback, including on relays that never issue a challenge. The caller owns
// the connection and should bound dial/AUTH with a context deadline.
func DialProtectedRelay(ctx context.Context, relay string, signer nostr.Keyer) (*ProtectedRelay, error) {
	relay = nostr.NormalizeURL(relay)
	if relay == "" || signer == nil {
		return nil, fmt.Errorf("protected relay requires URL and signer")
	}
	r, err := dial(ctx, relay)
	if err != nil {
		return nil, err
	}
	if err := r.authenticate(ctx, relay, signer.SignEvent); err != nil {
		r.Close()
		return nil, err
	}
	return r, nil
}

func dial(ctx context.Context, relay string) (*ProtectedRelay, error) {
	// Do not follow a redirect across origins: relay selection and the AUTH tag
	// must describe the actual endpoint receiving the application frames.
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	conn, _, err := websocket.Dial(ctx, relay, &websocket.DialOptions{HTTPClient: client})
	if err != nil {
		return nil, err
	}
	conn.SetReadLimit(256 << 10)
	return &ProtectedRelay{conn: conn}, nil
}

func (r *ProtectedRelay) Close() { _ = r.conn.CloseNow() }

func (r *ProtectedRelay) authenticate(ctx context.Context, relay string, sign func(context.Context, *nostr.Event) error) error {
	for r.challenge == "" {
		if _, _, err := r.read(ctx); err != nil {
			return err
		}
	}
	for {
		challenge := r.challenge
		evt := nostr.Event{Kind: nostr.KindClientAuthentication, CreatedAt: nostr.Now(), Tags: nostr.Tags{{"relay", relay}, {"challenge", challenge}}}
		if err := sign(ctx, &evt); err != nil {
			return fmt.Errorf("sign AUTH: %w", err)
		}
		if err := wsjson.Write(ctx, r.conn, nostr.AuthEnvelope{Event: evt}); err != nil {
			return err
		}
		for {
			label, fields, err := r.read(ctx)
			if err != nil {
				return err
			}
			if r.challenge != challenge {
				break
			}
			if label != "OK" {
				continue
			}
			ack, err := readProtectedOK(fields)
			if err != nil {
				return err
			}
			if ack.EventID != evt.ID {
				continue
			}
			if !ack.OK {
				return fmt.Errorf("relay AUTH rejected: %s", ack.Reason)
			}
			return nil
		}
	}
}

// Publish waits for the EVENT's own OK, independent of the earlier AUTH OK.
// The accepted flag and relay text are preserved, including on rejection.
func (r *ProtectedRelay) Publish(ctx context.Context, evt nostr.Event) (nostr.OKEnvelope, error) {
	if err := wsjson.Write(ctx, r.conn, nostr.EventEnvelope{Event: evt}); err != nil {
		return nostr.OKEnvelope{}, err
	}
	for {
		label, fields, err := r.read(ctx)
		if err != nil {
			return nostr.OKEnvelope{}, err
		}
		if label != "OK" {
			continue
		}
		ack, err := readProtectedOK(fields)
		if err != nil {
			return nostr.OKEnvelope{}, err
		}
		if ack.EventID == evt.ID {
			return ack, nil
		}
	}
}

// Subscribe delivers verified matching events, before and after EOSE. A nil
// event marks EOSE; the callback decides whether a backfill-only query is done.
// A caller-owned relay is single-use after cancellation or a transport error.
func (r *ProtectedRelay) Subscribe(ctx context.Context, filter nostr.Filter, receive func(*nostr.Event) bool) error {
	return r.subscribe(ctx, "protected", filter, receive)
}

func (r *ProtectedRelay) subscribe(ctx context.Context, id string, filter nostr.Filter, receive func(*nostr.Event) bool) error {
	if err := wsjson.Write(ctx, r.conn, nostr.ReqEnvelope{SubscriptionID: id, Filters: []nostr.Filter{filter}}); err != nil {
		return err
	}
	finish := func() error { return wsjson.Write(ctx, r.conn, nostr.CloseEnvelope(id)) }
	var eose bool
	for {
		label, fields, err := r.read(ctx)
		if err != nil {
			return err
		}
		var sub string
		if len(fields) < 2 || json.Unmarshal(fields[1], &sub) != nil || sub != id {
			continue
		}
		switch label {
		case "CLOSED":
			return readClosed(sub, fields)
		case "EOSE":
			if !eose && !receive(nil) {
				return finish()
			}
			eose = true
		case "EVENT":
			if evt := readMatchingEvent(fields, filter); evt != nil && !receive(evt) {
				return finish()
			}
		}
	}
}

func (r *ProtectedRelay) read(ctx context.Context) (string, []json.RawMessage, error) {
	label, fields, err := readFrame(ctx, r.conn)
	if err == nil && label == "AUTH" {
		r.challenge, err = readChallenge(fields)
	}
	return label, fields, err
}

// AuthenticatedRelay refers to exactly one NIP-42-authenticated socket in a
// dedicated pool. Operations share the reader with live REQs and never redial.
type AuthenticatedRelay struct{ c *connection }

func (r *AuthenticatedRelay) URL() string           { return r.c.endpoint.url }
func (r *AuthenticatedRelay) Done() <-chan struct{} { return r.c.done }

// Reconnect retires this generation. The endpoint applies its normal backoff
// before opening and authenticating a replacement.
func (r *AuthenticatedRelay) Reconnect() { r.c.cancel() }

// Publish returns the EVENT's OK, retrying only once after an auth-required OK.
// Other rejections are left to the caller's relay policy.
func (r *AuthenticatedRelay) Publish(ctx context.Context, evt nostr.Event) (nostr.OKEnvelope, error) {
	var admitted <-chan struct{}
	run := func() (nostr.OKEnvelope, error) {
		return r.c.exchangeWithAdmission(ctx, evt.ID, nostr.EventEnvelope{Event: evt}, &admitted)
	}
	ack, err := run()
	if err == nil && !ack.OK && prefix(ack.Reason) == "auth-required" {
		if err := r.c.retryAuth(ctx, admitted); err != nil {
			return ack, err
		}
		return run()
	}
	return ack, err
}

// Fetch reads one REQ on this socket until EOSE or until receive returns false.
// A disconnect or terminal CLOSED is not an EOSE.
func (r *AuthenticatedRelay) Fetch(ctx context.Context, filter nostr.Filter, receive func(nostr.Event) bool) error {
	var seen relayEventWindow
	var admitted <-chan struct{}
	run := func() error {
		return r.c.subscribeFilters(ctx, []nostr.Filter{filter}, func(_ string, generation <-chan struct{}) bool {
			admitted = generation
			return true
		}, func(evt *nostr.Event) bool {
			if evt == nil {
				return false
			}
			return !seen.accept(*evt) || receive(*evt)
		})
	}
	err := run()
	if errors.Is(err, ErrAuthGenerationChanged) {
		return run() // The replacement REQ waits for positive AUTH.
	}
	var closed *RelayClosedError
	if errors.As(err, &closed) && closed.Prefix == "auth-required" {
		if authErr := r.c.retryAuth(ctx, admitted); authErr != nil {
			return errors.Join(err, authErr)
		}
		return run()
	}
	return err
}

// Bound transport deduplication on indefinitely live subscriptions. Consumers
// still deduplicate durably when applying events, including across generations.
type relayEventWindow struct {
	recent, older map[nostr.ID]struct{}
}

func (w *relayEventWindow) accept(evt nostr.Event) bool {
	if evt.CreatedAt < 0 || evt.CreatedAt > nostr.Now()+600 {
		return false
	}
	if _, ok := w.recent[evt.ID]; ok {
		return false
	}
	if _, ok := w.older[evt.ID]; ok {
		return false
	}
	if w.recent == nil || len(w.recent) == subscriptionBuffer {
		w.older, w.recent = w.recent, make(map[nostr.ID]struct{}, subscriptionBuffer)
	}
	w.recent[evt.ID] = struct{}{}
	return true
}

// Negotiate runs one NIP-77 exchange on this socket. step decodes the relay
// envelope and returns the next message, nil for completion, or a typed error.
// The protocol codec lives in nip77; the connection only routes envelopes.
func (r *AuthenticatedRelay) Negotiate(ctx context.Context, id string, filter nostr.Filter, initial []byte, step func(json.RawMessage) ([]byte, error)) (resultErr error) {
	c := r.c
	mailbox := &subMailbox{frames: make(chan subFrame, subscriptionBuffer)}
	c.mu.Lock()
	if c.ctx.Err() != nil {
		c.mu.Unlock()
		return c.disconnectError()
	}
	if _, exists := c.neg[id]; exists {
		c.mu.Unlock()
		return fmt.Errorf("NIP-77 subscription %q already active", id)
	}
	c.neg[id] = mailbox
	c.mu.Unlock()
	closeFrame := [2]string{"NEG-CLOSE", id}
	opened := false
	defer func() {
		c.mu.Lock()
		// Stop routing frames but reserve the ID until cleanup finishes.
		c.neg[id] = nil
		closeSent := mailbox.closeSent
		c.mu.Unlock()
		if closeSent != nil {
			select {
			case <-closeSent:
			case <-c.ctx.Done():
			}
		} else if opened {
			cleanup, cancel := context.WithTimeout(c.ctx, ioWatchdog)
			defer cancel()
			if err := c.write(cleanup, closeFrame); resultErr == nil {
				resultErr = err
			}
		}
		c.mu.Lock()
		delete(c.neg, id)
		c.mu.Unlock()
	}()
	if err := c.writeRequest(ctx, []any{"NEG-OPEN", id, filter, hex.EncodeToString(initial)}, &mailbox.authAdmission); err != nil {
		return err
	}
	opened = true
	for {
		frame, err := c.nextFrame(ctx, mailbox)
		if err != nil {
			return err
		}
		if frame.label == "NEG-ERR" || frame.label == "NEG-CLOSE" {
			opened = false
		}
		raw, err := json.Marshal(frame.fields)
		if err != nil {
			return err
		}
		next, err := step(raw)
		if err != nil {
			return err
		}
		if next == nil {
			return nil
		}
		if err := c.writeRequest(ctx, [3]string{"NEG-MSG", id, hex.EncodeToString(next)}, &mailbox.authAdmission); err != nil {
			return err
		}
	}
}

func readFrame(ctx context.Context, conn *websocket.Conn) (string, []json.RawMessage, error) {
	var fields []json.RawMessage
	if err := wsjson.Read(ctx, conn, &fields); err != nil {
		return "", nil, err
	}
	var label string
	if len(fields) == 0 || json.Unmarshal(fields[0], &label) != nil {
		return "", nil, fmt.Errorf("invalid relay frame")
	}
	return label, fields, nil
}

func readChallenge(fields []json.RawMessage) (string, error) {
	var challenge string
	if len(fields) != 2 || json.Unmarshal(fields[1], &challenge) != nil || challenge == "" {
		return "", fmt.Errorf("invalid AUTH challenge")
	}
	return challenge, nil
}

func readClosed(sub string, fields []json.RawMessage) error {
	if len(fields) < 3 || len(fields) > 4 {
		return fmt.Errorf("invalid CLOSED frame")
	}
	c := &RelayClosedError{Subscription: sub}
	var reason *string
	if err := json.Unmarshal(fields[2], &reason); err != nil || reason == nil {
		return fmt.Errorf("invalid CLOSED reason")
	}
	c.Reason = *reason
	if prefix, _, ok := strings.Cut(c.Reason, ":"); ok {
		c.Prefix = prefix
	}
	if len(fields) == 4 {
		c.Parameter = fields[3]
	}
	return c
}

func readMatchingEvent(fields []json.RawMessage, filters ...nostr.Filter) *nostr.Event {
	var evt nostr.Event
	if len(fields) != 3 || json.Unmarshal(fields[2], &evt) != nil {
		return nil
	}
	for _, filter := range filters {
		if filter.Matches(evt) {
			if evt.CheckID() && evt.VerifySignature() {
				return &evt
			}
			return nil
		}
	}
	return nil
}

func readProtectedOK(fields []json.RawMessage) (nostr.OKEnvelope, error) {
	var ack nostr.OKEnvelope
	var id string
	var accepted *bool
	var reason *string
	if len(fields) < 4 || len(fields) > 5 || json.Unmarshal(fields[1], &id) != nil || json.Unmarshal(fields[2], &accepted) != nil || accepted == nil || json.Unmarshal(fields[3], &reason) != nil || reason == nil {
		return ack, fmt.Errorf("invalid OK frame")
	}
	var err error
	ack.EventID, err = nostrhex.ID(id)
	ack.OK, ack.Reason = *accepted, *reason
	return ack, err
}
