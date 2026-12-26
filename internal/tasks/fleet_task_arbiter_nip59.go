package tasks

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	nostr "fiatjaf.com/nostr"
	"fiatjaf.com/nostr/nip59"
	cascadia "git.sharegap.net/cascadia/cascadia-go"

	"metiq/internal/contextvm"
	"metiq/internal/nostr/nostrhex"
	relaypublish "metiq/internal/nostr/publish"
)

const (
	fleetArbiterIntentSchema = "cascadia.task.v1"
	fleetArbiterBackdate     = 49 * time.Hour
)

type fleetArbiterResponse struct {
	Version string                  `json:"jsonrpc"`
	ID      string                  `json:"id"`
	Result  fleetArbiterResult      `json:"result"`
	Error   *contextvm.JSONRPCError `json:"error"`
}

func makeArbiterIntent(now time.Time, sender, recipient nostr.PubKey, id, method string, params map[string]any) (nostr.Event, error) {
	content, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
	if err != nil {
		return nostr.Event{}, err
	}
	domain, op, _ := strings.Cut(method, "/")
	rumor := nostr.Event{
		Kind: cascadia.CAS_INTENT, CreatedAt: nostr.Timestamp(now.Unix()), PubKey: sender, Content: string(content),
		Tags: nostr.Tags{{"p", recipient.Hex()}, {"method", method}, {"domain", domain}, {"op", op}, {"schema", fleetArbiterIntentSchema}},
	}
	rumor.ID = rumor.GetID()
	return rumor, nil
}

func wrapArbiterRumor(ctx context.Context, keyer nostr.Keyer, recipient nostr.PubKey, rumor nostr.Event) (nostr.Event, error) {
	return nip59.GiftWrap(rumor, recipient,
		func(plaintext string) (string, error) { return keyer.Encrypt(ctx, plaintext, recipient) },
		func(seal *nostr.Event) error { return keyer.SignEvent(ctx, seal) }, nil)
}

func decodeArbiterReply(ctx context.Context, keyer nostr.Keyer, wrap nostr.Event, local, arbiter nostr.PubKey, requestID nostr.ID, id string, now time.Time) (fleetArbiterResponse, error) {
	var response fleetArbiterResponse
	validTime := func(at nostr.Timestamp) bool {
		return int64(at) >= now.Add(-fleetArbiterBackdate).Unix() && int64(at) <= now.Add(5*time.Minute).Unix()
	}
	if (wrap.Kind != nostr.KindGiftWrap && wrap.Kind != cascadia.NIP59_EPHEMERAL_GIFT_WRAP) ||
		!wrap.Tags.ContainsAny("p", []string{local.Hex()}) || !validTime(wrap.CreatedAt) || !wrap.CheckID() || !wrap.VerifySignature() {
		return response, fmt.Errorf("invalid arbiter gift wrap")
	}
	// Validate the original seal and rumor. Generic GiftUnwrap canonicalizes
	// the rumor author and ID, which would hide a disagreement with the seal.
	var seal, rumor nostr.Event
	plaintext, err := keyer.Decrypt(ctx, wrap.Content, wrap.PubKey)
	if err != nil || json.Unmarshal([]byte(plaintext), &seal) != nil || seal.Kind != nostr.KindSeal ||
		seal.PubKey != arbiter || len(seal.Tags) != 0 || !validTime(seal.CreatedAt) || !seal.CheckID() || !seal.VerifySignature() {
		return response, fmt.Errorf("invalid arbiter seal")
	}
	plaintext, err = keyer.Decrypt(ctx, seal.Content, seal.PubKey)
	if err != nil || json.Unmarshal([]byte(plaintext), &rumor) != nil || rumor.Kind != cascadia.CAS_INTENT ||
		rumor.PubKey != seal.PubKey || rumor.Sig != [64]byte{} || !validTime(rumor.CreatedAt) || !rumor.CheckID() {
		return response, fmt.Errorf("invalid arbiter reply rumor")
	}
	if !rumor.Tags.ContainsAny("e", []string{requestID.Hex()}) &&
		!rumor.Tags.ContainsAny("correlation", []string{id}) && !rumor.Tags.ContainsAny("request", []string{id}) {
		return response, fmt.Errorf("uncorrelated arbiter reply")
	}
	if err := json.Unmarshal([]byte(rumor.Content), &response); err != nil || response.Version != "2.0" || response.ID != id {
		return fleetArbiterResponse{}, fmt.Errorf("invalid arbiter JSON-RPC reply")
	}
	return response, nil
}

func (b *FleetTaskBridge) exchangeArbiterGiftWrap(ctx context.Context, id, method string, params map[string]any) (fleetArbiterResponse, error) {
	var zero fleetArbiterResponse
	arbiter, err := nostrhex.PubKey(b.arbiter)
	if err != nil {
		return zero, err
	}
	local, err := b.keyer.GetPublicKey(ctx)
	if err != nil {
		return zero, err
	}
	intent, err := makeArbiterIntent(b.now(), local, arbiter, id, method, params)
	if err != nil {
		return zero, err
	}
	wrap, err := wrapArbiterRumor(ctx, b.keyer, arbiter, intent)
	if err != nil {
		return zero, err
	}

	// Wait for the reply subscription to reach EOSE before publishing: an
	// ephemeral reply cannot be recovered if it arrives before the REQ.
	subCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	relays := make([]string, 0, len(b.writeRelays))
	for _, url := range b.writeRelays {
		relays = append(relays, nostr.NormalizeURL(url))
	}
	relays = normalizeLifecycleRelays(relays)
	events, closed, ready := b.pool.SubscribeManyNotifyEOSEAndClosed(subCtx, relays, nostr.Filter{
		Kinds: []nostr.Kind{nostr.KindGiftWrap, cascadia.NIP59_EPHEMERAL_GIFT_WRAP},
		Tags:  nostr.TagMap{"p": {local.Hex()}}, Since: nostr.Timestamp(b.now().Add(-fleetArbiterBackdate).Unix()),
		LimitZero: true,
	}, nostr.SubscriptionOptions{})
	failed := make(map[string]bool)
	for {
		select {
		case <-ctx.Done():
			return zero, ctx.Err()
		case <-ready:
			active := make([]string, 0, len(relays))
			for _, relay := range relays {
				if !failed[relay] {
					active = append(active, relay)
				}
			}
			if _, err := relaypublish.PublishToAny(ctx, b.pool, active, wrap); err != nil {
				return zero, err
			}
			ready = nil
		case rc, ok := <-closed:
			if !ok {
				closed = nil
				continue
			}
			if !rc.HandledAuth {
				failed[rc.Relay.URL] = true
				if len(failed) == len(relays) {
					return zero, fmt.Errorf("arbiter reply subscription closed: %s", rc.Reason)
				}
			}
		case event, ok := <-events:
			if !ok {
				return zero, fmt.Errorf("arbiter reply subscription ended")
			}
			if ready != nil {
				continue
			} // No reply can precede publication.
			response, err := decodeArbiterReply(ctx, b.keyer, event.Event, local, arbiter, intent.ID, id, b.now())
			if err == nil {
				return response, nil
			}
		}
	}
}
