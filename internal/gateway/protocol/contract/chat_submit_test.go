package contract_test

import (
	"encoding/json"
	"slices"
	"testing"

	"metiq/internal/gateway/methods"
	"metiq/internal/gateway/protocol"
)

func TestChatSubmitContract(t *testing.T) {
	const id = "00000000-0000-4000-8000-000000000001"
	frame := loadSchema(t, "")
	for method, scope := range map[string]string{methods.MethodChatSubmit: protocol.MethodScopeOperatorWrite, methods.MethodChatSubmitStatus: protocol.MethodScopeOperatorRead} {
		d := methods.MethodDescriptor(method)
		if d.Scope != scope || d.ControlPlaneWrite || methods.ControlMethodReplayPolicy(method) != methods.ControlReplayNone || !slices.Contains(methods.SupportedMethods(), method) {
			t.Fatalf("descriptor or replay policy: %+v", d)
		}
	}
	for _, tc := range []struct {
		method, params string
		valid          bool
	}{
		{methods.MethodChatSubmit, `{"sessionKey":"s","text":"hi","clientMessageId":"` + id + `"}`, true},
		{methods.MethodChatSubmit, `{"sessionKey":"s","text":"hi","clientMessageId":"` + id + `","attachments":[]}`, false},
		{methods.MethodChatSubmit, `{"sessionKey":"s","text":"hi","clientMessageId":"00000000-0000-4000-8000-00000000000A"}`, false},
		{methods.MethodChatSubmitStatus, `{"clientMessageId":"` + id + `"}`, true},
		{methods.MethodChatSubmitStatus, `{"clientMessageId":"` + id + `","sessionKey":"s"}`, false},
	} {
		var params any
		if err := json.Unmarshal([]byte(tc.params), &params); err != nil {
			t.Fatal(err)
		}
		schemaErr := frame.Validate(map[string]any{"type": "req", "id": "chat", "method": tc.method, "params": params})
		var decodeErr error
		if tc.method == methods.MethodChatSubmit {
			_, decodeErr = methods.DecodeChatSubmitParams(json.RawMessage(tc.params))
		} else {
			_, decodeErr = methods.DecodeChatSubmitStatusParams(json.RawMessage(tc.params))
		}
		if (schemaErr == nil) != tc.valid || (decodeErr == nil) != tc.valid {
			t.Fatalf("%s %s schema=%v decoder=%v", tc.method, tc.params, schemaErr, decodeErr)
		}
	}
	receipts := loadSchema(t, "ChatSubmitReceipt")
	for _, r := range []methods.ChatSubmitReceipt{
		{ClientMessageID: id, State: "accepted", SessionKey: "s", RunID: "run"},
		{ClientMessageID: id, State: "rejected", SessionKey: "s", Reason: "agent_mismatch"},
		{ClientMessageID: id, State: "unknown", SessionKey: "s"},
		{ClientMessageID: id, State: "notFound"},
	} {
		accepts(t, receipts, r)
	}
	if err := receipts.Validate(map[string]any{"clientMessageId": id, "state": "accepted", "sessionKey": "s"}); err == nil {
		t.Fatal("accepted without run ID")
	}
}
