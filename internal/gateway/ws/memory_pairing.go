package ws

import (
	"context"

	"metiq/internal/gateway/methods"
)

// MemoryPairingEmitter captures only the initiating WebSocket connection.
// An internal/relay/HTTP request cannot obtain this emitter.
func MemoryPairingEmitter(ctx context.Context) func(methods.MemorySyncPairingEvent) bool {
	r, _ := ctx.Value(nodeRuntimeKey{}).(*Runtime)
	id, ok := ConnectionIDFromContext(ctx)
	if r == nil || !ok {
		return nil
	}
	return func(e methods.MemorySyncPairingEvent) bool {
		return r.EmitToConnection(id, EventMemorySyncPairing, e)
	}
}
