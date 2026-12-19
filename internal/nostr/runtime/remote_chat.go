package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	nostr "fiatjaf.com/nostr"
)

const (
	// Provisional Cascadia registry proposal. Do not advertise these on a
	// production relay until the registry reserves them.
	KindRemoteChatInput       nostr.Kind = 1450
	KindRemoteChatRun         nostr.Kind = 1451
	RemoteChatKindsRegistered            = false
	RemoteChatVersion                    = 1
	RemoteChatTextBytes                  = 4096
	remoteChatMaxJSON                    = 26 << 10
	remoteChatWindow                     = 24 * time.Hour
	remoteChatWrapWindow                 = 72 * time.Hour
	remoteChatFutureSkew                 = 5 * time.Minute
)

type RemoteChatInput struct {
	Version   int    `json:"v"`
	MessageID string `json:"message_id"`
	Session   string `json:"session"`
	Text      string `json:"text"`
}

type RemoteChatRun struct {
	Version   int    `json:"v"`
	MessageID string `json:"message_id"`
	Session   string `json:"session"`
	RunID     string `json:"run_id"`
	Sequence  uint64 `json:"seq"`
	State     string `json:"state"`
	Text      string `json:"text"`
}

func validChatID(s string) bool {
	if len(s) == 0 || len(s) > 128 {
		return false
	}
	for _, c := range s {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("._:-", c)) {
			return false
		}
	}
	return true
}

// Reject duplicate, absent and unexpected fields rather than accepting JSON
// that two implementations could interpret differently.
func decodeRemoteChatJSON(data string, target any, keys ...string) error {
	if len(data) > remoteChatMaxJSON || !utf8.ValidString(data) || !json.Valid([]byte(data)) {
		return fmt.Errorf("invalid chat JSON")
	}
	d := json.NewDecoder(strings.NewReader(data))
	start, _ := d.Token()
	if start != json.Delim('{') {
		return fmt.Errorf("chat JSON must be an object")
	}
	for d.More() {
		name, err := d.Token()
		if err != nil {
			return err
		}
		found := false
		for i, key := range keys {
			if key != "" && name == key {
				keys[i] = ""
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("unknown or duplicate chat field")
		}
		var raw json.RawMessage
		if d.Decode(&raw) != nil || bytes.Equal(raw, []byte("null")) {
			return fmt.Errorf("invalid chat field")
		}
	}
	for _, key := range keys {
		if key != "" {
			return fmt.Errorf("missing chat field %s", key)
		}
	}
	return json.Unmarshal([]byte(data), target)
}

func DecodeRemoteChatInput(data string) (RemoteChatInput, error) {
	var in RemoteChatInput
	if err := decodeRemoteChatJSON(data, &in, "v", "message_id", "session", "text"); err != nil {
		return in, err
	}
	if in.Version != RemoteChatVersion || !validChatID(in.MessageID) || !validChatID(in.Session) || len(in.Text) > RemoteChatTextBytes || strings.TrimSpace(in.Text) == "" {
		return in, fmt.Errorf("invalid chat_input")
	}
	return in, nil
}

func validateRemoteChatRumor(evt nostr.Event) error {
	switch evt.Kind {
	case KindRemoteChatInput:
		_, err := DecodeRemoteChatInput(evt.Content)
		return err
	case KindRemoteChatRun:
		var run RemoteChatRun
		if err := decodeRemoteChatJSON(evt.Content, &run, "v", "message_id", "session", "run_id", "seq", "state", "text"); err != nil {
			return err
		}
		if run.Version != RemoteChatVersion || !validChatID(run.Session) || !validChatID(run.MessageID) || !validChatID(run.RunID) || run.Sequence == 0 || run.Sequence > 1<<53-1 || len(run.Text) > RemoteChatTextBytes {
			return fmt.Errorf("invalid chat_run")
		}
		switch run.State {
		case "status", "delta", "final", "aborted", "error":
			return nil
		}
	}
	return fmt.Errorf("unsupported remote chat rumor")
}

func chatTimestampValid(ts nostr.Timestamp, now time.Time, window time.Duration) bool {
	return int64(ts) >= now.Add(-window).Unix() && int64(ts) <= now.Add(remoteChatFutureSkew).Unix()
}

func singleChatRecipient(tags nostr.Tags, recipient nostr.PubKey) bool {
	return len(tags) == 1 && len(tags[0]) == 2 && tags[0][0] == "p" && tags[0][1] == recipient.Hex()
}

// RemoteChatTransport handles only encrypted chat. Authorization and durable
// turn admission are the caller's responsibility, after authenticating a rumor.
type RemoteChatTransport struct {
	Keyer   nostr.Keyer
	PubKey  nostr.PubKey
	OnError func(error)
}

func (c RemoteChatTransport) receive(ctx context.Context, evt nostr.Event, now time.Time) (nostr.Event, error) {
	if evt.Kind != nostr.KindGiftWrap || !singleChatRecipient(evt.Tags, c.PubKey) || !chatTimestampValid(evt.CreatedAt, now, remoteChatWrapWindow) || !evt.CheckID() || !evt.VerifySignature() {
		return nostr.Event{}, fmt.Errorf("invalid remote chat wrap")
	}
	rumor, err := unwrapApplicationRumor(ctx, c.Keyer, evt, func(ts nostr.Timestamp) bool { return chatTimestampValid(ts, now, remoteChatWrapWindow) })
	if err != nil {
		return rumor, err
	}
	if rumor.Kind != KindRemoteChatInput || !singleChatRecipient(rumor.Tags, c.PubKey) || !chatTimestampValid(rumor.CreatedAt, now, remoteChatWindow) {
		return nostr.Event{}, fmt.Errorf("not a current remote chat input")
	}
	return rumor, validateNIP17RumorKind(rumor)
}

// ServeRelay keeps one scoped REQ open. Only a connection failure or CLOSED
// triggers reconnect; a policy denial ends this relay's listener.
func (c RemoteChatTransport) ServeRelay(ctx context.Context, relay string, onInput func(context.Context, nostr.Event) error) {
	backoff := nip17ReconnectBackoffMin
	for ctx.Err() == nil {
		reachedEOSE, err := c.listen(ctx, relay, onInput)
		if ctx.Err() != nil {
			return
		}
		if err != nil && c.OnError != nil {
			c.OnError(err)
		}
		var closed *RelayClosedError
		if errors.As(err, &closed) && (closed.Prefix == "restricted" || closed.Prefix == "blocked" || closed.Prefix == "invalid") {
			return
		}
		if reachedEOSE {
			backoff = nip17ReconnectBackoffMin
		}
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		backoff = min(backoff*2, nip17ReconnectBackoffMax)
	}
}

func (c RemoteChatTransport) listen(ctx context.Context, relay string, onInput func(context.Context, nostr.Event) error) (bool, error) {
	auth, cancel := context.WithTimeout(ctx, 10*time.Second)
	r, err := DialProtectedRelay(auth, relay, c.Keyer)
	cancel()
	if err != nil {
		return false, err
	}
	defer r.Close()
	now := time.Now()
	since := nostr.Timestamp(now.Add(-remoteChatWrapWindow).Unix())
	filter := nostr.Filter{Kinds: []nostr.Kind{nostr.KindGiftWrap}, Tags: nostr.TagMap{"p": []string{c.PubKey.Hex()}}, Since: since, Limit: 256}
	var eose bool
	err = r.Subscribe(ctx, filter, func(evt *nostr.Event) bool {
		if evt == nil {
			eose = true
			return true
		}
		// This filter also sees unrelated NIP-17 messages. Never forward them to
		// chat admission, and do not disclose their content to logs.
		rumor, err := c.receive(ctx, *evt, time.Now())
		if err == nil {
			if err := onInput(ctx, rumor); err != nil && c.OnError != nil {
				c.OnError(err)
			}
		}
		return ctx.Err() == nil
	})
	return eose, err
}

func (c RemoteChatTransport) WrapRun(ctx context.Context, recipient nostr.PubKey, run RemoteChatRun) (nostr.Event, error) {
	data, err := json.Marshal(run)
	if err != nil {
		return nostr.Event{}, err
	}
	rumor := nostr.Event{PubKey: c.PubKey, Kind: KindRemoteChatRun, CreatedAt: nostr.Now(), Tags: nostr.Tags{{"p", recipient.Hex()}}, Content: string(data)}
	rumor.ID = rumor.GetID()
	if err := validateNIP17RumorKind(rumor); err != nil {
		return nostr.Event{}, err
	}
	return wrapPrivateRumor(ctx, c.Keyer, recipient, rumor, nil)
}

// SelectRemoteChatRelays intersects signed NIP-65 inbox hints with the local
// relay allowlist. Hints cannot cause arbitrary network access or plaintext fallback.
func SelectRemoteChatRelays(ctx context.Context, keyer nostr.Keyer, approved []string, recipient nostr.PubKey) ([]string, error) {
	allowed := make(map[string]bool)
	var best *nostr.Event
	for _, relay := range sanitizeRelayList(approved) {
		u, err := url.Parse(relay)
		if err != nil || u.Scheme != "wss" || u.User != nil || u.Hostname() == "" || u.Fragment != "" {
			continue
		}
		attempt, cancel := context.WithTimeout(ctx, 10*time.Second)
		info, err := RelayInfo(attempt, relay)
		if err != nil || !info.Supports(42) || !info.Supports(59) || !info.Limitation.AuthRequired || info.Limitation.PaymentRequired {
			cancel()
			continue
		}
		allowed[relay] = true
		r, err := DialProtectedRelay(attempt, relay, keyer)
		if err == nil {
			var candidate *nostr.Event
			filter := nostr.Filter{Kinds: []nostr.Kind{10002}, Authors: []nostr.PubKey{recipient}, Limit: 1}
			err = r.Subscribe(attempt, filter, func(evt *nostr.Event) bool {
				if evt == nil {
					return false
				}
				if int64(evt.CreatedAt) <= time.Now().Add(remoteChatFutureSkew).Unix() && laterChatRelayList(evt, candidate) {
					candidate = evt
				}
				return true
			})
			if err == nil && candidate != nil && laterChatRelayList(candidate, best) {
				best = candidate
			}
			r.Close()
		}
		cancel()
	}
	if best == nil {
		return nil, fmt.Errorf("no verified NIP-65 relay list from approved relays")
	}
	var inbox []string
	for _, tag := range best.Tags {
		if len(tag) >= 2 && tag[0] == "r" && (len(tag) == 2 || len(tag) == 3 && tag[2] == "read") {
			inbox = append(inbox, tag[1])
		}
	}
	var result []string
	for _, relay := range sanitizeRelayList(inbox) {
		if allowed[relay] {
			result = append(result, relay)
		}
	}
	if len(result) == 0 {
		return nil, fmt.Errorf("no NIP-11/NIP-65 eligible remote chat relay")
	}
	return result, nil
}

func laterChatRelayList(candidate, best *nostr.Event) bool {
	return best == nil || candidate.CreatedAt > best.CreatedAt || candidate.CreatedAt == best.CreatedAt && candidate.ID.Hex() < best.ID.Hex()
}

func PublishRemoteChatWrap(ctx context.Context, keyer nostr.Keyer, relays []string, wrap nostr.Event) error {
	var failures error
	for _, relay := range relays {
		attempt, cancel := context.WithTimeout(ctx, 10*time.Second)
		r, err := DialProtectedRelay(attempt, relay, keyer)
		if err == nil {
			ack, lookupErr := r.Publish(attempt, wrap)
			r.Close()
			err = lookupErr
			if err == nil && !ack.OK {
				err = fmt.Errorf("EVENT rejected: %s", ack.Reason)
			}
		}
		cancel()
		if err == nil {
			return nil
		}
		failures = errors.Join(failures, fmt.Errorf("%s: %w", relay, err))
	}
	if failures == nil {
		return fmt.Errorf("no remote chat relays")
	}
	return failures
}
