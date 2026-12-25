package ws

import "slices"

// RoleGrant records the effective operator grant for one socket generation.
// A zero grant with allowed=true means role ceilings are disabled.
type RoleGrant struct {
	Role   string
	Scopes []string
}

type OperatorRolePolicy func(credential ControlPrincipal) (grant RoleGrant, allowed bool)

func (r *Runtime) resolveRoleGrant(p ControlPrincipal) (RoleGrant, bool) {
	if r.opts.OperatorRolePolicy == nil || p.Role != "operator" {
		return RoleGrant{}, true
	}
	return r.opts.OperatorRolePolicy(p)
}

func (r *Runtime) rolePolicyCurrent(c *client) bool {
	if c.policyRevoked.Load() {
		return false
	}
	grant, allowed := r.resolveRoleGrant(c.credentialPrincipal)
	if allowed && grant.Role == c.roleGrant.Role && slices.Equal(grant.Scopes, c.roleGrant.Scopes) {
		return true
	}
	if c.policyRevoked.CompareAndSwap(false, true) {
		c.closeEventQueue()
		// Never wait for a peer's close handshake on a config commit. The
		// connection handler's normal teardown runs disconnect hooks.
		_ = c.conn.CloseNow()
	}
	return false
}

// RecheckOperatorRoles retires affected generations even if they're idle.
// Request and event admission independently recheck the current policy.
func (r *Runtime) RecheckOperatorRoles() {
	if r == nil || r.opts.OperatorRolePolicy == nil {
		return
	}
	r.mu.RLock()
	clients := make([]*client, 0, len(r.clients))
	for _, c := range r.clients {
		clients = append(clients, c)
	}
	r.mu.RUnlock()
	for _, c := range clients {
		r.rolePolicyCurrent(c)
	}
}
