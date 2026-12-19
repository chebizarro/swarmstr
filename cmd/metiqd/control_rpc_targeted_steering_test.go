package main

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"metiq/internal/agent"
	"metiq/internal/gateway/methods"
	"metiq/internal/gateway/sessioncoord"
	"metiq/internal/gateway/userprofiles"
	gatewayws "metiq/internal/gateway/ws"
	nostruntime "metiq/internal/nostr/runtime"
	"metiq/internal/store/state"
)

func TestTargetedSteeringAdmissionRetirementAndRecovery(t *testing.T) {
	tdir := t.TempDir()
	ctx := context.Background()
	repo := state.NewDocsRepository(newTestStore(), "steering-test")
	key, id := "logical", "physical"
	sessions, err := state.NewSessionStore(filepath.Join(tdir, "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := sessions.Put(key, state.SessionEntry{SessionID: id}); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.PutSession(ctx, key, state.SessionDoc{SessionID: key}); err != nil {
		t.Fatal(err)
	}
	cfg := minimalOpenCfg()
	cfg.Extra = map[string]any{"gateway": map[string]any{"sessionControl": map[string]any{"steeringEnabled": true}}}
	config := newRuntimeConfigStore(cfg)
	profiles := userprofiles.NewManager()
	for _, who := range []string{"alice", "bob"} {
		if _, err := profiles.EnsureForIdentity(who); err != nil {
			t.Fatal(err)
		}
	}
	sharing := sessioncoord.New(repo, sessions)
	runs := newChatAbortRegistry()
	s := targetedSteering{runs: runs, sessions: sessions, sharing: sharing, docs: repo, config: config}
	h := newControlRPCHandler(controlRPCDeps{configState: config, sessionStore: sessions, docsRepo: repo, sessionCoordinator: sharing, chatCancels: runs, userProfiles: profiles})
	var turn agent.Turn
	closeRun := s.bind(ctx, &turn, key, id, "r1", "main")
	call := func(who, method, raw string) (map[string]any, error) {
		c := gatewayws.ContextWithControlPrincipal(ctx, gatewayws.ControlPrincipal{Authenticated: true, Role: "operator", PubKey: who, Subject: who, ScopesEnforced: true})
		out, err := h.handleTargetedSteering(c, nostruntime.ControlRPCInbound{Params: json.RawMessage(raw)}, method, cfg)
		if err != nil {
			return nil, err
		}
		return out.Result.(map[string]any), nil
	}
	first := `{"sessionKey":"logical","sessionId":"physical","runId":"r1","idempotencyKey":"one","message":"apply once"}`
	for i := 0; i < 2; i++ {
		out, err := call("alice", methods.MethodSessionsSteerActive, first)
		if err != nil || out["status"] != "accepted" || out["receiptPersisted"] != true {
			t.Fatalf("accepted: %v %v", out, err)
		}
	}
	if _, err := call("alice", methods.MethodSessionsSteerActive, strings.Replace(first, "apply once", "other text", 1)); err == nil {
		t.Fatal("idempotency conflict was accepted")
	}
	dismiss := `{"sessionKey":"logical","sessionId":"physical","inputIds":["one","two"]}`
	var activeErr *activePendingInputError
	if _, err := call("alice", methods.MethodChatPendingInputsDismiss, dismiss); !errors.As(err, &activeErr) {
		t.Fatalf("active dismissal: %v", err)
	}
	drained := turn.SteeringDrain(ctx)
	if len(drained) != 1 || !strings.Contains(drained[0].Content, "apply once") {
		t.Fatalf("drain: %+v", drained)
	}
	if extra := turn.SteeringDrain(ctx); len(extra) != 0 {
		t.Fatalf("duplicate drain: %+v", extra)
	}
	second := strings.Replace(strings.Replace(first, `"one"`, `"two"`, 1), "apply once", "recover later", 1)
	if _, err := call("alice", methods.MethodSessionsSteerActive, second); err != nil {
		t.Fatal(err)
	}
	closeRun()
	// A successor and a freshly initialized active-run registry see the same
	// durable receipts. Neither may replay a predecessor's targeted input.
	runs = newChatAbortRegistry()
	s.runs, h.deps.chatCancels = runs, runs
	var successor agent.Turn
	defer s.bind(ctx, &successor, key, id, "r1", "main")()
	if out := successor.SteeringDrain(ctx); len(out) != 0 {
		t.Fatalf("steering fell through to successor: %+v", out)
	}
	lookup := `{"sessionKey":"logical","inputId":"two"}`
	if out, err := call("bob", methods.MethodChatPendingInputsOwn, lookup); err != nil || out["text"] != nil {
		t.Fatalf("foreign lookup: %v %v", out, err)
	}
	if out, err := call("alice", methods.MethodChatPendingInputsOwn, lookup); err != nil || out["text"] != "recover later" {
		t.Fatalf("owner recovery: %v %v", out, err)
	}
	if out, err := call("alice", methods.MethodChatPendingInputsDismiss, dismiss); err != nil || len(out["dismissedIds"].([]string)) != 1 {
		t.Fatalf("owner dismissal: %v %v", out, err)
	}
	if out, err := call("alice", methods.MethodChatPendingInputsOwn, lookup); err != nil || out["text"] != nil {
		t.Fatalf("dismissed lookup: %v %v", out, err)
	}
	third := strings.Replace(strings.Replace(first, `"one"`, `"three"`, 1), "apply once", "revoked while active", 1)
	if out, err := call("alice", methods.MethodSessionsSteerActive, third); err != nil || out["status"] != "accepted" {
		t.Fatalf("admit before revoke: %v %v", out, err)
	}
	if _, err := sharing.SetVisibility(ctx, key, sessioncoord.VisibilityDraft, sessioncoord.Actor{Subject: "bob"}); err != nil {
		t.Fatal(err)
	}
	if out := successor.SteeringDrain(ctx); len(out) != 0 {
		t.Fatalf("revoked input reached model: %+v", out)
	}
	lookup = strings.Replace(lookup, `"two"`, `"three"`, 1)
	if out, err := call("alice", methods.MethodChatPendingInputsOwn, lookup); err != nil || out["text"] != "revoked while active" {
		t.Fatalf("revoked owner recovery: %v %v", out, err)
	}
	if _, err := call("alice", methods.MethodChatPendingInputsOwn, `{"sessionKey":"logical","inputIds":["three"]}`); err != nil {
		t.Fatal(err)
	}
	if out, err := call("alice", methods.MethodChatPendingInputsOwn, lookup); err != nil || out["text"] != nil {
		t.Fatalf("own bulk dismissal: %v %v", out, err)
	}
	if err := sessions.Put(key, state.SessionEntry{SessionID: "rotated"}); err != nil {
		t.Fatal(err)
	}
	if _, err := call("alice", methods.MethodSessionsSteerActive, first); err == nil {
		t.Fatal("stale physical session accepted")
	}
}
