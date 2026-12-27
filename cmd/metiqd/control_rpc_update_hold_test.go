package main

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"

	"metiq/internal/gateway/methods"
	"metiq/internal/gateway/protocol"
	gatewayws "metiq/internal/gateway/ws"
	"metiq/internal/installer"
	nostruntime "metiq/internal/nostr/runtime"
	"metiq/internal/policy"
	"metiq/internal/store/state"
	"metiq/pkg/metiqclient"
)

func TestUpdateHoldRequiresGatewayAdminAndPersists(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	cfg := state.ConfigDoc{}
	h := newControlRPCHandler(controlRPCDeps{configState: newRuntimeConfigStore(cfg)})
	method := methods.MethodUpdateHold
	for _, in := range []nostruntime.ControlRPCInbound{
		{Method: method, Internal: true, Params: json.RawMessage(`{"held":true}`)},
		{Method: method, Authenticated: true, EventID: "relay-event", Params: json.RawMessage(`{"held":true}`)},
	} {
		if _, err := h.Handle(ctx, in); err == nil {
			t.Fatal("non-gateway write accepted")
		}
	}
	names := gatewayWSMethods(cfg)
	rt, err := gatewayws.Start(ctx, gatewayws.RuntimeOptions{
		Addr: "127.0.0.1:0", Path: "/ws", Token: "test-update-hold", Methods: names, MethodDescriptors: methods.MethodDescriptors(names),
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
	dial := func(scope string) *metiqclient.Client {
		t.Helper()
		c, err := metiqclient.Dial(ctx, metiqclient.Options{
			Endpoint: "ws://" + rt.Addr() + "/ws",
			Client:   metiqclient.ClientMetadata{ID: "update-hold-fixture", Version: "test", Mode: "cli", Platform: "test"},
			Role:     "operator", Scopes: []string{scope}, DeviceSigner: bootstrapFixtureSigner(41),
			Credentials: func(context.Context) (metiqclient.Credentials, error) {
				return metiqclient.Credentials{Token: "test-update-hold"}, nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		return c
	}
	reader := dial(protocol.MethodScopeOperatorRead)
	if _, err := reader.Call(ctx, method, json.RawMessage(`{"held":true}`)); err == nil {
		t.Fatal("reader changed hold")
	}
	admin := dial(protocol.MethodScopeOperatorAdmin)
	d := methods.MethodDescriptor(method)
	if d.Scope != protocol.MethodScopeOperatorAdmin || !d.ControlPlaneWrite || !slices.Contains(admin.Features().Methods, method) ||
		!policy.IsSensitiveControlMethod(method) || methods.ControlMethodReplayPolicy(method) != methods.ControlReplayNone {
		t.Fatal("wrong hold registry or policy")
	}
	for _, raw := range []string{`{}`, `{"held":null}`, `{"held":true,"held":false}`, `{"Held":true}`, `{"held":true,"other":1}`} {
		if _, err := admin.Call(ctx, method, json.RawMessage(raw)); err == nil {
			t.Fatalf("accepted %s", raw)
		}
	}
	for _, held := range []bool{true, false} {
		params, _ := json.Marshal(map[string]bool{"held": held})
		raw, err := admin.Call(ctx, method, params)
		if err != nil {
			t.Fatal(err)
		}
		var response map[string]bool
		if err := json.Unmarshal(raw, &response); err != nil || len(response) != 1 || response["held"] != held {
			t.Fatalf("unexpected receipt: %s: %v", raw, err)
		}
		if got, err := installer.Hold(home); err != nil || got != held {
			t.Fatalf("persisted held=%v: %v", got, err)
		}
	}
}
