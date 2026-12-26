package ws

import (
	"slices"
	"sync/atomic"

	"metiq/internal/gateway/protocol"
)

type memoryInvalidationFrame struct{ event map[string]any }

// PushEvents is the ordered event capability set for a daemon run.
func PushEvents(memoryReady bool) []string {
	events := slices.Clone(AllPushEvents)
	if !memoryReady {
		events = slices.DeleteFunc(events, func(e string) bool { return e == EventMemoryChanged })
	}
	return events
}

// InvalidateMemory projects a private, already-filtered change into the empty
// wire event. Revocation can send the final invalidation and end the subscription
// in the same pass. This path cannot forward the authorization input as payload.
func (r *Runtime) InvalidateMemory(match func(ControlPrincipal) (notify, end bool)) {
	if !slices.Contains(r.opts.Events, EventMemoryChanged) || r.opts.MemorySubscription == nil {
		return
	}
	r.mu.RLock()
	clients := make([]*client, 0, len(r.clients))
	for _, c := range r.clients {
		clients = append(clients, c)
	}
	r.mu.RUnlock()
	for _, c := range clients {
		if !c.isSubscribed(EventMemoryChanged) || !r.rolePolicyCurrent(c) {
			continue
		}
		notify, end := match(c.principal)
		c.subMu.Lock()
		if _, subscribed := c.subscriptions[EventMemoryChanged]; !subscribed {
			c.subMu.Unlock()
			continue
		}
		if end {
			delete(c.subscriptions, EventMemoryChanged)
		}
		if !notify || !c.memoryPending.CompareAndSwap(false, true) {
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
