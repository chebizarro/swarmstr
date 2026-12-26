package main

import (
	"context"
	"encoding/json"
	"errors"
	"slices"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/nip49"
	"github.com/btcsuite/btcd/btcutil/bech32"
	"metiq/internal/config"
	"metiq/internal/nostr/nipab"
	"metiq/internal/nostr/nostrhex"
	"metiq/internal/nostr/relaypool"
	nostruntime "metiq/internal/nostr/runtime"
)

// NIP-49 uses log N=16 by default. The untrusted envelope may not select
// an unbounded scrypt allocation (or weaken the password cost).
const memoryCopyLogN = 16

type memoryCopyPayload struct {
	App     string `json:"app"`
	Version int    `json:"version"`
	Data    struct {
		Agent     string   `json:"agent"`
		Owner     string   `json:"owner"`
		Relays    []string `json:"relays"`
		Encrypted string   `json:"ncryptsec"`
	} `json:"data"`
}

func encodeMemoryCopy(ctx context.Context, key memoryNamedKey, relays []string, pass string) ([]byte, error) {
	defer clear(key.Secret[:])
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	encrypted, err := nip49.Encrypt(key.Secret, pass, memoryCopyLogN, nip49.ClientDoesNotTrackThisData)
	if err != nil {
		return nil, nipab.ErrPayload
	}
	frame := memoryCopyPayload{App: nipab.Application, Version: 1}
	frame.Data.Agent, frame.Data.Owner, frame.Data.Relays, frame.Data.Encrypted = key.Agent.Hex(), key.Owner.Hex(), relays, encrypted
	return json.Marshal(frame)
}

func (p *memoryPairing) importCopy(ctx context.Context, raw, pass []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(pass) == 0 || nipab.ValidatePayload(raw) != nil {
		return nipab.ErrPayload
	}
	var frame memoryCopyPayload
	if json.Unmarshal(raw, &frame) != nil || frame.Data.Owner != p.owner.Hex() {
		return nipab.ErrPayload
	}
	_, words, err := bech32.DecodeNoLimit(frame.Data.Encrypted)
	if err != nil {
		return nipab.ErrPayload
	}
	defer clear(words)
	env, err := bech32.ConvertBits(words, 5, 8, false)
	defer clear(env)
	if err != nil || len(env) != 91 || env[1] < memoryCopyLogN || env[1] > memoryCopyLogN+1 || env[42] > 2 {
		return nipab.ErrPayload
	}
	agent, err := nostrhex.PubKey(frame.Data.Agent)
	if err != nil {
		return nipab.ErrPayload
	}
	cfg, err := config.MemoryGraphSyncFromConfig(p.state.Get())
	if err != nil {
		return errMemoryPairUnavailable
	}
	if err := p.checkSpace(ctx, cfg, agent); err != nil {
		return err
	}
	plain, err := nip49.DecryptToBytes(frame.Data.Encrypted, string(pass))
	defer clear(plain)
	if err != nil || len(plain) != 32 {
		return nipab.ErrPayload
	}
	var secret nostr.SecretKey
	copy(secret[:], plain)
	defer clear(secret[:])
	if secret == (nostr.SecretKey{}) || secret.Public() != agent {
		return nipab.ErrPayload
	}
	return p.install(ctx, memoryNamedKey{Secret: secret, Agent: agent, Owner: p.owner, MemoryRelays: frame.Data.Relays}, frame.Data.Relays)
}

// Collect one signed replaceable NIP-65 head through EOSE on configured
// discovery routes. No decrypted signer RPC content or ceremony relays are
// used to discover memory replication endpoints.
func discoverMemoryAgentRelays(ctx context.Context, agent nostr.PubKey, urls []string) ([]string, error) {
	health, err := (config.MemoryGraphSyncConfig{}).Resolve(urls)
	if err != nil || len(health.Relays) == 0 {
		return nil, errMemoryPairRelays
	}
	pool := relaypool.NewPool()
	defer pool.Close("memory agent relay discovery complete")
	filter := nostr.Filter{Kinds: []nostr.Kind{nostr.KindRelayListMetadata}, Authors: []nostr.PubKey{agent}, Limit: 1}
	events, closed := pool.FetchManyNotifyClosed(ctx, health.Relays, filter, nostr.SubscriptionOptions{Label: "memory-agent-relays"})
	var best *nostr.Event
	var rejected []error
	for events != nil || closed != nil {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case r, ok := <-closed:
			if !ok {
				closed = nil
				continue
			}
			if !r.HandledAuth && r.Err != nil {
				rejected = append(rejected, r.Err)
			}
		case r, ok := <-events:
			if !ok {
				events = nil
				continue
			}
			e := r.Event
			if e.PubKey != agent || e.Kind != nostr.KindRelayListMetadata || !e.CheckID() || !e.VerifySignature() || e.CreatedAt > nostr.Now()+60 {
				continue
			}
			if best == nil || best.CreatedAt < e.CreatedAt || (best.CreatedAt == e.CreatedAt && slices.Compare(e.ID[:], best.ID[:]) < 0) {
				best = &e
			}
		}
	}
	if best == nil {
		return nil, errors.Join(errMemoryPairRelays, errors.Join(rejected...))
	}
	list := nostruntime.DecodeNIP65Event(*best)
	if list == nil {
		return nil, errMemoryPairRelays
	}
	health, err = (config.MemoryGraphSyncConfig{}).Resolve(list.WriteRelays())
	if err != nil || len(health.Relays) == 0 {
		return nil, errMemoryPairRelays
	}
	return health.Relays, nil
}
