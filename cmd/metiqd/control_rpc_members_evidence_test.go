package main

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"metiq/internal/gateway/methods"
	"metiq/internal/gateway/protocol"
	"metiq/internal/gateway/sessioncoord"
	nostruntime "metiq/internal/nostr/runtime"
	"metiq/internal/store/state"
)

func TestAdvertisedMembershipEvidenceDispatchWithScopes(t *testing.T) {
	const method = methods.MethodSessionMembersListEvidence
	if !slices.Contains(methods.SupportedMethods(), method) || methods.MethodDescriptor(method).Scope != protocol.MethodScopeOperatorRead {
		t.Fatal("membership evidence is not advertised with operator.read")
	}
	ctx := context.Background()
	repo := newParityDocs()
	if _, err := repo.PutSession(ctx, "session", state.SessionDoc{SessionID: "session"}); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.PutSessionSharing(ctx, "session", state.SessionSharingDoc{SessionID: "session", OwnerSubject: "alice", Members: []state.SessionMemberEntry{
		{IdentityID: "bob", AddedBy: "alice", AddedAtMS: 42},
		{IdentityID: "carol", AddedBy: "local-operator", AddedAtMS: 43},
	}}); err != nil {
		t.Fatal(err)
	}
	handler := newControlRPCHandler(controlRPCDeps{docsRepo: repo, sessionCoordinator: sessioncoord.New(repo, nil), configState: newRuntimeConfigStore(minimalOpenCfg())})
	call := func(c context.Context, who, agent string) (nostruntime.ControlRPCResult, error) {
		return handler.Handle(c, nostruntime.ControlRPCInbound{Method: method, Params: json.RawMessage(`{"sessionKey":"session","agentId":"` + agent + `"}`), FromPubKey: who, Authenticated: who != ""})
	}
	alice := principalCtx(ctx, "alice", protocol.MethodScopeOperatorRead)
	result, err := call(alice, "alice", "main")
	if err != nil {
		t.Fatal(err)
	}
	evidence := result.Result.(sessioncoord.MembersListEvidenceResult)
	if evidence.Role != "owner" || len(evidence.Members) != 2 || evidence.Members[0].AddedBy != "alice" || evidence.Members[1].AddedByState != "unknown" || evidence.Members[1].AddedBy != "" {
		t.Fatalf("unexpected evidence: %#v", evidence)
	}
	bob := principalCtx(ctx, "bob", protocol.MethodScopeOperatorRead)
	if _, err := call(bob, "bob", "main"); !errors.Is(err, sessioncoord.ErrForbidden) {
		t.Fatalf("member access: %v", err)
	}
	if _, err := call(ctx, "", "main"); err == nil {
		t.Fatal("anonymous evidence request succeeded")
	}
	if _, err := call(alice, "alice", "wrong"); err == nil {
		t.Fatal("incorrect agent selector succeeded")
	}
}
