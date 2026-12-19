package runtime

import (
	"context"

	nostr "fiatjaf.com/nostr"

	"metiq/internal/nostr/relaypool"
)

// NewPoolNIP42 creates a new Pool with full NIP-42 auth support wired to keyer.
func NewPoolNIP42(keyer nostr.Keyer) *relaypool.Pool {
	pool := relaypool.NewPool()
	if keyer != nil {
		pool.AuthRequiredHandler = func(ctx context.Context, evt *nostr.Event) error {
			return keyer.SignEvent(ctx, evt)
		}
	}
	return pool
}
