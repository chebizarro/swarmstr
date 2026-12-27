package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"metiq/internal/daemonservice"
	"metiq/internal/gateway/protocol"
	"metiq/internal/gateway/userprofiles"
	gatewayws "metiq/internal/gateway/ws"
	"metiq/internal/memory"
	"metiq/internal/store/state"
	"metiq/internal/workspace"
)

func TestMemoryMutationOwnerAndProjectPartition(t *testing.T) {
	const alice = "79be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798"
	const bob = "c6047f9441ed7d6d3045406e95c07cd85c778e4b8cef3ca7abac09b95c709ee5"
	profiles := userprofiles.NewManager()
	if _, err := profiles.EnsureForIdentity(alice); err != nil {
		t.Fatal(err)
	}
	admin := gatewayws.ControlPrincipal{Authenticated: true, Role: "operator", Subject: alice, Scopes: []string{protocol.MethodScopeOperatorAdmin}}
	ctx := context.Background()
	adminCtx := gatewayws.ContextWithControlPrincipal(ctx, admin)
	if got, err := resolveMemoryMutationOwner(adminCtx, profiles); got != alice || err != nil {
		t.Fatalf("sole resident = %q, %v", got, err)
	}
	if got, err := resolveMemoryMutationOwner(ctx, profiles); got != "" || err == nil {
		t.Fatal("unauthenticated ownership")
	}
	if _, err := profiles.EnsureForIdentity(bob); err != nil {
		t.Fatal(err)
	}
	for _, pubKey := range []string{"", "not-a-resident", "f9308a019258c31049344f85f89d5229b531c845836f99b08601f113bce036f9"} {
		p := admin
		p.PubKey = pubKey
		p.Method = "nip98"
		got, err := resolveMemoryMutationOwner(gatewayws.ContextWithControlPrincipal(ctx, p), profiles)
		var refused *memoryOwnerBindingError
		if got != "" || !errors.As(err, &refused) {
			t.Fatalf("admin with no resident match: %q, %v", got, err)
		}
	}
	for _, method := range []string{"trusted-proxy", "device-token"} {
		p := admin
		p.PubKey, p.Method = alice, method
		got, err := resolveMemoryMutationOwner(gatewayws.ContextWithControlPrincipal(ctx, p), profiles)
		var refused *memoryOwnerBindingError
		if got != "" || !errors.As(err, &refused) {
			t.Fatalf("%s identity mistaken for an authenticated pubkey: %q, %v", method, got, err)
		}
	}
	principal := gatewayws.ControlPrincipal{Authenticated: true, Role: "operator", Method: "nip98", PubKey: strings.ToUpper(bob), Subject: alice}
	residentCtx := gatewayws.ContextWithControlPrincipal(ctx, principal)
	project := t.TempDir()
	t.Setenv("METIQ_WORKSPACE", project)
	cfg := state.ConfigDoc{}
	scope := resolveMemoryScopeContext(residentCtx, cfg, nil, nil, "", "main", state.AgentMemoryScopeProject)
	if scope.WorkspaceDir != project {
		t.Fatalf("scope = %+v", scope)
	}
	// Only daemon configuration and the authenticated pubkey can contribute.
	scope.WorkspaceID = "caller value"
	stateDir := t.TempDir()
	registry := memory.NewWorkspaceIdentities(stateDir)
	h := newControlRPCHandler(controlRPCDeps{configState: newRuntimeConfigStore(cfg), userProfiles: profiles, services: &daemonServices{memoryWorkspaces: registry}})
	if _, err := h.resolveOwnedMemoryMutationPartition(adminCtx, scope); err == nil {
		t.Fatal("admin subject granted ownership")
	}
	if _, err := os.Stat(filepath.Join(stateDir, memory.WorkspaceIdentityFilename)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("refused mutation minted state: %v", err)
	}
	key, err := h.resolveOwnedMemoryMutationPartition(residentCtx, scope)
	if err != nil {
		t.Fatal(err)
	}
	id, err := registry.Resolve(workspace.ConfiguredMemoryWorkspaceForAgent(cfg, "main"))
	if want := `mg1:["project","` + bob + `","` + id + `"]`; key != want || err != nil || id == "" {
		t.Fatalf("key = %q; want %q (%v)", key, want, err)
	}
	t.Setenv("METIQ_WORKSPACE", project+string(os.PathSeparator))
	if got, err := h.resolveOwnedMemoryMutationPartition(residentCtx, scope); got != key || err != nil {
		t.Fatalf("alias partition = %q, %v", got, err)
	}
}

func TestMemoryWorkspaceRebindCommand(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	dir := daemonservice.StateDir(home)
	release, err := daemonservice.LockState(dir)
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	registry := memory.NewWorkspaceIdentities(dir)
	id, err := registry.Resolve(workspace.ConfiguredMemoryWorkspace{AgentID: "build", Path: root})
	if err != nil {
		release()
		t.Fatal(err)
	}
	moved := t.TempDir()
	args := []string{"--agent", "build", "--id", id, "--path", moved, "--reason", "moved"}
	err = rebindMemoryWorkspace(args)
	release()
	if err == nil {
		t.Fatal("offline rebind acquired a running daemon's state lock")
	}
	if err := rebindMemoryWorkspace(args); err != nil {
		t.Fatal(err)
	}
	release, err = daemonservice.LockState(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if got, err := registry.Resolve(workspace.ConfiguredMemoryWorkspace{AgentID: "build", Path: moved}); got != id || err != nil {
		t.Fatalf("rebound workspace = %q, %v", got, err)
	}
}
