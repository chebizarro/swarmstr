package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"metiq/internal/diagnostics"
	"metiq/internal/gateway/methods"
	"metiq/internal/gateway/protocol"
	"metiq/internal/gateway/protocol/contractfixture"
	gatewayws "metiq/internal/gateway/ws"
	"metiq/internal/memory"
	nostruntime "metiq/internal/nostr/runtime"
	"metiq/internal/store/state"
	"metiq/pkg/metiqclient"
)

// An unknown or remote memory backend must not be touched by this report.
// Embedding the interface makes accidental calls fail immediately.
type doctorMemoryStore = memory.Store

type doctorRemoteMemory struct{ doctorMemoryStore }

func TestDoctorSanitizesOutput(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cfg := state.ConfigDoc{
		Relays:    state.RelayPolicy{Read: []string{"wss://relay.invalid/path?secret=relay-canary"}, Write: []string{"wss://relay.invalid/path?secret=relay-canary"}},
		Providers: state.ProvidersConfig{"provider-canary": {Enabled: true, APIKey: "key-canary", BaseURL: "https://provider.invalid/token-canary"}},
		Extra:     map[string]any{"extra-canary": "private-config"},
	}
	path := filepath.Join(t.TempDir(), "custom-bootstrap-path-canary.json")
	if err := os.WriteFile(path, []byte(`{"private_key":"bootstrap-canary","admin_token":"admin-canary"}`), 0600); err != nil {
		t.Fatal(err)
	}
	h := newControlRPCHandler(controlRPCDeps{bootstrapPath: path, configState: newRuntimeConfigStore(cfg), memoryIndex: doctorRemoteMemory{}})
	// A read-only or internal/Nostr request cannot bypass the gateway boundary.
	for _, in := range []nostruntime.ControlRPCInbound{
		{Method: methods.MethodDiagnosticsDoctor, Internal: true},
		{Method: methods.MethodDiagnosticsDoctor, Authenticated: true, EventID: "event"},
	} {
		if _, err := h.Handle(ctx, in); err == nil {
			t.Fatal("non-gateway doctor call accepted")
		}
	}

	names := gatewayWSMethods(cfg)
	rt, err := gatewayws.Start(ctx, gatewayws.RuntimeOptions{
		Addr: "127.0.0.1:0", Path: "/ws", Token: "synthetic", Methods: names, MethodDescriptors: methods.MethodDescriptors(names),
		HandleRequest: func(reqCtx context.Context, frame protocol.RequestFrame) (any, *protocol.ErrorShape) {
			p, _ := gatewayws.PrincipalFromContext(reqCtx)
			res, err := h.Handle(reqCtx, gatewayControlRPCInbound(p, frame))
			if err != nil {
				return nil, mapGatewayWSError(err)
			}
			return res.Result, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	dial := func(scopes ...string) *metiqclient.Client {
		t.Helper()
		c, err := metiqclient.Dial(ctx, metiqclient.Options{
			Endpoint: "ws://" + rt.Addr() + "/ws", Client: metiqclient.ClientMetadata{ID: "doctor-fixture", Version: "test", Mode: "cli", Platform: "test"},
			Role: "operator", Scopes: scopes, DeviceSigner: bootstrapFixtureSigner(42),
			Credentials: func(context.Context) (metiqclient.Credentials, error) {
				return metiqclient.Credentials{Token: "synthetic"}, nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		return c
	}
	reader := dial(protocol.MethodScopeOperatorRead)
	if _, err := reader.Call(ctx, methods.MethodDiagnosticsDoctor, json.RawMessage(`{}`)); err == nil {
		t.Fatal("operator.read could call doctor")
	}
	admin := dial(protocol.MethodScopeOperatorRead, protocol.MethodScopeOperatorAdmin)
	descriptor := methods.MethodDescriptor(methods.MethodDiagnosticsDoctor)
	if !slices.Contains(admin.Features().Methods, methods.MethodDiagnosticsDoctor) || descriptor.Scope != protocol.MethodScopeOperatorAdmin ||
		descriptor.ControlPlaneWrite || methods.ControlMethodReplayPolicy(methods.MethodDiagnosticsDoctor) != methods.ControlReplayNone {
		t.Fatal("wrong doctor advertisement, authorization, or replay policy")
	}
	list, err := admin.Call(ctx, methods.MethodSupportedMethods, json.RawMessage(`{}`))
	if err != nil || !strings.Contains(string(list), `"diagnostics.doctor"`) {
		t.Fatalf("supported methods omit doctor: %v", err)
	}
	raw, err := admin.Call(ctx, methods.MethodDiagnosticsDoctor, json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "canary") || strings.Contains(string(raw), "invalid") {
		t.Fatal("doctor leaked a source value")
	}
	schema, err := contractfixture.Schema("DiagnosticsDoctorResult")
	if err != nil {
		t.Fatal(err)
	}
	var wire any
	if err := json.Unmarshal(raw, &wire); err != nil {
		t.Fatal(err)
	}
	if err := schema.Validate(wire); err != nil {
		t.Fatal(err)
	}
	var report diagnostics.DoctorReport
	if err := json.Unmarshal(raw, &report); err != nil {
		t.Fatal(err)
	}
	want := map[string]diagnostics.Status{"admin": diagnostics.Unavailable, "bootstrap": diagnostics.Pass, "memory": diagnostics.Unavailable, "relays": diagnostics.Pass}
	if len(report.Checks) != len(want) {
		t.Fatalf("unexpected check count: %d", len(report.Checks))
	}
	for _, check := range report.Checks {
		if check.Status != want[check.ID] {
			t.Fatalf("unexpected doctor check: %+v", check)
		}
		delete(want, check.ID)
	}
	if _, err := admin.Call(ctx, methods.MethodDiagnosticsDoctor, json.RawMessage(`{"repair":true}`)); err == nil {
		t.Fatal("doctor accepted repair options")
	}
}
