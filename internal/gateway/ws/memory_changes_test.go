package ws

import (
	"testing"
)

func TestMemoryInvalidationCoalescesPendingFrames(t *testing.T) {
	c := &client{id: "reader", eventQueue: make(chan any, 4), eventDone: make(chan struct{}), subscriptions: map[string]struct{}{EventMemoryChanged: {}}}
	r := &Runtime{clients: map[string]*client{c.id: c}, opts: RuntimeOptions{
		Events: PushEvents(true), MemorySubscription: func(ControlPrincipal) bool { return true },
	}}
	notify := func(ControlPrincipal) (bool, bool) { return true, false }
	r.Broadcast(EventMemoryChanged, map[string]string{"secret": "not a wire payload"})
	r.InvalidateMemory(notify)
	r.InvalidateMemory(notify)
	if len(c.eventQueue) != 1 {
		t.Fatalf("queued frames: %d", len(c.eventQueue))
	}
	r.InvalidateMemory(func(ControlPrincipal) (bool, bool) { return true, true })
	if len(c.eventQueue) != 1 || c.isSubscribed(EventMemoryChanged) {
		t.Fatal("revocation did not reuse the queued frame and end the subscription")
	}
}
