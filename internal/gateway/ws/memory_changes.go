package ws

import (
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"metiq/internal/gateway/methods"
	"metiq/internal/memory"

	"metiq/internal/gateway/protocol"
)

type memoryInvalidationFrame struct{ event map[string]any }

// Complete successful memory responses before an overflow snapshot can pass
// them. This covers a record read after its create receipt was dropped and
// then hidden before the drain; it was never in the subscription baseline.
func (r *Runtime) beginMemoryRead(c *client, req protocol.RequestFrame) func(any) {
	if r.opts.MemoryView == nil || !c.isSubscribed(EventMemoryChanged) {
		return func(any) {}
	}
	method := strings.TrimSpace(req.Method)
	switch method {
	case methods.MethodMemoryGet, methods.MethodMemoryList, methods.MethodMemorySearch, methods.MethodMemoryGraphGet, methods.MethodMemoryLinkEvidence:
	default:
		return func(any) {}
	}
	r.memoryReadMu.RLock()
	var once sync.Once
	return func(payload any) {
		once.Do(func() {
			defer r.memoryReadMu.RUnlock()
			if payload == nil {
				return
			}
			c.subMu.Lock()
			defer c.subMu.Unlock()
			if c.memoryView == nil {
				return
			}
			add := func(kind, id, revision string) {
				if id != "" {
					if c.memorySeen == nil {
						c.memorySeen = make(map[memory.GraphChangeObject]struct{})
					}
					c.memorySeen[memory.GraphChangeObject{Kind: kind, ID: id, Revision: revision}] = struct{}{}
				}
			}
			switch value := payload.(type) {
			case methods.MemoryListResult:
				for _, row := range value.Records {
					add("head", row.ID, "")
				}
			case methods.MemorySearchResponse:
				for _, row := range value.Results {
					add("head", row.MemoryID, "")
				}
			case map[string]any:
				if ref, ok := value["reference"].(methods.MemoryReference); ok && value["status"] == "ok" && method == methods.MethodMemoryGet {
					selector, _ := methods.DecodeMemoryProviderParams(method, req.Params)
					kind := "head"
					if selector.History {
						kind = "record"
					}
					add(kind, ref.ID, "")
				}
			case methods.MemoryLinkEvidenceResult:
				for _, item := range value.Items {
					add("record", item.VersionID, "")
				}
			case methods.MemoryGraphResult:
				for _, n := range value.Nodes {
					kind := "head"
					if n.History {
						kind = "record"
					}
					switch row := n.Record.(type) {
					case methods.MemoryRecordSummary:
						add(kind, row.ID, "")
					case methods.MemoryRecordDetail:
						add(kind, row.ID, "")
					}
					if n.Kind == "entity" {
						add("entity", n.ID, "")
					}
				}
				for _, edge := range value.Edges {
					if edge.Type != "supersedes" {
						add("link", edge.ID, edge.Revision)
					}
				}
			}
		})
	}
}

// PushEvents is the ordered event capability set for a daemon run.
func PushEvents(memoryReady bool, pairingReady ...bool) []string {
	events := slices.Clone(AllPushEvents)
	if !memoryReady {
		events = slices.DeleteFunc(events, func(e string) bool { return e == EventMemoryChanged })
	}
	if len(pairingReady) == 0 || !pairingReady[0] {
		events = slices.DeleteFunc(events, func(e string) bool { return e == EventMemorySyncPairing })
	}
	return events
}

// InvalidateMemory projects a private, already-filtered change into the empty
// wire event. Revocation can send the final invalidation and end the subscription
// in the same pass. This path cannot forward the authorization input as payload.
func (r *Runtime) InvalidateMemory(match func(ControlPrincipal) (notify, end bool)) {
	r.InvalidateMemoryView(match, nil, nil, false)
}

// InvalidateMemoryView refreshes the baseline of a notified subscription. On
// overflow it also compares the new admitted view with the last notified view.
// An unknown view can never authorize an invalidation.
func (r *Runtime) InvalidateMemoryView(match func(ControlPrincipal) (notify, end bool), view func(ControlPrincipal) (*memory.GraphChangeFingerprint, bool), current func() bool, overflow bool) {
	if !slices.Contains(r.opts.Events, EventMemoryChanged) || r.opts.MemorySubscription == nil {
		return
	}
	if overflow {
		r.memoryReadMu.Lock()
		defer r.memoryReadMu.Unlock()
	}
	now := time.Now()
	r.mu.RLock()
	clients := make([]*client, 0, len(r.clients))
	for _, c := range r.clients {
		clients = append(clients, c)
	}
	r.mu.RUnlock()
	for _, c := range clients {
		c.subMu.RLock()
		_, subscribed := c.subscriptions[EventMemoryChanged]
		subRevision := c.memorySubRevision
		c.subMu.RUnlock()
		if !subscribed || !r.rolePolicyCurrent(c) {
			continue
		}
		notify, end := match(c.principal)
		var next *memory.GraphChangeFingerprint
		var known bool
		if !end && view != nil && (notify || overflow) {
			next, known = view(c.principal)
			// A view scan can take much longer than receipt admission. Recheck
			// the original witness against the policy fence before delivery.
			if notify {
				notify, end = match(c.principal)
			}
		}
		if !r.rolePolicyCurrent(c) {
			continue
		}
		c.subMu.Lock()
		if _, subscribed := c.subscriptions[EventMemoryChanged]; !subscribed || c.memorySubRevision != subRevision {
			c.subMu.Unlock()
			continue
		}
		if end {
			delete(c.subscriptions, EventMemoryChanged)
			c.memorySubRevision++
			c.memoryView, c.memorySeen = nil, nil
		}
		if known && !end {
			changed := overflow && c.memoryView != nil &&
				(next.DigestAt(now) != c.memoryView.DigestAt(now) || next.MissingObserved(c.memorySeen))
			known = current == nil || current()
			notify = notify || known && changed
		}
		if !notify {
			c.subMu.Unlock()
			continue
		}
		if known {
			c.memoryView, c.memorySeen = next, nil
		}
		if !c.memoryPending.CompareAndSwap(false, true) {
			c.subMu.Unlock()
			continue
		}
		frame := map[string]any{"type": protocol.FrameTypeEvent, "event": EventMemoryChanged,
			"seq": atomic.AddInt64(&c.seq, 1), "payload": struct{}{}}
		err := c.enqueueEvent(memoryInvalidationFrame{frame})
		c.subMu.Unlock()
		if err != nil {
			r.dropClient(c, err.Error())
		}
	}
}
