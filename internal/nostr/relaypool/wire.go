package relaypool

import (
	"context"
	"encoding/json"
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

func readMatchingEvent(fields []json.RawMessage, filter nostr.Filter) *nostr.Event {
	var evt nostr.Event
	if len(fields) != 3 || json.Unmarshal(fields[2], &evt) != nil || !evt.CheckID() || !evt.VerifySignature() || !filter.Matches(evt) {
		return nil
	}
	return &evt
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
