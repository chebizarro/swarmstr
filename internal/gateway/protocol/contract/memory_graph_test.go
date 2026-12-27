package contract_test

import (
	"encoding/json"
	"slices"
	"testing"

	"metiq/internal/gateway/methods"
	"metiq/internal/gateway/protocol"
	"metiq/internal/policy"
)

func TestMemoryGraphMethodContract(t *testing.T) {
	wrapper := func(method string, raw json.RawMessage) error {
		switch method {
		case methods.MethodMemoryRecordForget:
			_, err := methods.DecodeMemoryRecordForgetParams(raw)
			return err
		case methods.MethodMemoryGraphGet:
			_, err := methods.DecodeMemoryGraphParams(raw)
			return err
		case methods.MethodMemoryLinkEvidence:
			_, err := methods.DecodeMemoryLinkEvidenceParams(raw)
			return err
		case methods.MethodMemoryLinkPut:
			_, err := methods.DecodeMemoryLinkPutParams(raw)
			return err
		case methods.MethodMemoryEnrichmentRetry:
			_, err := methods.DecodeMemoryEnrichmentRetryParams(raw)
			return err
		case methods.MethodMemoryLinkRemove:
			_, err := methods.DecodeMemoryLinkRemoveParams(raw)
			return err
		default:
			_, err := methods.DecodeMemoryEntityResolveParams(raw)
			return err
		}
	}
	schema := loadSchema(t, "Request")
	for _, tc := range []struct {
		name      string
		good, bad []string
	}{
		{methods.MethodMemoryRecordForget, []string{`{"id":"version"}`, `{"id":"version","agentId":"main","expectedRevision":"r1"}`}, []string{`{}`, `{"id":" "}`, `{"id":"version","expectedRevision":null}`, `{"id":"version","lineageId":"wrong"}`}},
		{methods.MethodMemoryGraphGet, []string{`{}`, `{"root":{"kind":"record","id":"id"},"history":true,"cursor":"next","limit":1}`, `{"depth":3,"includeProposed":true,"linkTypes":["mentions"]}`}, []string{`{"root":null}`, `{"root":{"kind":"entity","id":"e"},"history":true}`, `{"root":{"kind":"record","id":"id"},"history":true,"tags":[]}`, `{"depth":4}`, `{"limit":201}`, `{"root":{"kind":"record","id":"id","sessionId":"private"}}`}},
		{methods.MethodMemoryLinkEvidence, []string{`{"linkId":"link"}`, `{"agentId":"main","linkId":"link","includeProposed":true,"cursor":"next","limit":200}`}, []string{`{}`, `{"linkId":" "}`, `{"linkId":null}`, `{"linkId":"link","cursor":null}`, `{"linkId":"link","limit":0}`, `{"linkId":"link","limit":201}`, `{"linkId":"link","actor":"admin"}`}},
		{methods.MethodMemoryLinkPut, []string{`{"sourceId":"a","targetId":"b","type":"related_to"}`, `{"id":"link","expectedRevision":"old","review":"active"}`}, []string{`{"sourceId":"a","targetId":"b","type":"mentions"}`, `{"id":"link","expectedRevision":null}`, `{"id":"link","expectedRevision":"old","sourceId":"source"}`, `{"sourceId":"a","targetId":"b","type":"supports","review":"active"}`}},
		{methods.MethodMemoryLinkRemove, []string{`{"id":"link","expectedRevision":"old"}`}, []string{`{"id":"link"}`, `{"id":"link","expectedRevision":"old","force":true}`}},
		{methods.MethodMemoryEnrichmentRetry, []string{`{"versionId":"version","agentId":"main"}`, `{"versionId":"version"}`}, []string{`{}`, `{"versionId":" "}`, `{"versionId":"line\nbreak"}`, `{"versionId":"version","force":true}`, `{"versionId":"version","agentId":null}`}},
		{methods.MethodMemoryEntityResolve, []string{`{"operation":"undo","decisionId":"old"}`, `{"operation":"merge","targetEntityId":"e","assignments":[{"mentionId":"m","expectedRevision":"r"}]}`, `{"operation":"split","assignments":[{"mentionId":"m","expectedRevision":"r"}]}`}, []string{`{"operation":"undo","decisionId":"old","assignments":[]}`, `{"operation":"merge","assignments":[{"mentionId":"m","expectedRevision":"r"}]}`, `{"operation":"split","assignments":[{"mentionId":"m","expectedRevision":"r","kind":"person"}]}`, `{"operation":"split","assignments":[null]}`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			admin := tc.name != methods.MethodMemoryGraphGet && tc.name != methods.MethodMemoryLinkEvidence
			want := protocol.MethodScopeOperatorRead
			if admin {
				want = protocol.MethodScopeOperatorAdmin
			}
			d := methods.MethodDescriptor(tc.name)
			if !slices.Contains(methods.WithMemoryEditorMethods(nil), tc.name) || slices.Contains(methods.SupportedMethods(), tc.name) || d.Scope != want || d.ControlPlaneWrite ||
				methods.ControlMethodReplayPolicy(tc.name) != methods.ControlReplayNone || policy.IsSensitiveControlMethod(tc.name) != admin {
				t.Fatalf("incorrect method registration: %+v", d)
			}
			frame := func(raw string) protocol.RequestFrame {
				return protocol.RequestFrame{Type: "req", ID: "1", Method: tc.name, Params: json.RawMessage(raw)}
			}
			for _, raw := range tc.good {
				accepts(t, schema, frame(raw))
				if err := wrapper(tc.name, json.RawMessage(raw)); err != nil {
					t.Fatal(err)
				}
			}
			for _, raw := range tc.bad {
				wire, _ := json.Marshal(frame(raw))
				var value any
				_ = json.Unmarshal(wire, &value)
				if schema.Validate(value) == nil || wrapper(tc.name, json.RawMessage(raw)) == nil {
					t.Errorf("accepted %s", raw)
				}
			}
		})
	}
	source, target := methods.MemoryGraphRef{Kind: "lineage", ID: "a"}, methods.MemoryGraphRef{Kind: "entity", ID: "e"}
	edge := methods.MemoryGraphEdge{ID: "m", Revision: "r", Source: source, Target: target, Type: "mentions", State: "active", Confidence: 1, Provenance: methods.MemoryEdgeProvenance{Kind: "model", Actor: "system:fixture", Evidence: []string{"v"}, EvidenceCount: 1}}
	accepts(t, loadSchema(t, "MemoryGraphResult"), methods.MemoryGraphResult{Nodes: []methods.MemoryGraphNode{{MemoryGraphRef: source}, {MemoryGraphRef: target}}, Edges: []methods.MemoryGraphEdge{edge}})
	evidence := loadSchema(t, "MemoryLinkEvidenceResult")
	accepts(t, evidence, methods.MemoryLinkEvidenceResult{Items: []methods.MemoryLinkEvidenceItem{}})
	accepts(t, evidence, methods.MemoryLinkEvidenceResult{Items: []methods.MemoryLinkEvidenceItem{{VersionID: "v", RecordID: "v", Role: "support"}}, NextCursor: "next"})
	accepts(t, loadSchema(t, "MemoryLinkPutResult"), methods.MemoryLinkPutResult{Edge: edge})
	accepts(t, loadSchema(t, "MemoryLinkRemoveResult"), methods.MemoryLinkRemoveResult{ID: "link", Revision: "old", Removed: true})
	accepts(t, loadSchema(t, "MemoryEnrichmentRetryResult"), methods.MemoryEnrichmentRetryResult{Requeued: true})
	accepts(t, loadSchema(t, "MemoryEntityResolveResult"), methods.MemoryEntityResolveResult{DecisionID: "decision", Changed: 1})
}
