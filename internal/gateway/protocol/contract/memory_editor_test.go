package contract_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"metiq/internal/gateway/methods"
	"metiq/internal/gateway/protocol"
	"metiq/internal/gateway/ws"
	"metiq/internal/policy"
)

func TestMemoryEditorSchemaAndDescriptors(t *testing.T) {
	for _, tc := range []struct {
		name, scope, valid string
		invalid            []string
	}{
		{methods.MethodMemoryList, protocol.MethodScopeOperatorRead, `{"agentId":"main","scopes":["agent"],"types":["fact"],"tags":["tag"],"order":"recent","limit":200,"cursor":"next"}`,
			[]string{`{"order":"invalid"}`, `{"order":null}`, `{"history":true}`, `{"limit":0}`, `{"limit":201}`, `{"tags":[null]}`, `{"agentId":null}`}},
		{methods.MethodMemoryGet, protocol.MethodScopeOperatorRead, `{"agentId":"main","reference":{"providerId":"metiq","id":"old"},"from":2,"lines":1,"history":true}`,
			[]string{`{"reference":{"providerId":"metiq","id":"old"},"history":null}`, `{"reference":{"providerId":"metiq","id":"old","source":"x"}}`, `{"reference":{"providerId":"metiq","id":"old"},"History":true}`, `{"history":true}`}},
		{methods.MethodMemoryPut, protocol.MethodScopeOperatorAdmin, `{"agentId":"main","id":"old","text":"changed","type":"fact","scope":"agent","subject":"","tags":[],"confidence":0,"pinned":false,"durable":true}`,
			[]string{`{"text":"x","source":{"kind":"manual"}}`, `{"text":"x","scope":null}`, `{"text":" "}`, `{"pinned":true}`, `{"text":"x","AgentId":"main"}`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			descriptor := methods.MethodDescriptor(tc.name)
			if descriptor.Scope != tc.scope || descriptor.ControlPlaneWrite || methods.ControlMethodReplayPolicy(tc.name) != methods.ControlReplayNone ||
				policy.IsSensitiveControlMethod(tc.name) != (tc.name == methods.MethodMemoryPut) {
				t.Fatalf("wrong gateway policy: %+v", descriptor)
			}
			schema := loadSchema(t, "Request")
			frame := func(raw string) protocol.RequestFrame {
				return protocol.RequestFrame{Type: "req", ID: "1", Method: tc.name, Params: json.RawMessage(raw)}
			}
			decode := func(raw string) error {
				if tc.name == methods.MethodMemoryPut {
					_, err := methods.DecodeMemoryPutParams(json.RawMessage(raw))
					return err
				}
				if tc.name == methods.MethodMemoryGet {
					_, err := methods.DecodeMemoryProviderParams(tc.name, json.RawMessage(raw))
					return err
				}
				_, err := methods.DecodeMemoryListParams(json.RawMessage(raw))
				return err
			}
			accepts(t, schema, frame(tc.valid))
			if err := decode(tc.valid); err != nil {
				t.Fatal(err)
			}
			for _, raw := range tc.invalid {
				var wire map[string]any
				b, err := json.Marshal(frame(raw))
				if err != nil {
					t.Fatal(err)
				}
				if err := json.Unmarshal(b, &wire); err != nil {
					t.Fatal(err)
				}
				if schema.Validate(wire) == nil || decode(raw) == nil {
					t.Errorf("invalid request accepted: %s", raw)
				}
			}
		})
	}
	rec := methods.MemoryRecordSummary{
		ID: "v2", LineageID: "l1", Type: "fact", Scope: "agent", Subject: "note", Summary: "changed",
		Tags: []string{}, UpdatedAt: time.Unix(1, 0).UTC(),
		Reference: methods.MemoryReference{ProviderID: "metiq", ID: "v2", Revision: strings.Repeat("a", 64)},
	}
	accepts(t, loadSchema(t, "MemoryListResult"), methods.MemoryListResult{Records: []methods.MemoryRecordSummary{rec}, NextCursor: "cursor", Truncated: true})
	detail := methods.MemoryPutResult{Record: methods.MemoryRecordDetail{MemoryRecordSummary: rec, Confidence: .75, SourceKind: "manual", Origin: "owner"}, PreviousID: "v1"}
	accepts(t, loadSchema(t, "MemoryPutResult"), detail)
	compatible := loadSchema(t, "MemoryPutCompatibleResult")
	accepts(t, compatible, detail)
	accepts(t, compatible, map[string]any{"record": rec, "previousId": "v1"})
	accepts(t, loadSchema(t, "MemoryGetResult"), map[string]any{"version": 2, "agentId": "main", "providerId": "metiq", "status": "ok", "reference": rec.Reference, "text": "line", "from": 2, "lines": 1})
	accepts(t, loadSchema(t, "MemoryGetResult"), map[string]any{"version": 2, "agentId": "main", "providerId": "metiq", "status": "not_found"})
	accepts(t, loadSchema(t, "Event"), protocol.EventFrame{Type: "event", Event: ws.EventCanvasDeleted, Payload: json.RawMessage(`{"id":"canvas"}`)})
}
