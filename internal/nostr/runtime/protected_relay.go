package runtime

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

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
// The public pool remains useful for ordinary traffic, but its pinned decoder
// drops extended CLOSED and its signing hook cannot observe positive AUTH OK.
type ProtectedRelay struct{ conn *websocket.Conn }

// DialProtectedRelay returns the positive AUTH-ready signal: a connection
// that received OK true for its own signed challenge. There is no unauthenticated
// fallback, including on relays that never issue a challenge. The caller owns
// the connection and should bound dial/AUTH with a context deadline.
func DialProtectedRelay(ctx context.Context, relay string, signer nostr.Keyer) (*ProtectedRelay, error) {
	relay = normalizeRuntimeRelayURL(relay)
	if relay == "" || signer == nil {
		return nil, fmt.Errorf("protected relay requires URL and signer")
	}
	// Do not follow a redirect across origins: relay selection and the AUTH tag
	// must describe the actual endpoint receiving the application frames.
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	conn, _, err := websocket.Dial(ctx, relay, &websocket.DialOptions{HTTPClient: client})
	if err != nil {
		return nil, err
	}
	conn.SetReadLimit(256 << 10)
	r := &ProtectedRelay{conn: conn}
	if err := r.authenticate(ctx, relay, signer); err != nil {
		r.Close()
		return nil, err
	}
	return r, nil
}

func (r *ProtectedRelay) Close() { _ = r.conn.CloseNow() }

func (r *ProtectedRelay) authenticate(ctx context.Context, relay string, signer nostr.Keyer) error {
	var pending *nostr.ID
	for {
		label, fields, err := r.read(ctx)
		if err != nil {
			return err
		}
		switch label {
		case "AUTH":
			var challenge string
			if len(fields) != 2 || json.Unmarshal(fields[1], &challenge) != nil || challenge == "" {
				return fmt.Errorf("invalid AUTH challenge")
			}
			evt := nostr.Event{Kind: nostr.KindClientAuthentication, CreatedAt: nostr.Now(), Tags: nostr.Tags{{"relay", relay}, {"challenge", challenge}}}
			if err := signer.SignEvent(ctx, &evt); err != nil {
				return fmt.Errorf("sign AUTH: %w", err)
			}
			if err := wsjson.Write(ctx, r.conn, nostr.AuthEnvelope{Event: evt}); err != nil {
				return err
			}
			pending = &evt.ID
		case "OK":
			if pending == nil {
				continue
			}
			ack, err := readProtectedOK(fields)
			if err != nil {
				return err
			}
			if ack.EventID != *pending {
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
	const id = "protected"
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
		case "EOSE":
			if !eose && !receive(nil) {
				return finish()
			}
			eose = true
		case "EVENT":
			var evt nostr.Event
			if len(fields) != 3 || json.Unmarshal(fields[2], &evt) != nil || !evt.CheckID() || !evt.VerifySignature() || !filter.Matches(evt) {
				continue
			}
			if !receive(&evt) {
				return finish()
			}
		}
	}
}

func (r *ProtectedRelay) read(ctx context.Context) (string, []json.RawMessage, error) {
	var fields []json.RawMessage
	if err := wsjson.Read(ctx, r.conn, &fields); err != nil {
		return "", nil, err
	}
	var label string
	if len(fields) == 0 || json.Unmarshal(fields[0], &label) != nil {
		return "", nil, fmt.Errorf("invalid relay frame")
	}
	return label, fields, nil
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
	ack.EventID, err = nostr.IDFromHex(id)
	ack.OK, ack.Reason = *accepted, *reason
	return ack, err
}
