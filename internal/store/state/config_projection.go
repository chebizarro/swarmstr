package state

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"metiq/internal/nostr/events"
)

func (r *DocsRepository) configAddress() Address {
	return Address{Kind: events.KindAppData, PubKey: r.author, DTag: "metiq:config"}
}

// WatchConfigRelays wakes the projection on new socket generations. The pool
// handles connection lifetime, reconnect backoff, and NIP-42 authentication.
func (r *DocsRepository) WatchConfigRelays(ctx context.Context, ready func(string, bool)) {
	s, ok := r.store.(*NostrStore)
	if !ok {
		return
	}
	var wg sync.WaitGroup
	for _, relay := range s.relays {
		wg.Go(func() { s.pool.WatchRelayConnections(ctx, relay, func(connected bool) { ready(relay, connected) }) })
	}
	wg.Wait()
}

// ConfigProjectionHead reads a single scoped backfill through EOSE. CLOSED is
// an error, not evidence that the address is absent on the relay.
func (r *DocsRepository) ConfigProjectionHead(ctx context.Context, relay string) (ConfigDoc, Event, error) {
	s, ok := r.store.(*NostrStore)
	if !ok {
		return ConfigDoc{}, Event{}, fmt.Errorf("config projection transport unavailable")
	}
	evt, err := s.latestReplaceableOn(ctx, r.configAddress(), true, []string{relay})
	if err != nil {
		return ConfigDoc{}, Event{}, err
	}
	var doc ConfigDoc
	err = decodeEnvelopePayload(evt.Content, &doc, r.codec)
	return doc, evt, err
}

// PublishConfigProjection publishes one replaceable event to the eligible
// relays, returning the exact signed ID even when none acknowledges it.
func (r *DocsRepository) PublishConfigProjection(ctx context.Context, doc ConfigDoc, relays []string, after int64, progress func(Event, bool) bool) (evt Event, accepted bool, rejected bool, err error) {
	s, ok := r.store.(*NostrStore)
	if !ok {
		return Event{}, false, false, fmt.Errorf("config projection transport unavailable")
	}
	raw, err := encodeEnvelopePayload("config_doc", doc, r.codec)
	if err != nil {
		return Event{}, false, false, err
	}
	timestamp := max(time.Now().Unix(), after+1)
	// Do not sign a far-future revision based on a spurious relay head or a
	// burst of edits. Leave it pending until another eligible projection wake.
	if timestamp > time.Now().Unix()+60 {
		return Event{}, false, false, fmt.Errorf("config projection timestamp exceeds skew bound")
	}
	signed, err := s.prepareReplaceable(ctx, r.configAddress(), raw, nil, timestamp)
	if err != nil {
		return Event{}, false, false, err
	}
	evt = fromNostrEvent(signed)
	if !progress(evt, false) {
		return evt, false, false, nil
	}
	for result := range s.pool.PublishMany(ctx, relays, signed) {
		if result.Acknowledged && result.Error == nil && !accepted {
			accepted = true
			progress(evt, true)
		}
		if result.Acknowledged && result.Error != nil {
			rejected = true
		}
		if result.Error != nil {
			err = errors.Join(err, result.Error)
		}
	}
	return evt, accepted, rejected, err
}
