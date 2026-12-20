package runtime

import (
	"context"
	nostr "fiatjaf.com/nostr"

	"metiq/internal/nostr/relaypool"
)

type RelayClosedError = relaypool.RelayClosedError
type ProtectedRelay = relaypool.ProtectedRelay

func DialProtectedRelay(ctx context.Context, relay string, signer nostr.Keyer) (*ProtectedRelay, error) {
	return relaypool.DialProtectedRelay(ctx, normalizeRuntimeRelayURL(relay), signer)
}
