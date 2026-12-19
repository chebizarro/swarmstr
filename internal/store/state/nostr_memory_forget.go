package state

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"fiatjaf.com/nostr"

	"metiq/internal/nostr/events"
)

// SessionMemoryAddresses takes an EOSE-complete inventory from each state
// relay. Ordinary repository reads deliberately tolerate relay outages;
// destructive operations must not mistake an outage for an empty inventory.
func (s *NostrStore) SessionMemoryAddresses(ctx context.Context, sessions []string, at int64) ([]string, error) {
	tags := make([]string, 0, len(sessions))
	for _, session := range sessions {
		if session != "" {
			tags = append(tags, protectedTagValue(session))
		}
	}
	filter := nostr.Filter{Kinds: []nostr.Kind{toNostrKind(events.KindAppData)}, Authors: []nostr.PubKey{s.pub}, Tags: nostr.TagMap{"session": tags}}
	addresses := map[string]struct{}{}
	for _, relay := range s.relays {
		if err := s.scanMemoryAddresses(ctx, relay, filter, addresses, at); err != nil {
			return nil, err
		}
	}
	out := make([]string, 0, len(addresses))
	for addr := range addresses {
		out = append(out, addr)
	}
	slices.Sort(out)
	return out, nil
}

func (s *NostrStore) scanMemoryAddresses(ctx context.Context, relay string, filter nostr.Filter, addresses map[string]struct{}, at int64) error {
	sub := s.pool.SubscribeRelay(ctx, relay, filter)
	defer sub.Unsub()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case reason := <-sub.ClosedReason:
			return fmt.Errorf("state relay %s closed memory inventory: %s", relay, reason)
		case evt, ok := <-sub.Events:
			if !ok {
				return fmt.Errorf("state relay %s ended memory inventory before EOSE", relay)
			}
			if !filter.Matches(evt) || !evt.CheckID() || !evt.VerifySignature() {
				continue
			}
			d := ""
			for _, tag := range evt.Tags {
				if len(tag) >= 2 && tag[0] == "d" {
					d = tag[1]
					break
				}
			}
			if !isSessionMemoryProjection(d) {
				continue
			}
			if int64(evt.CreatedAt) > at {
				return errors.New("projection is newer than deletion cutoff")
			}
			if len(addresses) >= 10000 {
				if _, exists := addresses[d]; !exists {
					return errors.New("session memory Nostr inventory exceeds 10000 addresses")
				}
			}
			addresses[d] = struct{}{}
		case <-sub.EndOfStoredEvents:
			return nil
		}
	}
}

// DeleteMemoryAddresses issues NIP-09 deletion requests for Metiq's own
// addressable projections. Stable timestamp and tags give each retry the
// same event ID. Every configured state relay must accept the request.
func (s *NostrStore) DeleteMemoryAddresses(ctx context.Context, addresses []string, at int64) error {
	urls := map[string]struct{}{}
	for _, relay := range s.relays {
		urls[nostr.NormalizeURL(relay)] = struct{}{}
	}
	for _, d := range addresses {
		if !isSessionMemoryProjection(d) {
			return errors.New("invalid memory projection address")
		}
		kind := fmt.Sprint(events.KindAppData)
		evt := nostr.Event{Kind: nostr.KindDeletion, CreatedAt: nostr.Timestamp(at), Tags: nostr.Tags{
			{"a", fmt.Sprintf("%s:%s:%s", kind, s.pub.Hex(), d)}, {"k", kind},
		}}
		if err := s.keyer.SignEvent(ctx, &evt); err != nil {
			return err
		}
		count := 0
		var publishErr error
		for ack := range s.pool.PublishMany(ctx, s.relays, evt) {
			if ack.Error != nil {
				publishErr = errors.Join(publishErr, fmt.Errorf("state relay %s: %w", ack.RelayURL, ack.Error))
				continue
			}
			count++
		}
		if publishErr != nil {
			return publishErr
		}
		if count != len(urls) || count == 0 {
			return errors.New("missing Nostr deletion acknowledgement")
		}
	}
	return ctx.Err()
}

func isSessionMemoryProjection(d string) bool {
	return strings.HasPrefix(d, "metiq:mem:") || strings.HasPrefix(d, "metiq:tx:") || strings.HasPrefix(d, "metiq:txref:") || strings.HasPrefix(d, "metiq:txsnap:")
}
