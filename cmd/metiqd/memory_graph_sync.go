package main

import (
	"context"
	"errors"
	"log"
	"sync"
	"time"

	"fiatjaf.com/nostr"
	"metiq/internal/gateway/methods"
	"metiq/internal/memory"
	"metiq/internal/nostr/nipae"
	"metiq/internal/nostr/relaypool"
	nostruntime "metiq/internal/nostr/runtime"
	"metiq/internal/store/state"
)

type memorySyncWorker struct {
	codec           *memory.MemorySyncCodec
	remote          *remoteMemoryKey
	signerWake      chan struct{}
	profile         state.AgentConfig
	profileDirty    bool
	store           memory.SyncReplicaStore
	pool            *relaypool.Pool
	cancel          context.CancelFunc
	workers         sync.WaitGroup
	mu              sync.Mutex
	status          methods.MemorySyncStatus
	relays          map[string]*memorySyncRelay
	deadlines       map[string]time.Time
	presence        map[string]*syncHistory
	deadlineChanged chan struct{}
}

type memorySyncRelay struct {
	worker        *memorySyncWorker
	url           string
	index         int
	wake          chan struct{}
	retry         chan struct{}
	done          chan struct{}
	statusChanged chan struct{}
	due           chan struct{}
}

func startMemorySync(ctx context.Context, codec *memory.MemorySyncCodec, store memory.SyncReplicaStore, urls []string, reason string) (*memorySyncWorker, error) {
	pool, err := relaypool.NewAuthenticatedPool(codec.Keys.Sign)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	w := &memorySyncWorker{codec: codec, store: store, pool: pool, cancel: cancel, relays: make(map[string]*memorySyncRelay), deadlines: make(map[string]time.Time), presence: make(map[string]*syncHistory), deadlineChanged: make(chan struct{}, 1), status: methods.MemorySyncStatus{
		Enabled: true, KeyHolder: "local", CanDerive: true, Agent: codec.Space.Agent.Hex(), Owner: codec.Space.Owner.Hex(), Reason: reason, Relays: make([]methods.MemorySyncRelayStatus, 0, len(urls)),
	}}
	for _, url := range urls {
		if w.relays[url] != nil {
			continue
		}
		r := &memorySyncRelay{worker: w, url: url, index: len(w.status.Relays), wake: make(chan struct{}, 1), retry: make(chan struct{}, 1), done: make(chan struct{}), statusChanged: make(chan struct{}, 1), due: make(chan struct{}, 1)}
		w.status.Relays = append(w.status.Relays, methods.MemorySyncRelayStatus{URL: url})
		w.relays[url] = r
	}
	if remote, ok := codec.Keys.(*remoteMemoryKey); ok {
		w.remote, w.signerWake = remote, make(chan struct{}, 1)
		w.status.KeyHolder, w.status.CanDerive = "remote", false
		w.workers.Go(func() { w.runSigner(ctx) })
	}
	w.workers.Go(func() { w.runRetryClock(ctx) })
	for _, r := range w.relays {
		w.workers.Go(func() { r.run(ctx) })
	}
	return w, nil
}

func (w *memorySyncWorker) close() {
	w.cancel()
	w.workers.Wait()
	w.pool.Close("memory sync shutdown")
}

func syncWake(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}
func (w *memorySyncWorker) committed() {
	for _, r := range w.relays {
		syncWake(r.wake)
	}
}

func (w *memorySyncWorker) snapshot(ctx context.Context) (methods.MemorySyncStatus, error) {
	w.mu.Lock()
	s := w.status
	s.Relays = append([]methods.MemorySyncRelayStatus{}, s.Relays...)
	presence := make(map[string]*syncHistory, len(w.presence))
	for u, history := range w.presence {
		presence[u] = history
	}
	w.mu.Unlock()
	status, err := w.store.SyncReplicaStatus(ctx, w.codec.Space)
	if err != nil {
		return s, err
	}
	held, err := w.store.SyncEvents(ctx, w.codec.Space)
	if err != nil {
		return s, err
	}
	outcomes, err := w.store.SyncOutcomes(ctx, w.codec.Space)
	if err != nil {
		return s, err
	}
	s.Staged, s.Sealed = status.Pending, status.Sealed
	if w.remote != nil {
		r := w.remote.recovery.Status()
		s.CanDerive, s.SignerReachable = w.remote.canDerive.Load(), &r.Reachable
		s.Unverified, s.Signer = status.Unverified, status.Signer
		if !r.LastReply.IsZero() {
			s.SignerLastReply = &r.LastReply
		}
		if !r.NextResend.IsZero() {
			s.SignerNextResend = &r.NextResend
		}
		switch {
		case w.remote.refused.Load() || w.remote.outboundRefused.Load():
			s.Reason = "signer_refused"
		case !r.Reachable:
			s.Reason = "signer_unreachable"
		case w.remote.unsupported.Load():
			s.Reason = "nip44_derive_unavailable"
		}
	}
	s.Incomplete = status.Incomplete
	if w.codec.SyncOversizePublication() {
		s.Incomplete = true
		if s.Reason == "" {
			s.Reason = "publication_exceeds_profile_limits"
		}
	}
	for _, r := range s.Relays {
		s.Incomplete = s.Incomplete || r.Incomplete
	}
	acked := make(map[[2]string]bool)
	for _, o := range outcomes {
		if o.Accepted {
			acked[[2]string{o.RelayURL, o.EventID}] = true
		}
	}
	for _, e := range held {
		if e.Event == nil {
			continue
		}
		s.Held++
		for _, r := range s.Relays {
			if history := presence[r.URL]; history != nil && history.has(e.ID) {
				continue
			}
			if !acked[[2]string{r.URL, e.ID}] {
				s.Unpublished++
				break
			}
		}
	}
	return s, nil
}

func (w *memorySyncWorker) retryTransient(url string) (int, error) {
	if url != "" {
		r := w.relays[url]
		if r == nil {
			return 0, errors.New("invalid memory relay selector")
		}
		syncWake(r.retry)
		w.signerWork()
		return 1, nil
	}
	for _, r := range w.relays {
		syncWake(r.retry)
	}
	w.signerWork()
	return len(w.relays), nil
}

func (r *memorySyncRelay) state(fn func(*methods.MemorySyncRelayStatus)) {
	r.worker.mu.Lock()
	defer r.worker.mu.Unlock()
	fn(&r.worker.status.Relays[r.index])
	syncWake(r.statusChanged)
}

func (r *memorySyncRelay) run(ctx context.Context) {
	defer close(r.done)
	attempts := 0
	for ctx.Err() == nil {
		info, err := nostruntime.RelayInfo(ctx, r.url)
		if err != nil {
			r.state(func(s *methods.MemorySyncRelayStatus) { s.Degraded, s.Reason = true, "nip11_unavailable" })
			attempts++
			r.setDue(syncRetryTime(attempts))
			select {
			case <-ctx.Done():
				return
			case <-r.retry:
				r.setDue(time.Time{})
				continue
			case <-r.due:
				continue
			}
		}
		if !info.Supports(42) || !info.Supports(70) || (info.Limitation.MaxSubscriptions > 0 && info.Limitation.MaxSubscriptions < 2) {
			r.state(func(s *methods.MemorySyncRelayStatus) {
				s.Degraded, s.Incomplete, s.Reason = true, true, "relay_capability"
			})
			return
		}
		attempts = 0
		r.state(func(s *methods.MemorySyncRelayStatus) { s.Negentropy = info.Supports(77) })
		if r.stream(ctx, info) {
			return
		}
	}
}

func (r *memorySyncRelay) stream(ctx context.Context, info *nostruntime.RelayInformation) bool {
	w := r.worker
	subCtx, cancel := context.WithCancel(ctx)
	updates, err := w.pool.SubscribeAuthenticatedRelay(subCtx, r.url, w.codec.Filters(true)...)
	if err != nil {
		cancel()
		return true
	}
	var work, backfill <-chan syncHistoryResult
	var initial map[string]bool
	var reconcileAgain bool
	var relay *relaypool.AuthenticatedRelay
	var history *syncHistory
	dirty, force := false, false

	halt := func() {
		if history != nil {
			history.cancel()
			history = nil
		}
		if work != nil {
			<-work
			work = nil
		}
		if backfill != nil {
			<-backfill
			backfill = nil
		}
		initial = nil
		reconcileAgain = false
		r.setDue(time.Time{})
		relay = nil
		w.mu.Lock()
		delete(w.presence, r.url)
		w.mu.Unlock()
	}
	defer func() {
		cancel()
		halt()
		for range updates {
		}
		r.state(func(s *methods.MemorySyncRelayStatus) { s.Connected, s.Authenticated = false, false })
	}()
	startPublish := func() {
		result := make(chan syncHistoryResult, 1)
		work = result
		flush, ordinary := force, dirty
		force, dirty = false, false
		h, skip := history, initial
		go func() { result <- h.publish(h.ctx, skip, flush, ordinary) }()
	}
	startHistory := func(events []memory.SyncStoredEvent) {
		initial = make(map[string]bool, len(events))
		for _, e := range events {
			initial[e.ID] = true
		}
		result := make(chan syncHistoryResult, 1)
		backfill = result
		h := history
		go func() { result <- h.reconcile(h.ctx, events) }()
	}
	snapshotHistory := func() {
		events, err := w.store.SyncEvents(history.ctx, w.codec.Space)
		if err != nil {
			r.state(func(s *methods.MemorySyncRelayStatus) {
				s.Incomplete, s.Degraded, s.Reason = true, true, "store_unavailable"
			})
			return
		}
		startHistory(events)
	}
	var liveRequest string
	var liveEOSE bool
	for {
		select {
		case <-ctx.Done():
			return true
		case u, ok := <-updates:
			if !ok {
				return true
			}
			switch u.Kind {
			case relaypool.RelayRequested:
				halt()
				liveRequest, liveEOSE = u.RequestID, false
				relay = u.Relay
				history = newSyncGeneration(ctx, r, relay, info)
				w.mu.Lock()
				w.presence[r.url] = history
				w.mu.Unlock()
				r.state(func(s *methods.MemorySyncRelayStatus) {
					s.Connected, s.Authenticated = true, true
					s.Incomplete, s.Degraded, s.Reason = true, false, "awaiting_live_eose"
				})
			case relaypool.RelayEOSE:
				if history != nil && u.RequestID == liveRequest && !liveEOSE {
					liveEOSE = true
					snapshotHistory()
				}
			case relaypool.RelayEvent:
				if history != nil {
					history.markKnown(u.Event.ID.Hex())
				}
				v, err := w.receive(ctx, *u.Event)
				if err != nil {
					log.Printf("memory sync: apply live event: %v", err)
					r.state(func(s *methods.MemorySyncRelayStatus) {
						s.Incomplete, s.Degraded, s.Reason = true, true, "live_apply_failed"
					})
					if relay != nil {
						relay.Reconnect()
						halt()
					}
					continue
				}
				if v.Incomplete {
					reconcileAgain = true
					r.state(func(s *methods.MemorySyncRelayStatus) { s.Incomplete = true; s.Reason = "replica_incomplete" })
				} else if reconcileAgain && liveEOSE && backfill == nil && relay != nil {
					reconcileAgain = false
					snapshotHistory()
				}
			case relaypool.RelayReauthenticating:
				halt()
				r.state(func(s *methods.MemorySyncRelayStatus) {
					s.Authenticated = false
					s.Incomplete, s.Reason = true, "reauthenticating"
				})
			case relaypool.RelayDisconnected:
				halt()
				r.state(func(s *methods.MemorySyncRelayStatus) {
					s.Connected, s.Authenticated = false, false
					s.Degraded, s.Reason = true, "disconnected"
				})
			case relaypool.RelayTerminal:
				halt()
				reason := "relay_closed"
				if u.Closed != nil {
					reason = u.Closed.Prefix
				}
				r.state(func(s *methods.MemorySyncRelayStatus) {
					s.Connected, s.Authenticated = false, false
					s.Degraded, s.Reason = true, reason
				})
				if permanentSyncReason(reason) {
					return true
				}
				if u.Relay != nil {
					u.Relay.Reconnect()
				}
				return false
			}
		case <-r.wake:
			dirty = true
		case <-r.retry:
			force = true
		case <-r.due:
			dirty = true
		case out := <-backfill:
			backfill = nil
			initial = nil
			r.state(func(s *methods.MemorySyncRelayStatus) {
				s.Incomplete, s.Degraded, s.Reason = out.incomplete, out.degraded, out.reason
				if s.Reason == "" && !s.Negentropy {
					s.Reason = "nip77_unavailable"
				}
			})
			if out.stop {
				return true
			}
			if out.reconnect && relay != nil {
				relay.Reconnect()
				halt()
				continue
			}
			if out.again && relay != nil {
				snapshotHistory()
			}
			dirty = true
		case out := <-work:
			work = nil
			if out.reason != "" {
				r.state(func(s *methods.MemorySyncRelayStatus) {
					s.Incomplete = s.Incomplete || out.incomplete
					s.Degraded = s.Degraded || out.degraded
					if !s.Incomplete {
						s.Reason = out.reason
					}
				})
			}
			if out.reconnect && relay != nil {
				relay.Reconnect()
				halt()
				continue
			}
			if out.stop {
				return true
			}
			r.setDue(out.next)
		}
		if relay != nil && work == nil && (dirty || force) {
			startPublish()
		}
	}
}

func permanentSyncReason(prefix string) bool {
	switch prefix {
	case "blocked", "restricted", "invalid", "pow":
		return true
	}
	return false
}

// One wake-up timer for the entire dedicated pool. Due times are only the
// last failure's metadata; the event set and each relay's actual contents
// remain the source of work.
func (r *memorySyncRelay) setDue(at time.Time) {
	w := r.worker
	w.mu.Lock()
	if at.IsZero() {
		delete(w.deadlines, r.url)
	} else {
		w.deadlines[r.url] = at
	}
	w.mu.Unlock()
	syncWake(w.deadlineChanged)
}

func (w *memorySyncWorker) runRetryClock(ctx context.Context) {
	for ctx.Err() == nil {
		now := time.Now()
		var next time.Time
		w.mu.Lock()
		for url, at := range w.deadlines {
			if !at.After(now) {
				delete(w.deadlines, url)
				syncWake(w.relays[url].due)
				continue
			}
			if next.IsZero() || at.Before(next) {
				next = at
			}
		}
		w.mu.Unlock()
		var timer *time.Timer
		var due <-chan time.Time
		if !next.IsZero() {
			timer = time.NewTimer(time.Until(next))
			due = timer.C
		}
		select {
		case <-ctx.Done():
		case <-due:
		case <-w.deadlineChanged:
		}
		if timer != nil {
			timer.Stop()
		}
	}
}

// Newly committed local work or a new sealed event wakes processing. If a
// request is already outstanding, the wake resends that request, not the new
// work's request.
func (w *memorySyncWorker) signerWork() {
	if w.remote != nil {
		w.remote.recovery.Resend()
		syncWake(w.signerWake)
	}
}

func (w *memorySyncWorker) receive(ctx context.Context, event nostr.Event) (memory.SyncApplyResult, error) {
	result, err := w.codec.ApplyRemoteEvent(ctx, event, time.Now())
	if err == nil && result.Disposition == "sealed" {
		w.signerWork()
	}
	return result, err
}

func (w *memorySyncWorker) runSigner(ctx context.Context) {
	for {
		reconnect := false
		select {
		case <-ctx.Done():
			return
		case <-w.signerWake:
		case <-w.remote.recovery.Ready():
			reconnect = true
		}
		w.mu.Lock()
		profile, dirty := w.profile, w.profileDirty
		w.mu.Unlock()
		if profile.ID == "" {
			continue
		}
		// Probe only on work/retry, never by polling a reachable but unsupported
		// signer. A missing method must not prevent log decryption.
		if reconnect || !w.remote.canDerive.Load() {
			_, err := w.remote.Derive(ctx, w.codec.Space.Owner, nipae.CoreSlug)
			if err != nil && !errors.Is(err, nipae.ErrDerivationUnavailable) {
				continue
			}
		}
		var update *state.AgentConfig
		if dirty {
			update = &profile
		}
		outboundWasRefused := w.remote.outboundRefused.Load()
		err := w.codec.DrainSignerWork(ctx, update, w.remote.canDerive.Load, w.remote.canPublish)
		if !outboundWasRefused && w.remote.outboundRefused.Load() {
			syncWake(w.signerWake) // allow receive work to pass the refused send
		}
		if err == nil && w.remote.canPublish() {
			w.mu.Lock()
			if w.profile.ID == profile.ID && w.profile.Name == profile.Name && w.profile.MemoryProfile == profile.MemoryProfile {
				w.profileDirty = false
			}
			w.mu.Unlock()
			w.committed()
		} else if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, memory.ErrSyncKeyUnavailable) && !errors.Is(err, memory.ErrSyncDependency) && !errors.Is(err, nipae.ErrDerivationUnavailable) {
			log.Printf("memory sync: signer work could not be committed: %v", err)
		}
	}
}
