package contract_test

import (
	"encoding/json"
	"testing"
	"time"

	"metiq/internal/gateway/methods"
	"metiq/internal/gateway/protocol"
	"metiq/internal/policy"
)

func TestMemorySyncSchemaAndPolicy(t *testing.T) {
	schema := loadSchema(t, "Request")
	cases := []struct {
		method, scope, params string
		reject                []string
	}{
		{methods.MethodMemorySyncStatus, protocol.MethodScopeOperatorRead, `{}`, []string{`null`, `{"relay":"wss://relay.example"}`}},
		{methods.MethodMemorySyncRetry, protocol.MethodScopeOperatorAdmin, `{"relay":"wss://relay.example"}`, []string{`null`, `{"relay":null}`, `{"relay":""}`, `{"permanent":true}`}},
	}
	for _, tc := range cases {
		d := methods.MethodDescriptor(tc.method)
		if d.Scope != tc.scope || d.ControlPlaneWrite || methods.ControlMethodReplayPolicy(tc.method) != methods.ControlReplayNone || policy.IsSensitiveControlMethod(tc.method) != (tc.method == methods.MethodMemorySyncRetry) {
			t.Fatalf("incorrect memory sync policy for %s: %+v", tc.method, d)
		}
		frame := map[string]any{"type": "req", "id": "1", "method": tc.method}
		var valid any
		if err := json.Unmarshal([]byte(tc.params), &valid); err != nil {
			t.Fatal(err)
		}
		frame["params"] = valid
		accepts(t, schema, frame)
		if _, err := methods.DecodeMemorySyncParams(tc.method, json.RawMessage(tc.params)); err != nil {
			t.Fatal(err)
		}
		for _, raw := range tc.reject {
			var params any
			if err := json.Unmarshal([]byte(raw), &params); err != nil {
				t.Fatal(err)
			}
			frame["params"] = params
			if schema.Validate(frame) == nil {
				t.Errorf("schema accepted %s %s", tc.method, raw)
			}
			if _, err := methods.DecodeMemorySyncParams(tc.method, json.RawMessage(raw)); err == nil {
				t.Errorf("decoder accepted %s %s", tc.method, raw)
			}
		}
	}
	accepts(t, loadSchema(t, "MemorySyncRetryResult"), map[string]int{"relays": 1})
	accepts(t, loadSchema(t, "MemorySyncStatusResult"), methods.MemorySyncStatus{Enabled: true, KeyHolder: "local", CanDerive: true, Relays: []methods.MemorySyncRelayStatus{{URL: "ws://localhost:6000", Connected: true, Authenticated: true, Incomplete: true}}})
	now, reachable := time.Now().UTC(), false
	next := now.Add(time.Minute)
	accepts(t, loadSchema(t, "MemorySyncStatusResult"), methods.MemorySyncStatus{Enabled: true, KeyHolder: "remote", SignerReachable: &reachable, SignerLastReply: &now, SignerNextResend: &next, Signer: 2, Unverified: 1, Sealed: 1, Reason: "signer_unreachable", Relays: []methods.MemorySyncRelayStatus{}})
}
