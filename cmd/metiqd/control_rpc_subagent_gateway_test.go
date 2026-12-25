package main

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"

	subagentstore "metiq/internal/agent/subagent"
	"metiq/internal/autoreply"
	"metiq/internal/gateway/methods"
	"metiq/internal/gateway/protocol"
	"metiq/internal/gateway/sessioncoord"
	"metiq/internal/gateway/ws"
	nostruntime "metiq/internal/nostr/runtime"
	"metiq/internal/store/state"
)

func TestGatewaySubagentAuthorizationAndControls(t *testing.T) {
	ctx := ws.ContextWithControlPrincipal(ws.ContextWithConnectionID(t.Context(), "subagent-operator"),
		ws.ControlPrincipal{Authenticated: true, Role: "operator", Subject: "owner", ScopesEnforced: true, Scopes: []string{protocol.MethodScopeOperatorAdmin, protocol.MethodScopeOperatorRead}})
	docs := state.NewDocsRepository(newTestStore(), "subagent-gateway")
	sessions, err := state.NewSessionStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"parent", "other"} {
		if err := sessions.Put(key, state.SessionEntry{SessionID: "incarnation-" + key}); err != nil {
			t.Fatal(err)
		}
		if _, err := docs.PutSession(ctx, key, state.SessionDoc{SessionID: key}); err != nil {
			t.Fatal(err)
		}
	}
	registry := newSubagentRegistry()
	if _, err := registry.admit(subagentstore.SubagentRunRecord{RunID: "run", ChildSessionKey: "child",
		RequesterSessionKey: "parent", ParentConversationID: "incarnation-parent", Depth: 1, Task: "work"}, 8); err != nil {
		t.Fatal(err)
	}
	child, cancel := context.WithCancel(ctx)
	defer cancel()
	exec := &subagentExecution{cancel: cancel, mailboxes: autoreply.NewSteeringMailboxRegistry(subagentQueueSettings.Cap, subagentQueueSettings.Drop)}
	registry.controls["run"] = exec
	sharing := sessioncoord.New(docs, sessions)
	h := newControlRPCHandler(controlRPCDeps{docsRepo: docs, sessionStore: sessions, sessionCoordinator: sharing, services: &daemonServices{session: sessionServices{subagents: registry}}})
	call := func(ctx context.Context, method, raw string) (any, error) {
		t.Helper()
		out, handled, err := h.handleSubagentsRPC(ctx, nostruntime.ControlRPCInbound{Params: json.RawMessage(raw)}, method)
		if !handled {
			t.Fatalf("not dispatched: %s", method)
		}
		return out.Result, err
	}
	if _, err := call(t.Context(), methods.MethodSubagentsList, `{"parent_session_id":"parent"}`); err == nil {
		t.Fatal("subagent inventory was exposed outside the operator WebSocket")
	}
	list, err := call(ctx, methods.MethodSubagentsList, `{"parent_session_id":"parent"}`)
	if err != nil || len(list.(map[string]any)["records"].([]gatewaySubagent)) != 1 {
		t.Fatalf("list: %v %v", list, err)
	}
	outsider := ws.ContextWithControlPrincipal(ctx, ws.ControlPrincipal{Authenticated: true, Role: "operator", Subject: "outsider", ScopesEnforced: true, Scopes: []string{protocol.MethodScopeOperatorWrite}})
	if _, err := sharing.SetVisibility(ctx, "parent", sessioncoord.VisibilityDraft, sessioncoord.Actor{Subject: "owner"}); err != nil {
		t.Fatal(err)
	}
	if _, err := call(outsider, methods.MethodSubagentsList, `{"parent_session_id":"parent"}`); err == nil {
		t.Fatal("draft leaked to outsider")
	}
	pulse := ws.TaskLifecyclePayload{Kind: "subagent", Task: *registry.Get("run")}
	denied, _ := ws.PrincipalFromContext(outsider)
	admitted, _ := ws.PrincipalFromContext(ctx)
	if allowSubagentLifecycle(denied, sharing, docs, sessions, pulse) || !allowSubagentLifecycle(admitted, sharing, docs, sessions, pulse) {
		t.Fatal("subagent lifecycle delivery did not honor the parent read ACL")
	}
	stop := `{"parent_session_id":"parent","run_id":"run","generation":1}`
	if _, err := call(outsider, methods.MethodSubagentsStop, stop); err == nil {
		t.Fatal("outsider stopped a draft subagent")
	}
	if _, err := call(ctx, methods.MethodSubagentsStop, `{"parent_session_id":"other","run_id":"run","generation":1}`); err == nil {
		t.Fatal("wrong owner accepted")
	}
	if _, err := call(ctx, methods.MethodSubagentsStop, `{"parent_session_id":"parent","run_id":"run","generation":2}`); err == nil {
		t.Fatal("stale generation accepted")
	} else {
		var conflict *methods.PreconditionConflictError
		if !errors.As(err, &conflict) || conflict.CurrentVersion != 1 {
			t.Fatalf("wrong conflict: %v", err)
		}
	}
	if err := sessions.Put("parent", state.SessionEntry{SessionID: "replacement"}); err != nil {
		t.Fatal(err)
	}
	replacement, err := call(ctx, methods.MethodSubagentsList, `{"parent_session_id":"parent"}`)
	if err != nil || len(replacement.(map[string]any)["records"].([]gatewaySubagent)) != 0 {
		t.Fatalf("reused parent inherited old registry: %v %v", replacement, err)
	}
	if _, err := call(ctx, methods.MethodSubagentsStop, stop); err == nil ||
		allowSubagentLifecycle(admitted, sharing, docs, sessions, pulse) {
		t.Fatal("old run leaked or was controllable through a reused parent")
	}
	if err := sessions.Put("parent", state.SessionEntry{SessionID: "incarnation-parent"}); err != nil {
		t.Fatal(err)
	}
	for _, priority := range []string{"normal", "urgent"} {
		if _, err := call(ctx, methods.MethodSubagentsSteer, `{"parent_session_id":"parent","run_id":"run","generation":1,"text":"`+priority+`","priority":"`+priority+`"}`); err != nil {
			t.Fatal(err)
		}
	}
	tracker := &activeRunSteeringDrainTracker{}
	makeActiveRunSteeringDrain(exec.mailboxes, "run", tracker.Record)(ctx)
	drained := tracker.Snapshot()
	if len(drained) != 2 || drained[0].Priority != autoreply.SteeringPriorityUrgent || drained[1].Priority != autoreply.SteeringPriorityNormal {
		t.Fatalf("steering: %+v", drained)
	}
	if _, err := call(ctx, methods.MethodSubagentsStop, stop); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(child.Err(), context.Canceled) {
		t.Fatal("worker cancellation did not happen")
	}
	if _, err := call(ctx, methods.MethodSubagentsStop, stop); err == nil {
		t.Fatal("stopping run was accepted again")
	}
	registry.Finish("run", "", "stopped")
	if _, err := call(ctx, methods.MethodSubagentsSteer, `{"parent_session_id":"parent","run_id":"run","generation":1,"text":"late"}`); err == nil {
		t.Fatal("inactive run accepted steering")
	}
	if _, err := docs.PutSession(ctx, "parent", state.SessionDoc{SessionID: "parent", Meta: map[string]any{"deleted": true}}); err != nil {
		t.Fatal(err)
	}
	if allowSubagentLifecycle(admitted, sharing, docs, sessions, pulse) {
		t.Fatal("deleted parent still delivered subagent events")
	}
}
