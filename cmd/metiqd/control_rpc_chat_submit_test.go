package main

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"metiq/internal/agent"
	"metiq/internal/gateway/chatsubmit"
	"metiq/internal/gateway/methods"
	"metiq/internal/gateway/protocol"
	gatewayws "metiq/internal/gateway/ws"
	nostruntime "metiq/internal/nostr/runtime"
	"metiq/internal/store/state"
	"metiq/pkg/metiqclient"
)

const submitTestID = "00000000-0000-4000-8000-000000000001"

var errSubmitInterrupted = errors.New("injected interruption")

type submitFixture struct {
	t        *testing.T
	ctx      context.Context
	h        controlRPCHandler
	dir      string
	wg       sync.WaitGroup
	started  chan string
	launches atomic.Int32
}

func newSubmitFixture(t *testing.T) *submitFixture {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	f := &submitFixture{t: t, ctx: ctx, dir: t.TempDir(), started: make(chan string, 8)}
	backend := newTestStore()
	docs := state.NewDocsRepository(backend, "author")
	if _, err := docs.PutSession(ctx, "session", state.SessionDoc{SessionID: "session"}); err != nil {
		t.Fatal(err)
	}
	f.h = newControlRPCHandler(controlRPCDeps{docsRepo: docs, transcriptRepo: state.NewTranscriptRepository(backend, "author"), agentRuntime: runtimeFunc(func(ctx context.Context, _ agent.Turn) (agent.TurnResult, error) {
		f.launches.Add(1)
		f.started <- agent.RunIDFromContext(ctx)
		return agent.TurnResult{Text: "done"}, nil
	}), configState: newRuntimeConfigStore(minimalOpenCfg())})
	previous := controlServices
	controlServices = &daemonServices{lifecycleCtx: ctx, agentRunWG: &f.wg}
	t.Cleanup(func() {
		cancel()
		f.wg.Wait()
		controlServices = previous
		if f.h.deps.chatReceipts != nil {
			f.h.deps.chatReceipts.Close()
		}
	})
	f.restart()
	return f
}

// Discard the daemon's receipt connection, active runs and job registry. The
// transcript adapter is a retained fixture; the receipt ledger uses real disk.
func (f *submitFixture) restart() {
	f.t.Helper()
	f.wg.Wait()
	if prior := f.h.deps.chatReceipts; prior != nil {
		if err := prior.Close(); err != nil {
			f.t.Fatal(err)
		}
	}
	store, err := chatsubmit.Open(f.dir, 100)
	if err != nil {
		f.t.Fatal(err)
	}
	f.h.deps.chatReceipts = store
	f.h.deps.chatCancels = newChatAbortRegistry()
	f.h.deps.agentJobs = newAgentJobRegistry()
	f.h.deps.chatSubmitBarrier = nil
}

func submitPrincipal(ctx context.Context, subject, credential string) context.Context {
	return gatewayws.ContextWithControlPrincipal(ctx, gatewayws.ControlPrincipal{
		Authenticated: true, Role: "operator", Method: "device-token", Subject: subject, DeviceCredentialID: credential, ScopesEnforced: true, Scopes: []string{"operator.write"},
	})
}
func submitCall(h controlRPCHandler, ctx context.Context, method string, params any) (methods.ChatSubmitReceipt, error) {
	raw, _ := json.Marshal(params)
	got, err := h.Handle(ctx, nostruntime.ControlRPCInbound{Method: method, Params: raw, Authenticated: true})
	if err != nil {
		return methods.ChatSubmitReceipt{}, err
	}
	return got.Result.(methods.ChatSubmitReceipt), nil
}
func submitReq(key, text, agentID string) methods.ChatSubmitRequest {
	return methods.ChatSubmitRequest{SessionKey: key, Text: text, AgentID: agentID, ClientMessageID: submitTestID}
}
func (f *submitFixture) submit(req methods.ChatSubmitRequest) (methods.ChatSubmitReceipt, error) {
	return submitCall(f.h, submitPrincipal(f.ctx, "alice", "original"), methods.MethodChatSubmit, req)
}
func (f *submitFixture) status(subject, credential string) (methods.ChatSubmitReceipt, error) {
	return submitCall(f.h, submitPrincipal(f.ctx, subject, credential), methods.MethodChatSubmitStatus, methods.ChatSubmitStatusRequest{ClientMessageID: submitTestID})
}
func (f *submitFixture) wait(ch <-chan struct{}) {
	f.t.Helper()
	select {
	case <-ch:
	case <-f.ctx.Done():
		f.t.Fatal(f.ctx.Err())
	}
}
func (f *submitFixture) runID() string {
	f.t.Helper()
	select {
	case id := <-f.started:
		return id
	case <-f.ctx.Done():
		f.t.Fatal(f.ctx.Err())
		return ""
	}
}

func TestChatSubmitConcurrentDuplicate(t *testing.T) {
	f := newSubmitFixture(t)
	claimed, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var first methods.ChatSubmitReceipt
	var firstErr error
	f.h.deps.chatSubmitBarrier = func(stage chatSubmitStage) error {
		if stage == submitAfterClaim {
			close(claimed)
			select {
			case <-release:
			case <-f.ctx.Done():
				return f.ctx.Err()
			}
		}
		return nil
	}
	go func() { defer close(done); first, firstErr = f.submit(submitReq("session", " hello ", "MAIN")) }()
	defer func() { close(release); <-done }()
	f.wait(claimed)
	dup, err := f.submit(submitReq("session", "hello", "main"))
	if err != nil || dup.State != "unknown" || f.launches.Load() != 0 {
		t.Fatalf("concurrent duplicate: %+v %v", dup, err)
	}
	release <- struct{}{}
	f.wait(done)
	if firstErr != nil || first.State != "accepted" || first.RunID != f.runID() {
		t.Fatalf("first: %+v %v", first, firstErr)
	}
	f.restart()
	dup, err = f.submit(submitReq("session", "hello", "main"))
	if err != nil || dup != first || f.launches.Load() != 1 {
		t.Fatalf("restart duplicate: %+v %v; original %+v", dup, err, first)
	}
	entry, err := f.h.deps.transcriptRepo.GetEntry(f.ctx, "session", "turn:"+first.RunID+":user")
	if err != nil || entry.Meta["client_message_id"] != submitTestID || entry.Meta["run_id"] != first.RunID {
		t.Fatalf("correlation: %+v %v", entry, err)
	}
}

func TestChatSubmitPayloadConflict(t *testing.T) {
	f := newSubmitFixture(t)
	r, err := f.submit(submitReq("session", "hello", "main"))
	if err != nil || r.State != "accepted" {
		t.Fatalf("submit: %+v %v", r, err)
	}
	for _, req := range []methods.ChatSubmitRequest{submitReq("session", "changed", "main"), submitReq("other", "hello", "main"), submitReq("session", "hello", "other")} {
		if _, err := f.submit(req); !errors.Is(err, chatsubmit.ErrConflict) {
			t.Fatalf("request did not conflict: %+v %v", req, err)
		}
	}
	f.wg.Wait()
	if f.launches.Load() != 1 {
		t.Fatalf("launches = %d", f.launches.Load())
	}
}

func TestChatSubmitCrashAfterClaim(t *testing.T) {
	for _, tc := range []struct {
		stage  chatSubmitStage
		want   string
		launch bool
	}{
		{submitBeforeClaim, "notFound", false}, {submitAfterClaim, "unknown", false}, {submitAfterLaunch, "accepted", true}, {submitBeforeReply, "accepted", true},
	} {
		t.Run(string(tc.stage), func(t *testing.T) {
			f := newSubmitFixture(t)
			var run string
			f.h.deps.chatSubmitBarrier = func(stage chatSubmitStage) error {
				if stage != tc.stage {
					return nil
				}
				// For the post-launch, pre-settlement fault, wait for a positive transcript
				// commit (provider entry happens after transcript persistence).
				if tc.launch {
					run = f.runID()
				}
				return errSubmitInterrupted
			}
			if _, err := f.submit(submitReq("session", "hello", "")); !errors.Is(err, errSubmitInterrupted) {
				t.Fatalf("fault not reached: %v", err)
			}
			f.restart()
			r, err := f.status("alice", "replacement")
			if err != nil || r.State != tc.want || r.RunID != run {
				t.Fatalf("restarted status: %+v %v", r, err)
			}
			if tc.want != "notFound" {
				dup, err := f.submit(submitReq("session", "hello", ""))
				if err != nil || dup != r {
					t.Fatalf("duplicate after restart: %+v %v", dup, err)
				}
			}
			f.wg.Wait()
			if (tc.launch && f.launches.Load() != 1) || (!tc.launch && f.launches.Load() != 0) {
				t.Fatalf("unexpected launches: %d", f.launches.Load())
			}
		})
	}
}

type interruptedSubmitTranscript struct {
	state.NostrStateStore
	beforeCommit chan struct{}
}

func (s interruptedSubmitTranscript) PutReplaceable(ctx context.Context, _ state.Address, _ string, _ [][]string) (state.Event, error) {
	close(s.beforeCommit)
	<-ctx.Done()
	return state.Event{}, ctx.Err()
}

func TestChatSubmitCrashAfterLaunchWithoutEvidence(t *testing.T) {
	f := newSubmitFixture(t)
	ctx, cancel := context.WithCancel(f.ctx)
	defer cancel()
	controlServices.lifecycleCtx = ctx
	backend := interruptedSubmitTranscript{NostrStateStore: newTestStore(), beforeCommit: make(chan struct{})}
	f.h.deps.transcriptRepo = state.NewTranscriptRepository(backend, "author")
	f.h.deps.chatSubmitBarrier = func(stage chatSubmitStage) error {
		if stage != submitAfterLaunch {
			return nil
		}
		f.wait(backend.beforeCommit)
		cancel()
		return errSubmitInterrupted
	}
	if _, err := f.submit(submitReq("session", "hello", "")); !errors.Is(err, errSubmitInterrupted) {
		t.Fatalf("fault not reached: %v", err)
	}
	f.restart()
	got, err := f.status("alice", "rotated")
	if err != nil || got.State != "unknown" || got.RunID != "" {
		t.Fatalf("no positive evidence: %+v %v", got, err)
	}
	dup, err := f.submit(submitReq("session", "hello", ""))
	if err != nil || dup != got || f.launches.Load() != 0 {
		t.Fatalf("restart duplicate: %+v %v", dup, err)
	}
}

func TestChatSubmitReceiptOwner(t *testing.T) {
	f := newSubmitFixture(t)
	r, err := f.submit(submitReq("session", "hello", ""))
	if err != nil || r.State != "accepted" {
		t.Fatalf("submit: %+v %v", r, err)
	}
	if other, err := f.status("bob", "original"); err != nil || other.State != "notFound" || other.SessionKey != "" || other.RunID != "" {
		t.Fatalf("other principal: %+v %v", other, err)
	}
	if rotated, err := f.status("alice", "rotated"); err != nil || rotated != r {
		t.Fatalf("rotated credential: %+v %v", rotated, err)
	}
	if _, err := submitCall(f.h, f.ctx, methods.MethodChatSubmitStatus, methods.ChatSubmitStatusRequest{ClientMessageID: submitTestID}); err == nil {
		t.Fatal("unpaired status allowed")
	}
	if _, err := f.h.deps.docsRepo.PutSessionSharing(f.ctx, "session", state.SessionSharingDoc{SessionID: "session", OwnerSubject: "bob", Visibility: "draft"}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.status("alice", "rotated"); err == nil {
		t.Fatal("status bypassed current ACL")
	}
	if _, err := f.submit(submitReq("session", "hello", "")); !errors.Is(err, errSubmitSessionDenied) {
		t.Fatalf("duplicate bypassed current ACL: %v", err)
	}
	if _, err := f.submit(submitReq("other", "hello", "")); !errors.Is(err, errSubmitSessionDenied) {
		t.Fatalf("conflict disclosed the original target after access loss: %v", err)
	}
}

func TestChatSubmitRevokedAfterLaunchDoesNotReturnDefinitiveFailure(t *testing.T) {
	f := newSubmitFixture(t)
	f.h.deps.chatSubmitBarrier = func(stage chatSubmitStage) error {
		if stage == submitBeforeReply {
			f.runID() // Observe the runtime start before revoking access.
			_, err := f.h.deps.docsRepo.PutSessionSharing(f.ctx, "session", state.SessionSharingDoc{SessionID: "session", OwnerSubject: "bob", Visibility: "draft"})
			return err
		}
		return nil
	}
	_, err := f.submit(submitReq("session", "hello", ""))
	if mapped := mapGatewayWSError(err); mapped == nil || mapped.Code != protocol.ErrorCodeUnavailable || f.launches.Load() != 1 {
		t.Fatalf("expected an admitted turn and an indeterminate RPC reply, got %v (launches %d)", err, f.launches.Load())
	}
}

func TestChatSubmitRevokedBeforeLaunchSettlesRejection(t *testing.T) {
	f := newSubmitFixture(t)
	f.h.deps.chatSubmitBarrier = func(stage chatSubmitStage) error {
		if stage == submitAfterClaim {
			_, err := f.h.deps.docsRepo.PutSessionSharing(f.ctx, "session", state.SessionSharingDoc{SessionID: "session", OwnerSubject: "bob", Visibility: "draft"})
			return err
		}
		return nil
	}
	if _, err := f.submit(submitReq("session", "hello", "")); !errors.Is(err, errSubmitSessionDenied) {
		t.Fatalf("revoked submit: %v", err)
	}
	if _, err := f.h.deps.docsRepo.PutSessionSharing(f.ctx, "session", state.SessionSharingDoc{SessionID: "session", OwnerSubject: "bob", Visibility: "read-only"}); err != nil {
		t.Fatal(err)
	}
	r, err := f.status("alice", "rotated")
	if err != nil || r.State != "rejected" || r.Reason != "session_access_denied" || f.launches.Load() != 0 {
		t.Fatalf("read-only operator could not read their definitive rejection: %+v %v", r, err)
	}
}

func TestChatSubmitPairedGatewayScopes(t *testing.T) {
	f := newSubmitFixture(t)
	names := gatewayWSMethods(minimalOpenCfg())
	rt, err := gatewayws.Start(f.ctx, gatewayws.RuntimeOptions{
		Addr: "127.0.0.1:0", Methods: names, MethodDescriptors: methods.MethodDescriptors(names),
		ValidateDeviceToken: func(_ protocol.ConnectParams, token string) gatewayws.DeviceTokenDecision {
			var scope string
			switch token {
			case "write-token":
				scope = protocol.MethodScopeOperatorWrite
			case "read-token":
				scope = protocol.MethodScopeOperatorRead
			default:
				return gatewayws.DeviceTokenDecision{Code: "DEVICE_AUTH_TOKEN_MISMATCH"}
			}
			return gatewayws.DeviceTokenDecision{OK: true, Role: "operator", Subject: "alice", CredentialID: token, Scopes: []string{scope}}
		},
		HandleRequest: gatewayWSControlHandler(f.h.Handle),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Shutdown(f.ctx)
	fixture := bootstrapFixture{ctx: f.ctx, url: "ws://" + rt.Addr() + "/ws"}
	signer := bootstrapFixtureSigner(36)
	writer, err := fixture.dial(signer, []string{protocol.MethodScopeOperatorWrite}, metiqclient.Credentials{DeviceToken: "write-token"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	for _, method := range []string{methods.MethodChatSubmit, methods.MethodChatSubmitStatus} {
		if !slices.Contains(writer.Features().Methods, method) {
			t.Fatalf("not advertised: %s", method)
		}
	}
	params, _ := json.Marshal(submitReq("session", "hello", ""))
	accepted, err := writer.Call(f.ctx, methods.MethodChatSubmit, params)
	if err != nil {
		t.Fatal(err)
	}
	var want methods.ChatSubmitReceipt
	if err := json.Unmarshal(accepted, &want); err != nil || want.State != "accepted" || want.RunID == "" {
		t.Fatalf("submit: %s %v", accepted, err)
	}
	reader, err := fixture.dial(signer, []string{protocol.MethodScopeOperatorRead}, metiqclient.Credentials{DeviceToken: "read-token"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	if _, err := reader.Call(f.ctx, methods.MethodChatSubmit, params); err == nil {
		t.Fatal("read-only operator could submit")
	}
	params, _ = json.Marshal(methods.ChatSubmitStatusRequest{ClientMessageID: submitTestID})
	status, err := reader.Call(f.ctx, methods.MethodChatSubmitStatus, params)
	if err != nil {
		t.Fatal(err)
	}
	var got methods.ChatSubmitReceipt
	if err := json.Unmarshal(status, &got); err != nil || got != want {
		t.Fatalf("status: %s %v", status, err)
	}
}

func TestChatSubmitDefinitiveRejections(t *testing.T) {
	for _, tc := range []struct{ key, agent, reason string }{{"missing", "", "session_not_found"}, {"session", "other", "agent_mismatch"}} {
		t.Run(tc.reason, func(t *testing.T) {
			f := newSubmitFixture(t)
			r, err := f.submit(submitReq(tc.key, "hello", tc.agent))
			if err != nil || r.State != "rejected" || r.RunID != "" || r.Reason != tc.reason {
				t.Fatalf("rejection: %+v %v", r, err)
			}
			f.restart()
			got, err := f.status("alice", "original")
			if err != nil || got != r || f.launches.Load() != 0 {
				t.Fatalf("retained rejection: %+v %v", got, err)
			}
		})
	}
}
