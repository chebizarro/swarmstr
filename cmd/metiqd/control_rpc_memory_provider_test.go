package main

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

	"metiq/internal/gateway/methods"
	"metiq/internal/gateway/protocol"
	"metiq/internal/gateway/userprofiles"
	gatewayws "metiq/internal/gateway/ws"
	"metiq/internal/memory"
	nostruntime "metiq/internal/nostr/runtime"
	"metiq/internal/store/state"
)

func TestMemoryProviderExactReferenceAndAuthority(t *testing.T) {
	store, err := memory.OpenIndex(filepath.Join(t.TempDir(), "index.json"))
	if err != nil {
		t.Fatal(err)
	}
	store.Add(state.MemoryDoc{MemoryID: "record", Text: "first\nsecond"})
	cfg := minimalOpenCfg()
	cfg.Agents = state.AgentsConfig{{ID: "main"}, {ID: "other"}}
	profiles := userprofiles.NewManager()
	for _, id := range []string{"one", "two"} {
		if _, err := profiles.EnsureForIdentity(id); err != nil {
			t.Fatal(err)
		}
	}
	h := newControlRPCHandler(controlRPCDeps{configState: newRuntimeConfigStore(cfg), memoryIndex: store, userProfiles: profiles})
	ctx := gatewayws.ContextWithControlPrincipal(context.Background(), gatewayws.ControlPrincipal{Authenticated: true, Role: "operator", PubKey: "one", Scopes: []string{protocol.MethodScopeOperatorAdmin, protocol.MethodScopeOperatorRead}})
	call := func(ctx context.Context, params string) (map[string]any, error) {
		out, err := h.handleMemoryProvider(ctx, nostruntime.ControlRPCInbound{Params: json.RawMessage(params)}, methods.MethodMemoryGet)
		if err != nil {
			return nil, err
		}
		return out.Result.(map[string]any), nil
	}
	valid := `{"agentId":"main","reference":{"providerId":"metiq","id":"record"},"from":2,"lines":1}`
	out, err := call(ctx, valid)
	if err != nil || out["text"] != "second" || out["providerId"] != "metiq" || out["version"] != 2 {
		t.Fatalf("lookup: %v %v", out, err)
	}
	for _, raw := range []string{
		`{"agentId":"main","reference":{"providerId":"foreign","id":"record"}}`,
		`{"agentId":"other","reference":{"providerId":"metiq","id":"record"}}`,
		`{"agentId":"main","reference":{"providerId":"metiq","id":"record","revision":"stale"}}`,
		`{"agentId":"main","reference":{"providerId":"metiq","id":"record","fragment":"unknown"}}`,
	} {
		if out, err = call(ctx, raw); err != nil || out["status"] != "not_found" {
			t.Fatalf("lookup %s: %v %v", raw, out, err)
		}
	}
	for _, bad := range []context.Context{
		context.Background(),
		gatewayws.ContextWithControlPrincipal(context.Background(), gatewayws.ControlPrincipal{Authenticated: true, Role: "operator", PubKey: "one", Scopes: []string{protocol.MethodScopeOperatorRead}}),
	} {
		if _, err := call(bad, valid); err == nil {
			t.Fatal("unauthorized memory read")
		}
	}
}
