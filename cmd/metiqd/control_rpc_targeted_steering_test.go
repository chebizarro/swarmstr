package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"metiq/internal/agent"
	"metiq/internal/gateway/methods"
	"metiq/internal/gateway/protocol"
	"metiq/internal/gateway/sessioncoord"
	"metiq/internal/gateway/userprofiles"
	gatewayws "metiq/internal/gateway/ws"
	nostruntime "metiq/internal/nostr/runtime"
	"metiq/internal/store/state"
	"metiq/pkg/metiqclient"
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

// Exercise the terminal's target/submit sequence over the real v4 socket,
// including DeviceAuth and the profile gate. The bound turn needs no provider
// or relay: its drain is the same handoff used by the active turn runner.
func TestGatewayTerminalSteeringRequiresSignedInProfile(t *testing.T) {
	capture := desktopCaptureAt(t, os.Getenv("METIQ_DESKTOP_STEERING_CAPTURE"), strings.NewReplacer())
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	signer := bootstrapFixtureSigner(72)
	pub, err := signer.PublicKey(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cfg := minimalOpenCfg()
	cfg.Control.RequireAuth = true
	cfg.Control.Admins = []state.ControlAdmin{{
		PubKey:  protocol.DeviceIDFromRawPublicKey(pub),
		Methods: []string{methods.MethodUsersSelf, methods.MethodSessionsSteerTarget, methods.MethodSessionsSteerActive},
	}}
	if capture != nil {
		cfg.Control.Admins[0].Methods = append(cfg.Control.Admins[0].Methods, methods.MethodChatSteerNow)
	}
	cfg.Extra = map[string]any{"gateway": map[string]any{"sessionControl": map[string]any{"steeringEnabled": true}}}
	config := newRuntimeConfigStore(cfg)
	docs := newParityDocs()
	sessions, err := state.NewSessionStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := sessions.Put("logical", state.SessionEntry{SessionID: "physical"}); err != nil {
		t.Fatal(err)
	}
	if _, err := docs.PutSession(ctx, "logical", state.SessionDoc{SessionID: "logical"}); err != nil {
		t.Fatal(err)
	}
	runs := newChatAbortRegistry()
	sharing := sessioncoord.New(docs, sessions)
	steering := targetedSteering{runs: runs, docs: docs, sessions: sessions, sharing: sharing, config: config}
	var turn agent.Turn
	defer steering.bind(ctx, &turn, "logical", "physical", "live-run", "main")()
	h := newControlRPCHandler(controlRPCDeps{docsRepo: docs, configState: config, userProfiles: userprofiles.NewManager(), sessionStore: sessions, sessionCoordinator: sharing, chatCancels: runs})
	names := gatewayWSMethods(cfg)
	rt, err := gatewayws.Start(ctx, gatewayws.RuntimeOptions{
		Addr: "127.0.0.1:0", Token: "shared-local-secret",
		Methods: names, MethodDescriptors: methods.MethodDescriptors(names),
		ValidateDeviceToken:  gatewayDeviceTokenValidator(config),
		RedeemBootstrapToken: gatewayBootstrapRedeemer(config, docs),
		HandleRequest:        gatewayWSControlHandler(h.Handle),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := rt.Shutdown(ctx); err != nil {
			t.Error(err)
		}
	}()
	f := bootstrapFixture{ctx: ctx, url: "ws://" + rt.Addr() + "/ws", config: config, docs: docs}
	scopes := []string{protocol.MethodScopeOperatorRead, protocol.MethodScopeOperatorWrite}
	issuer, err := f.dial(signer, []string{
		protocol.MethodScopeOperatorAdmin, protocol.MethodScopeOperatorRead, protocol.MethodScopeOperatorWrite,
	}, metiqclient.Credentials{Token: "shared-local-secret"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer issuer.Close()
	code := f.issue(t, issuer, scopes...)
	var token string
	paired, err := f.dial(signer, scopes, metiqclient.Credentials{BootstrapToken: code}, func(_ context.Context, value string) error {
		token = value
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	paired.Close()
	if token == "" {
		t.Fatal("missing paired device credential")
	}
	client, err := f.dial(signer, scopes, metiqclient.Credentials{DeviceToken: token}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	targetParams := json.RawMessage(`{"sessionKey":"logical"}`)
	submit := json.RawMessage(`{"sessionKey":"logical","sessionId":"physical","runId":"live-run","idempotencyKey":"input","message":"steer this turn"}`)
	for method, params := range map[string]json.RawMessage{
		methods.MethodSessionsSteerTarget: targetParams,
		methods.MethodSessionsSteerActive: submit,
	} {
		_, err := client.Call(ctx, method, params)
		var rejected *metiqclient.GatewayError
		if !errors.As(err, &rejected) || !strings.Contains(rejected.Message, "a signed-in operator profile is required") {
			t.Fatalf("%s without profile: %v", method, err)
		}
	}
	if got := turn.SteeringDrain(ctx); len(got) != 0 {
		t.Fatalf("denied input reached the turn: %v", got)
	}

	if _, err := client.Call(ctx, methods.MethodUsersSelf, json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	var target struct {
		Target struct{ SessionID, RunID string }
	}
	raw, err := client.Call(ctx, methods.MethodSessionsSteerTarget, targetParams)
	if err != nil || json.Unmarshal(raw, &target) != nil || target.Target.SessionID != "physical" || target.Target.RunID != "live-run" {
		t.Fatalf("steering target: %s, %v", raw, err)
	}
	if capture != nil {
		capture.record(methods.MethodSessionsSteerTarget, targetParams, raw, nil)
	}
	submit, err = json.Marshal(map[string]string{
		"sessionKey": "logical", "sessionId": target.Target.SessionID, "runId": target.Target.RunID,
		"idempotencyKey": "input", "message": "steer this turn",
	})
	if err != nil {
		t.Fatal(err)
	}
	var receipt struct {
		Status           string
		ReceiptPersisted bool
	}
	raw, err = client.Call(ctx, methods.MethodSessionsSteerActive, submit)
	if err != nil || json.Unmarshal(raw, &receipt) != nil || receipt.Status != "accepted" || !receipt.ReceiptPersisted {
		t.Fatalf("steering receipt: %s, %v", raw, err)
	}
	if capture != nil {
		capture.record(methods.MethodSessionsSteerActive, submit, raw, nil)
		for _, params := range []json.RawMessage{
			json.RawMessage(`{"sessionKey":"logical","sessionId":"physical","runId":"input","retryQueued":true}`),
			json.RawMessage(`{"sessionKey":"logical","sessionId":"stale","runId":"input","retryQueued":true}`),
		} {
			out, err := client.Call(ctx, methods.MethodChatSteerNow, params)
			var rejection *metiqclient.GatewayError
			if err != nil && !errors.As(err, &rejection) {
				t.Fatal(err)
			}
			capture.record(methods.MethodChatSteerNow, params, out, rejection)
		}
	}
	if got := turn.SteeringDrain(ctx); len(got) != 1 || !strings.Contains(got[0].Content, "steer this turn") {
		t.Fatalf("turn drain: %v", got)
	}
}
