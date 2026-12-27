package ws

import (
	"testing"

	"metiq/internal/gateway/methods"
	"metiq/internal/gateway/protocol"
)

func TestCanvasDeletedUsesCanvasGetAdmission(t *testing.T) {
	r := &Runtime{
		allowedMethods:    map[string]struct{}{methods.MethodCanvasGet: {}},
		methodDescriptors: map[string]protocol.MethodDescriptor{methods.MethodCanvasGet: methods.MethodDescriptor(methods.MethodCanvasGet)},
		clients:           map[string]*client{},
	}
	for _, tc := range []struct {
		id, role, scope string
		subscribed      bool
	}{
		{"reader", "operator", protocol.MethodScopeOperatorRead, true},
		{"writer", "operator", protocol.MethodScopeOperatorWrite, true},
		{"admin-only", "operator", protocol.MethodScopeOperatorAdmin, true},
		{"node", "node", protocol.MethodScopeOperatorRead, true},
		{"unsubscribed", "operator", protocol.MethodScopeOperatorRead, false},
	} {
		c := &client{id: tc.id, principal: ControlPrincipal{Role: tc.role, Authenticated: true, ScopesEnforced: true, Scopes: []string{tc.scope}},
			subscriptions: map[string]struct{}{}, eventQueue: make(chan any, 1), eventDone: make(chan struct{})}
		if tc.subscribed {
			c.addSubscriptions([]string{EventCanvasDeleted})
		}
		r.clients[c.id] = c
	}
	r.broadcastImmediate(EventCanvasDeleted, CanvasDeletedPayload{ID: "fixture"})
	for id, c := range r.clients {
		want := id == "reader" || id == "writer"
		select {
		case frame := <-c.eventQueue:
			f := frame.(map[string]any)
			if !want || f["event"] != EventCanvasDeleted || f["payload"] != (CanvasDeletedPayload{ID: "fixture"}) {
				t.Errorf("%s received unexpected frame: %v", id, frame)
			}
		default:
			if want {
				t.Errorf("%s received no frame", id)
			}
		}
	}
}
