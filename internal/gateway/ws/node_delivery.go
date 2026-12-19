package ws

import (
	"context"
	"slices"
)

type nodeRuntimeKey struct{}
type nodeArtifactKey struct{}

func RuntimeFromContext(ctx context.Context) *Runtime {
	rt, _ := ctx.Value(nodeRuntimeKey{}).(*Runtime)
	return rt
}

func NodeArtifactFromContext(ctx context.Context) []byte {
	data, _ := ctx.Value(nodeArtifactKey{}).([]byte)
	return data
}

// NodeInvocationTarget selects one approved ready connection. Multiple
// listeners for the same identity fail closed rather than duplicating work.
func (r *Runtime) NodeInvocationTarget(node, command, credentialID string) string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var target string
	for id, c := range r.clients {
		if c.principal.Role != "node" || c.principal.Method != "device-token" ||
			c.principal.Subject != node || c.principal.DeviceCredentialID != credentialID || !slices.Contains(c.connected.Commands, command) {
			continue
		}
		c.subMu.RLock()
		_, invoke := c.subscriptions[EventNodeInvokeRequest]
		_, cancel := c.subscriptions[EventNodeInvokeCancel]
		c.subMu.RUnlock()
		if invoke && cancel {
			if target != "" {
				return ""
			}
			target = id
		}
	}
	return target
}
