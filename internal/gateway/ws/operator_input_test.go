package ws

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"metiq/internal/gateway/methods"
	"metiq/internal/gateway/protocol"
)

func TestOperatorInputReconnectAndCancel(t *testing.T) {
	principal := ControlPrincipal{Authenticated: true, Role: "operator", Subject: "owner", DeviceCredentialID: "device", Scopes: []string{protocol.MethodScopeOperatorApprovals}}
	clientFor := func(id string, p ControlPrincipal) *client {
		return &client{id: id, principal: p, eventQueue: make(chan any, 4), eventDone: make(chan struct{})}
	}
	original := clientFor("original", principal)
	otherPrincipal := principal
	otherPrincipal.DeviceCredentialID = "other-device"
	other := clientFor("other", otherPrincipal)
	unscoped := principal
	unscoped.Scopes = nil
	r := &Runtime{clients: map[string]*client{original.id: original, other.id: other}}
	owner := &OperatorInputOwner{runtime: r, principal: principal, conn: original.id}
	ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	prompt := OperatorInput{Kind: "mcp-elicitation", Mode: "form", Message: "continue?"}
	list := func(c *client) []OperatorInput {
		t.Helper()
		result, shape := r.handleOperatorInput(c, protocol.RequestFrame{Method: methods.MethodOperatorInputList, Params: json.RawMessage("{}")})
		if shape != nil {
			t.Fatal(shape)
		}
		return result.(map[string]any)["pending"].([]OperatorInput)
	}
	if _, shape := r.handleOperatorInput(clientFor("unscoped", unscoped), protocol.RequestFrame{Method: methods.MethodOperatorInputList, Params: json.RawMessage("{}")}); shape == nil {
		t.Fatal("unscoped input permitted")
	}
	if got := owner.Ask(ctx, prompt, nil); got.Action != "decline" {
		t.Fatal(got)
	}
	list(original)
	list(other)
	done := make(chan OperatorInputAnswer, 1)
	callCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		done <- owner.Ask(callCtx, prompt, func(a OperatorInputAnswer) bool { return a.Content["label"] == "yes" })
	}()
	event := func(c *client, name string) any {
		t.Helper()
		select {
		case next := <-c.eventQueue:
			frame := next.(map[string]any)
			if frame["event"] != name {
				t.Fatal(frame)
			}
			return frame["payload"]
		case <-ctx.Done():
			t.Fatal(ctx.Err())
			return nil
		}
	}
	request := event(original, EventOperatorInputRequested).(OperatorInput)
	if len(list(other)) != 0 || len(other.eventQueue) != 0 {
		t.Fatal("prompt leaked to another device")
	}
	resolve := func(c *client, action string, content map[string]any) *protocol.ErrorShape {
		raw, _ := json.Marshal(OperatorInputAnswer{ID: request.ID, Action: action, Content: content})
		_, err := r.handleOperatorInput(c, protocol.RequestFrame{Method: methods.MethodOperatorInputResolve, Params: raw})
		return err
	}
	next := clientFor("next", principal)
	r.mu.Lock()
	r.clients[next.id] = next
	r.mu.Unlock()
	if len(list(next)) != 0 || resolve(other, "accept", map[string]any{"label": "yes"}) == nil {
		t.Fatal("unauthorized takeover")
	}
	r.mu.Lock()
	delete(r.clients, original.id)
	r.mu.Unlock()
	if pending := list(next); len(pending) != 1 || pending[0].ID != request.ID {
		t.Fatal(pending)
	}
	if resolve(original, "accept", map[string]any{"label": "yes"}) == nil || resolve(next, "accept", nil) == nil {
		t.Fatal("stale connection or invalid answer accepted")
	}
	cancel()
	if answer := event(next, EventOperatorInputResolved).(OperatorInputAnswer); answer.Action != "cancel" || answer.ID != request.ID {
		t.Fatal(answer)
	}
	if answer := <-done; answer.Action != "cancel" {
		t.Fatal(answer)
	}
	if len(list(next)) != 0 || resolve(next, "accept", map[string]any{"label": "yes"}) == nil {
		t.Fatal("stale input accepted")
	}
}
