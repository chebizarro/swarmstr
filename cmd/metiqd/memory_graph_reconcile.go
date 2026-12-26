package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"sync"
	"time"

	"fiatjaf.com/nostr"
	"metiq/internal/memory"
	"metiq/internal/nostr/nip77"
	"metiq/internal/nostr/relaypool"
	nostruntime "metiq/internal/nostr/runtime"
)

type syncHistory struct {
	ctx             context.Context
	cancel          context.CancelFunc
	r               *memorySyncRelay
	relay           *relaypool.AuthenticatedRelay
	info            *nostruntime.RelayInformation
	mu              sync.Mutex
	known           map[string]bool
	authRejected    map[string]bool // exhausted in this live REQ generation
	gap             bool
	negExchanges    int
	declined, freed bool
}

func newSyncGeneration(ctx context.Context, r *memorySyncRelay, relay *relaypool.AuthenticatedRelay, info *nostruntime.RelayInformation) *syncHistory {
	ctx, cancel := context.WithCancel(ctx)
	return &syncHistory{ctx: ctx, cancel: cancel, r: r, relay: relay, info: info, known: make(map[string]bool), authRejected: make(map[string]bool)}
}

type syncHistoryResult struct {
	next                                                     time.Time
	reason                                                   string
	incomplete, degraded, reconnect, stop, reconciled, again bool
}

func (h *syncHistory) markKnown(id string) {
	h.mu.Lock()
	h.known[id] = true
	h.mu.Unlock()
}
func (h *syncHistory) has(id string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.known[id]
}
func (h *syncHistory) reconcile(ctx context.Context, events []memory.SyncStoredEvent) (out syncHistoryResult) {
	h.gap = false
	h.negExchanges = 0
	h.declined, h.freed = false, false
	for _, f := range h.r.worker.codec.Filters(false) {
		var err error
		if h.info.Supports(77) {
			f.Until = nostr.Timestamp(time.Now().Add(10 * time.Minute).Unix())
			err = h.neg(ctx, f, events, 0, f.Until)
		} else {
			err = h.pages(ctx, f)
		}
		if err != nil {
			out = syncHistoryFailure(err)
			out.reconciled = true
			return out
		}
	}
	out.reconciled = true
	out.incomplete = h.gap
	out.again = h.freed && !h.declined
	if h.gap {
		out.reason = "history_incomplete"
	}
	return out
}
func (h *syncHistory) publish(ctx context.Context, skip map[string]bool, force, ordinary bool) (out syncHistoryResult) {
	w := h.r.worker
	if w.remote != nil && (!w.remote.canPublish() || w.remote.refused.Load()) {
		return out
	}
	events, err := w.store.SyncEvents(ctx, w.codec.Space)
	if err != nil {
		return syncHistoryResult{reason: "store_unavailable", incomplete: true, degraded: true}
	}
	outcomes, err := w.store.SyncOutcomes(ctx, w.codec.Space)
	if err != nil {
		return syncHistoryResult{reason: "store_unavailable", incomplete: true, degraded: true}
	}
	last := make(map[string]memory.SyncRelayOutcome)
	for _, o := range outcomes {
		if o.RelayURL == h.r.url {
			last[o.EventID] = o
		}
	}
	for _, item := range events {
		if ctx.Err() != nil {
			return out
		}
		if item.Event == nil || h.has(item.ID) {
			continue
		}
		prev, tried := last[item.ID]
		if skip[item.ID] && !(force && prev.DueAt != nil) {
			continue
		}
		if tried && !prev.Accepted && prev.DueAt == nil && (syncRejectionReason(prev.Reason) != "auth-required" || h.authRejected[item.ID]) {
			out.degraded = true
			out.reason = syncRejectionReason(prev.Reason)
			continue
		}
		if !ordinary && !force {
			continue
		}
		if !ordinary && prev.DueAt == nil {
			continue
		}
		if tried && prev.DueAt != nil && time.Now().Before(*prev.DueAt) && !force {
			out.arm(*prev.DueAt)
			continue
		}
		eligible, err := w.codec.CanRepublishSyncEvent(ctx, *item.Event, time.Now())
		if err != nil {
			return syncHistoryResult{reason: "eligibility_unavailable", incomplete: true, degraded: true}
		}
		if !eligible {
			continue
		}
		p := memory.SyncRelayOutcome{EventID: item.ID, RelayURL: h.r.url, Attempts: prev.Attempts + 1}
		if !syncFitsRelay(*item.Event, h.info.Limitation) {
			p.Reason = "event_exceeds_relay_limits"
		} else {
			ack, err := h.relay.Publish(ctx, *item.Event)
			if ctx.Err() != nil && ack.EventID != item.Event.ID {
				return out
			}
			p.Accepted, p.Reason = err == nil && ack.OK, ack.Reason
			prefix, _, _ := strings.Cut(ack.Reason, ":")
			if !p.Accepted {
				switch {
				case permanentSyncReason(prefix):
				case prefix == "auth-required" && err == nil:
					// Publish retried once. Keep the rejection visible but do
					// not retry until another live REQ generation is admitted.
					h.authRejected[item.ID] = true
				case err != nil, prefix == "rate-limited", prefix == "error":
					at := syncRetryTime(p.Attempts)
					p.DueAt = &at
					out.arm(at)
					if err != nil || prefix == "auth-required" {
						out.reconnect = true
					}
					if p.Reason == "" {
						p.Reason = "transport_error"
					}
				default:
					if p.Reason == "" {
						p.Reason = "rejected_without_reason"
					}
				}
			}
		}
		// An OK already read is authoritative even when the live REQ is
		// closed immediately afterwards. Shutdown joins this local write.
		if err := w.store.RecordSyncOutcome(context.WithoutCancel(ctx), w.codec.Space, p); err != nil {
			return syncHistoryResult{reason: "store_unavailable", incomplete: true, degraded: true}
		}
		if p.Accepted {
			h.markKnown(item.ID)
		} else if p.DueAt == nil {
			out.reason = syncRejectionReason(p.Reason)
			out.degraded = true
		} else {
			out.reason = "publish_retry"
		}
		if out.reconnect {
			return out
		}
	}
	return out
}

func (o *syncHistoryResult) arm(at time.Time) {
	if o.next.IsZero() || at.Before(o.next) {
		o.next = at
	}
}

func syncRetryTime(attempts int) time.Time {
	ceiling := time.Second << min(max(0, attempts-1), 8)
	return time.Now().Add(ceiling/2 + rand.N(ceiling/2))
}

func syncHistoryFailure(err error) syncHistoryResult {
	if errors.Is(err, relaypool.ErrAuthGenerationChanged) {
		// The live subscription owns re-authentication and restarts history
		// on the new REQ's EOSE; the retired NEG exchange must not redial.
		return syncHistoryResult{reason: "reauthenticating", incomplete: true}
	}
	var c *relaypool.RelayClosedError
	if errors.As(err, &c) {
		stop := permanentSyncReason(c.Prefix)
		return syncHistoryResult{reason: c.Prefix, incomplete: true, degraded: true, stop: stop, reconnect: !stop}
	}
	return syncHistoryResult{reason: "history_exchange_failed", incomplete: true, degraded: true, reconnect: true}
}

func (h *syncHistory) receive(ctx context.Context, e nostr.Event) error {
	h.markKnown(e.ID.Hex())
	applied, err := h.r.worker.receive(ctx, e)
	if applied.Disposition == "incomplete" {
		h.declined = true
		h.gap = true
	}
	if h.declined && err == nil && !applied.Incomplete {
		h.freed = true
		h.declined = false
	}
	return err
}

func (h *syncHistory) pages(ctx context.Context, f nostr.Filter) error {
	limit := h.info.Limitation.MaxLimit
	if limit <= 0 {
		limit = h.info.Limitation.DefaultLimit
	}
	if limit <= 0 {
		h.gap = true
		limit = 100
	}
	f.Limit = limit
	seen := make(map[nostr.ID]bool)
	for {
		var oldest nostr.Timestamp
		n, newIDs := 0, 0
		var applyErr error
		err := h.relay.Fetch(ctx, f, func(e nostr.Event) bool {
			if n == 0 || e.CreatedAt < oldest {
				oldest = e.CreatedAt
			}
			n++
			if !seen[e.ID] {
				seen[e.ID] = true
				newIDs++
				applyErr = h.receive(ctx, e)
			}
			return applyErr == nil
		})
		if err != nil {
			return err
		}
		if applyErr != nil {
			return applyErr
		}
		if n < limit {
			return nil
		}
		if newIDs == 0 || oldest <= 0 {
			// A relay can hide additional events at its timestamp boundary. Without
			// another selector we cannot prove completeness after a non-progress page.
			h.gap = true
			return nil
		}
		if f.Until != 0 && oldest > f.Until {
			return fmt.Errorf("history page exceeds inclusive bound")
		}
		// A full single-second page is ambiguous; query that inclusive boundary
		// once more before reporting the no-progress gap.
		f.Until = oldest
	}
}

func (h *syncHistory) neg(ctx context.Context, f nostr.Filter, events []memory.SyncStoredEvent, lo, hi nostr.Timestamp) error {
	// A relay can keep rejecting even empty ranges. Bound subdivision so
	// this generation cannot be monopolized by its record-limit responses.
	if h.negExchanges >= 4096 {
		h.gap = true
		return nil
	}
	h.negExchanges++
	records := make([]nip77.Record, 0)
	recorded := make(map[string]bool, len(events))
	for _, item := range events {
		recorded[item.ID] = true
		if item.Event != nil && f.Matches(*item.Event) {
			records = append(records, nip77.Record{Timestamp: item.At, ID: item.Event.ID})
		}
	}
	opts := nip77.SyncOptions{}
	l := h.info.Limitation
	if l.MaxSubIDLength > 0 && l.MaxSubIDLength < 16 {
		opts.SubscriptionID = "memory-history"[:min(l.MaxSubIDLength, len("memory-history"))]
	}
	if l.MaxMessageLength > 0 {
		// NIP-77 frame bytes are hex encoded inside a JSON envelope. Budget the
		// larger NEG-OPEN envelope as well as subsequent NEG-MSG messages.
		raw, _ := json.Marshal(f)
		opts.FrameSizeLimit = (l.MaxMessageLength - len(raw) - 64) / 2
		if opts.FrameSizeLimit < 4096 {
			h.gap = true
			return nil
		}
	}
	diff, err := nip77.Reconcile(ctx, h.relay, f, records, opts)
	if err != nil {
		var remote *nip77.RemoteError
		if !errors.As(err, &remote) || remote.MaxRecords == nil {
			return err
		}
		if lo >= hi {
			h.gap = true
			return nil
		}
		mid := lo + (hi-lo)/2
		low, high := f, f
		low.Since, low.Until = lo, mid
		high.Since, high.Until = mid+1, hi
		// Timestamp zero is the filter's unset value. Split [0,1] by processing
		// second 1 explicitly and report second 0 incomplete, never issue a broad
		// query accidentally and claim the zero-second slice has reconciled.
		if mid == 0 {
			h.gap = true
		} else if err := h.neg(ctx, low, events, lo, mid); err != nil {
			return err
		}
		return h.neg(ctx, high, events, mid+1, hi)
	}
	missing := make(map[nostr.ID]bool, len(diff.LocalOnly))
	for _, id := range diff.LocalOnly {
		missing[id] = true
	}
	for _, r := range records {
		if !missing[r.ID] {
			h.markKnown(r.ID.Hex())
		}
	}
	remote := diff.RemoteOnly[:0]
	for _, id := range diff.RemoteOnly {
		if !recorded[id.Hex()] {
			remote = append(remote, id)
		}
	}
	batch := 50
	if l.MaxLimit > 0 {
		batch = min(batch, l.MaxLimit)
	}
	if l.MaxMessageLength > 0 {
		batch = min(batch, max(1, (l.MaxMessageLength-100)/67))
	}
	for i := 0; i < len(remote); i += batch {
		ids := remote[i:min(i+batch, len(remote))]
		unresolved := make(map[nostr.ID]bool, len(ids))
		for _, id := range ids {
			unresolved[id] = true
		}
		request := f
		request.IDs = ids
		request.Limit = len(ids)
		var applyErr error
		err := h.relay.Fetch(ctx, request, func(e nostr.Event) bool {
			delete(unresolved, e.ID)
			applyErr = h.receive(ctx, e)
			return applyErr == nil
		})
		if err != nil {
			return err
		}
		if applyErr != nil {
			return applyErr
		}
		if len(unresolved) > 0 {
			h.gap = true
		}
	}
	return nil
}

func syncFitsRelay(e nostr.Event, l nostruntime.RelayLimitation) bool {
	if l.MaxEventTags > 0 && len(e.Tags) > l.MaxEventTags || l.MaxContentLength > 0 && len(e.Content) > l.MaxContentLength {
		return false
	}
	if l.MaxMessageLength > 0 {
		raw, err := json.Marshal(nostr.EventEnvelope{Event: e})
		if err != nil || len(raw) > l.MaxMessageLength {
			return false
		}
	}
	now := time.Now().Unix()
	if l.CreatedAtLowerLimit > 0 && int64(e.CreatedAt) < now-int64(l.CreatedAtLowerLimit) ||
		l.CreatedAtUpperLimit > 0 && int64(e.CreatedAt) > now+int64(l.CreatedAtUpperLimit) ||
		l.MinPOWDifficulty > 0 {
		return false
	}
	return true
}

func syncRejectionReason(message string) string {
	p, _, _ := strings.Cut(message, ":")
	if permanentSyncReason(p) || p == "auth-required" || p == "event_exceeds_relay_limits" {
		return p
	}
	return "publish_rejected"
}
