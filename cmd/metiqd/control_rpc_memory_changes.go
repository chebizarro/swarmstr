package main

import (
	"context"
	"slices"
	"sync"

	"metiq/internal/gateway/protocol"
	"metiq/internal/gateway/sessioncoord"
	gatewayws "metiq/internal/gateway/ws"
	"metiq/internal/memory"
)

func (h controlRPCHandler) admitMemorySubscription(p gatewayws.ControlPrincipal) bool {
	return p.Authenticated && p.Role == "operator" &&
		protocol.OperatorScopeAllows(protocol.MethodScopeOperatorRead, p.Scopes) &&
		h.canReadPrivateMemory(p)
}

func (h controlRPCHandler) canReceiveMemoryCommit(ctx context.Context, p gatewayws.ControlPrincipal, commit memory.GraphCommit, current func(string) bool) bool {
	if !h.admitMemorySubscription(p) {
		return false
	}
	ctx = gatewayws.ContextWithControlPrincipal(ctx, p)
	// The subscription is not scoped to a selected editor agent. Each witness
	// must pass the full gate under a single server-configured agent selection.
	for _, id := range heartbeatRunnerAgentIDs(h.memoryConfig()) {
		if commit.Allows(ctx, h.gatewayMemoryAccess(ctx, p, id), current) {
			return true
		}
	}
	return false
}

type memoryChangeSignal struct {
	commit                        *memory.GraphCommit
	sharing                       *sessioncoord.SharingAdmissionChange
	residentBefore, residentAfter string
	epoch                         uint64
	configChanged                 <-chan struct{}
}

// Producers never call gateway or session/profile admission from the commit
// stack. A one-slot wake channel coalesces wakes, not authorization witnesses.
type memoryChangeFeed struct {
	mu              sync.Mutex
	wake            chan struct{}
	pending         []memoryChangeSignal
	epoch, resident uint64
	session         map[string]uint64
}

func (f *memoryChangeFeed) enqueue(signal memoryChangeSignal) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if signal.commit == nil {
		f.epoch++
		if signal.sharing != nil {
			if f.session == nil {
				f.session = make(map[string]uint64)
			}
			f.session[signal.sharing.SessionKey] = f.epoch
		} else {
			f.resident = f.epoch
		}
	}

	f.pending = append(f.pending, signal)
	select {
	case f.wake <- struct{}{}:
	default:
	}
}

func (f *memoryChangeFeed) drain() []memoryChangeSignal {
	f.mu.Lock()
	defer f.mu.Unlock()
	batch := f.pending
	f.pending = nil
	return batch
}

func (f *memoryChangeFeed) commitPolicyCurrent(signal memoryChangeSignal, admin bool, session string) bool {
	select {
	case <-signal.configChanged:
		return false
	default:
	}
	if admin {
		return true
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.resident <= signal.epoch && f.session[session] <= signal.epoch
}

func (h controlRPCHandler) deliverMemoryChanges(ctx context.Context, rt *gatewayws.Runtime, f *memoryChangeFeed) {
	for _, signal := range f.drain() {
		rt.InvalidateMemory(func(p gatewayws.ControlPrincipal) (bool, bool) {
			admin := slices.Contains(p.Scopes, protocol.MethodScopeOperatorAdmin)
			if signal.commit != nil {
				current := func(session string) bool { return f.commitPolicyCurrent(signal, admin, session) }
				// Do not use a newer grant for a queued commit. Unrelated session
				// transitions do not fence the witness.
				return h.canReceiveMemoryCommit(ctx, p, *signal.commit, current), false
			}
			if admin {
				return false, false
			}
			if signal.sharing != nil {
				return h.admitMemorySubscription(p) && signal.sharing.Affects(sessioncoord.Actor{Subject: p.Subject}), false
			}
			if p.PubKey == "" {
				return false, false
			}
			before, after := p.PubKey == signal.residentBefore, p.PubKey == signal.residentAfter
			return before != after, before && !after
		})
	}
}

func (h controlRPCHandler) runMemoryChangeFeed(ctx context.Context, rt *gatewayws.Runtime, f *memoryChangeFeed) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-f.wake:
			h.deliverMemoryChanges(ctx, rt, f)
		}
	}
}

func (h controlRPCHandler) prepareMemoryCommit(feed *memoryChangeFeed) func(memory.GraphCommit) {
	_, configChanged := h.deps.configState.pairingSnapshot()
	feed.mu.Lock()
	epoch := feed.epoch
	feed.mu.Unlock()
	return func(commit memory.GraphCommit) {
		feed.enqueue(memoryChangeSignal{commit: &commit, configChanged: configChanged, epoch: epoch})
	}
}

func (h controlRPCHandler) bindMemoryChangeFeed(feed *memoryChangeFeed) func() {
	stop := memory.ObserveGraphCommits(h.deps.memoryIndex, func() func(memory.GraphCommit) {
		return h.prepareMemoryCommit(feed)
	})
	h.deps.sessionCoordinator.SetSharingAdmissionHook(func(change sessioncoord.SharingAdmissionChange) {
		feed.enqueue(memoryChangeSignal{sharing: &change})
	})
	h.deps.userProfiles.SetSoleResidentHook(func(before, after string) {
		feed.enqueue(memoryChangeSignal{residentBefore: before, residentAfter: after})
	})
	return func() {
		stop()
		h.deps.sessionCoordinator.SetSharingAdmissionHook(nil)
		h.deps.userProfiles.SetSoleResidentHook(nil)
	}
}

func (h controlRPCHandler) startMemoryChangeConsumer(ctx context.Context, rt *gatewayws.Runtime, feed *memoryChangeFeed) func() {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); h.runMemoryChangeFeed(ctx, rt, feed) }()
	return func() { cancel(); <-done }
}
