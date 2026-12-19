package main

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"metiq/internal/gateway/methods"
	"metiq/internal/gateway/protocol"
	gatewayws "metiq/internal/gateway/ws"
	nostruntime "metiq/internal/nostr/runtime"
	"metiq/internal/store/state"
)

// Signal when the waiter reaches its cancellable select; no timing assumption.
type observedWaitContext struct {
	context.Context
	waiting chan struct{}
}

func (c observedWaitContext) Done() <-chan struct{} {
	select {
	case c.waiting <- struct{}{}:
	default:
	}
	return c.Context.Done()
}

func TestNodeScopeUpgradeWaitCancels(t *testing.T) {
	ctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	cfg := minimalOpenCfg()
	deviceID := "paired-device"
	cfg.Control.Admins = []state.ControlAdmin{
		{PubKey: deviceID, Methods: []string{methods.MethodDeviceScopesRequestUpgrade, methods.MethodDeviceScopesWaitUpgrade, methods.MethodDevicePairApprove}},
		{PubKey: "other", Methods: []string{methods.MethodDeviceScopesWaitUpgrade}},
		{PubKey: "admin", Methods: []string{methods.MethodDevicePairApprove}},
	}
	scopes := []string{protocol.MethodScopeOperatorRead}
	token := map[string]any{"token": "test-credential", "scopes": scopes}
	paired := map[string]any{"device_id": deviceID, "tokens": map[string]any{"operator": token}}
	cfg.Extra = map[string]any{"pairing": map[string]any{"device_paired": []map[string]any{paired}}}
	repo := newParityDocs()
	cfgState := newRuntimeConfigStore(cfg)
	h := controlRPCHandler{deps: controlRPCDeps{docsRepo: repo, configState: cfgState}}
	principal := gatewayws.ControlPrincipal{Authenticated: true, Role: "operator", Method: "device-token", PubKey: deviceID, Subject: deviceID, Scopes: scopes, ScopesEnforced: true, DeviceCredentialID: deviceCredentialID("test-credential")}
	call := func(ctx context.Context, p gatewayws.ControlPrincipal, method string, params string) (nostruntime.ControlRPCResult, error) {
		return h.Handle(gatewayws.ContextWithControlPrincipal(ctx, p), nostruntime.ControlRPCInbound{Method: method, Params: json.RawMessage(params), FromPubKey: p.Subject, Authenticated: true})
	}
	request, err := call(ctx, principal, methods.MethodDeviceScopesRequestUpgrade, `{"scopes":["operator.read","operator.write"]}`)
	if err != nil {
		t.Fatal(err)
	}
	id := request.Result.(map[string]any)["requestId"].(string)
	params := `{"requestId":"` + id + `"}`
	if _, err := call(ctx, principal, methods.MethodDevicePairApprove, params); err == nil {
		t.Fatal("same device approved its upgrade")
	}
	other := principal
	other.Subject, other.PubKey = "other", "other"
	if _, err := call(ctx, other, methods.MethodDeviceScopesWaitUpgrade, params); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("foreign request: %v", err)
	}
	waitingCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	waiting := make(chan struct{}, 1)
	done := make(chan error, 1)
	go func() {
		_, err := call(observedWaitContext{waitingCtx, waiting}, principal, methods.MethodDeviceScopesWaitUpgrade, params)
		done <- err
	}()
	select {
	case <-waiting:
	case <-ctx.Done():
		t.Fatal("wait did not park")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("wait did not cancel")
	}
	current := operatorDeviceToken(pairedOperatorDevice(pairingData(cfgState.Get()), deviceID))
	if len(getStringSlice(current, "scopes")) != 1 {
		t.Fatal("cancelled wait granted scopes")
	}
	admin := gatewayws.ControlPrincipal{Authenticated: true, Role: "operator", Subject: "admin", ScopesEnforced: true, Scopes: []string{protocol.MethodScopeOperatorAdmin, protocol.MethodScopeOperatorPairing}}
	if _, err := call(ctx, admin, methods.MethodDevicePairApprove, params); err != nil {
		t.Fatal(err)
	}
	approved, err := call(ctx, principal, methods.MethodDeviceScopesWaitUpgrade, params)
	if err != nil {
		t.Fatal(err)
	}
	result := approved.Result.(map[string]any)
	if result["status"] != "approved" || result["deviceToken"] == nil || result["deviceToken"] == "test-credential" || len(result["scopes"].([]string)) != 2 {
		t.Fatalf("unexpected approved receipt: %#v", result)
	}
}
