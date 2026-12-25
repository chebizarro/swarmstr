package contract_test

import (
	"encoding/json"
	"slices"
	"testing"

	"metiq/internal/gateway/methods"
	"metiq/internal/gateway/protocol"
	"metiq/internal/policy"
)

func TestSubagentsGatewayContract(t *testing.T) {
	for method, scope := range map[string]string{
		methods.MethodSubagentsList:  protocol.MethodScopeOperatorRead,
		methods.MethodSubagentsSteer: protocol.MethodScopeOperatorWrite,
		methods.MethodSubagentsStop:  protocol.MethodScopeOperatorWrite,
	} {
		d := methods.MethodDescriptor(method)
		if d.Scope != scope || d.ControlPlaneWrite || methods.ControlMethodReplayPolicy(method) != methods.ControlReplayNone ||
			!slices.Contains(methods.SupportedMethods(), method) || policy.IsSensitiveControlMethod(method) != (scope == protocol.MethodScopeOperatorWrite) {
			t.Fatalf("%s wrong scope, write classification, registry or replay policy: %+v", method, d)
		}
	}
	schema := loadSchema(t, "")
	for _, tc := range []struct {
		method, params string
		valid          bool
	}{
		{"subagents.list", `{"parent_session_id":"session"}`, true},
		{"subagents.list", `{"parent_session_id":""}`, false},
		{"subagents.steer", `{"parent_session_id":"session","run_id":"r","generation":1,"text":"hello","priority":"normal"}`, true},
		{"subagents.steer", `{"parent_session_id":"session","run_id":"r","generation":1,"text":"hello"}`, true},
		{"subagents.steer", `{"parent_session_id":"session","run_id":"r","generation":1,"text":"hello","priority":"unknown"}`, false},
		{"subagents.steer", `{"parent_session_id":"session","run_id":"r","generation":1,"text":""}`, false},
		{"subagents.stop", `{"parent_session_id":"session","run_id":"r","generation":1}`, true},
		{"subagents.stop", `{"parent_session_id":"session","run_id":"r","generation":0}`, false},
		{"subagents.stop", `{"parent_session_id":"session","run_id":"r","generation":1,"text":"x"}`, false},
	} {
		raw := json.RawMessage(tc.params)
		var params any
		if err := json.Unmarshal(raw, &params); err != nil {
			t.Fatal(err)
		}
		schemaErr := schema.Validate(map[string]any{"type": "req", "id": "test", "method": tc.method, "params": params})
		var decodeErr error
		switch tc.method {
		case methods.MethodSubagentsList:
			_, decodeErr = methods.DecodeSubagentsListParams(raw)
		case methods.MethodSubagentsSteer:
			_, decodeErr = methods.DecodeSubagentsSteerParams(raw)
		case methods.MethodSubagentsStop:
			_, decodeErr = methods.DecodeSubagentsStopParams(raw)
		}
		if (schemaErr == nil) != tc.valid || (decodeErr == nil) != tc.valid {
			t.Errorf("%s %s: schema=%v decoder=%v", tc.method, tc.params, schemaErr, decodeErr)
		}
	}
}
