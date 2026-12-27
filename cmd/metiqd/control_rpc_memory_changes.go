package main

import (
	"context"
	"slices"
	"sync"
	"time"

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

const memoryCommitMailboxLimit = 64

// The commit mailbox retains only a bounded prefix per drain. Policy signals
// are not commit receipts: they preserve the sharing and revocation fences.
type memoryChangeFeed struct {
	mu              sync.Mutex
	wake            chan struct{}
	pending         []memoryChangeSignal
	commits         int
	overflow        bool // this drain epoch includes dropped receipts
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

	if signal.commit == nil {
		f.pending = append(f.pending, signal)
	} else if f.commits < memoryCommitMailboxLimit && !f.overflow {
		f.commits++
		f.pending = append(f.pending, signal)
	} else {
		f.overflow = true
	}
	f.notifyLocked()
}

func (f *memoryChangeFeed) notifyLocked() {
	select {
	case f.wake <- struct{}{}:
	default:
	}
}

func (f *memoryChangeFeed) drain() ([]memoryChangeSignal, bool, uint64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	batch, overflow, epoch := f.pending, f.overflow, f.epoch
	f.pending, f.commits, f.overflow = nil, 0, false
	return batch, overflow, epoch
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

func (h controlRPCHandler) memoryFingerprint(ctx context.Context, p gatewayws.ControlPrincipal, view memory.GraphChangeView) (memory.GraphChangeFingerprint, error) {
	ctx = gatewayws.ContextWithControlPrincipal(ctx, p)
	var access []memory.MemoryAccess
	if h.admitMemorySubscription(p) {
		for _, id := range heartbeatRunnerAgentIDs(h.memoryConfig()) {
			access = append(access, h.gatewayMemoryAccess(ctx, p, id))
		}
	}
	return view.Fingerprint(ctx, access)
}

func (h controlRPCHandler) memorySubscriptionView(ctx context.Context, p gatewayws.ControlPrincipal) (memory.GraphChangeFingerprint, error) {
	view, err := memory.ReadGraphChangeView(ctx, h.deps.memoryIndex)
	if err != nil {
		return memory.GraphChangeFingerprint{}, err
	}
	return h.memoryFingerprint(ctx, p, view)
}

func (h controlRPCHandler) deliverMemoryChanges(ctx context.Context, rt *gatewayws.Runtime, f *memoryChangeFeed) (retry bool) {
	batch, overflow, epoch := f.drain()
	if len(batch) == 0 && !overflow {
		return false
	}
	_, configChanged := h.deps.configState.pairingSnapshot()
	load := sync.OnceValues(func() (memory.GraphChangeView, error) {
		return memory.ReadGraphChangeView(ctx, h.deps.memoryIndex)
	})
	var policyRaced, unavailable bool
	policyCurrent := func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		select {
		case <-configChanged:
			return false
		default:
			return f.epoch == epoch
		}
	}
	view := func(p gatewayws.ControlPrincipal) (*memory.GraphChangeFingerprint, bool) {
		if !policyCurrent() {
			policyRaced = true
			return nil, false
		}
		snapshot, err := load()
		if err != nil {
			unavailable = true
			return nil, false
		}
		digest, err := h.memoryFingerprint(ctx, p, snapshot)
		unavailable = unavailable || err != nil
		if !policyCurrent() {
			policyRaced = true
			return nil, false
		}
		return &digest, err == nil
	}
	rt.InvalidateMemoryView(func(p gatewayws.ControlPrincipal) (notify, end bool) {
		admin := slices.Contains(p.Scopes, protocol.MethodScopeOperatorAdmin)
		for _, signal := range batch {
			if signal.commit != nil {
				if !notify {
					current := func(session string) bool { return f.commitPolicyCurrent(signal, admin, session) }
					notify = h.canReceiveMemoryCommit(ctx, p, *signal.commit, current)
				}
			} else if !admin && signal.sharing != nil {
				notify = notify || h.admitMemorySubscription(p) && signal.sharing.Affects(sessioncoord.Actor{Subject: p.Subject})
			} else if !admin && p.PubKey != "" {
				before, after := p.PubKey == signal.residentBefore, p.PubKey == signal.residentAfter
				if before && !after {
					return true, true
				}
				notify = notify || before != after
			}
		}
		return notify, false
	}, view, func() bool {
		current := policyCurrent()
		policyRaced = policyRaced || !current
		return current
	}, overflow)
	if policyRaced || unavailable {
		f.mu.Lock()
		f.overflow = true
		if policyRaced {
			f.notifyLocked()
		}
		f.mu.Unlock()
	}
	return unavailable
}

func (h controlRPCHandler) runMemoryChangeFeed(ctx context.Context, rt *gatewayws.Runtime, f *memoryChangeFeed) {
	const minRetry = 100 * time.Millisecond
	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	delay := minRetry
	var retry <-chan time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-f.wake:
		case <-retry:
		}
		if h.deliverMemoryChanges(ctx, rt, f) {
			// Retry failed snapshot I/O even if no new commits arrive. This
			// timer only runs while recovery has failed, not while idle.
			if timer == nil {
				timer = time.NewTimer(delay)
			} else {
				timer.Reset(delay)
			}
			retry = timer.C
			delay *= 2
			if delay > 5*time.Second {
				delay = 5 * time.Second
			}
		} else {
			if timer != nil {
				timer.Stop()
			}
			retry, delay = nil, minRetry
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
