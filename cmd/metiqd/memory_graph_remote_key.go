package main

import (
	"context"
	"errors"
	"sync/atomic"

	"fiatjaf.com/nostr"
	"metiq/internal/memory"
	"metiq/internal/nostr/nip46"
	"metiq/internal/nostr/nipae"
)

// This adapter holds only the existing daemon's NIP-46 session. No agent
// key or agent-owner conversation key is available through the interface.
type remoteMemoryKey struct {
	client          *nip46.Client
	recovery        *nip46.RequestRecovery
	canDerive       atomic.Bool
	unsupported     atomic.Bool
	refused         atomic.Bool
	outboundRefused atomic.Bool
}

func (k *remoteMemoryKey) Sign(ctx context.Context, event *nostr.Event) error {
	return k.keyError(k.client.SignEvent(k.recovery.Context(ctx), event), true)
}

func (k *remoteMemoryKey) Encrypt(ctx context.Context, peer nostr.PubKey, plain string) (string, error) {
	result, err := k.client.Encrypt(k.recovery.Context(ctx), plain, peer)
	return result, k.keyError(err, true)
}

func (k *remoteMemoryKey) Decrypt(ctx context.Context, peer nostr.PubKey, cipher string) (string, error) {
	result, err := k.client.Decrypt(k.recovery.Context(ctx), cipher, peer)
	return result, k.keyError(err, false)
}

func (k *remoteMemoryKey) Derive(ctx context.Context, peer nostr.PubKey, slug string) (string, error) {
	result, err := k.client.DeriveMemoryAddress(k.recovery.Context(ctx), peer, slug)
	if err == nil {
		k.canDerive.Store(true)
		k.unsupported.Store(false)
	} else if errors.Is(err, nipae.ErrDerivationUnavailable) {
		k.canDerive.Store(false)
		k.unsupported.Store(true)
	} else {
		k.canDerive.Store(false)
	}
	return result, k.keyError(err, false)
}

func (k *remoteMemoryKey) canPublish() bool { return k.canDerive.Load() && !k.outboundRefused.Load() }

func (k *remoteMemoryKey) keyError(err error, outbound bool) error {
	var refusal *nip46.RPCError
	if errors.As(err, &refusal) {
		if outbound {
			k.outboundRefused.Store(true)
		} else {
			k.refused.Store(true)
		}
		return memory.ErrSyncKeyUnavailable
	}
	if err == nil {
		k.refused.Store(false)
	}
	return err
}
