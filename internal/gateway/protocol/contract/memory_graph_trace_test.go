package contract_test

import (
	"testing"

	"metiq/internal/gateway/methods"
	"metiq/internal/gateway/protocol"
	"metiq/internal/gateway/protocol/contractfixture"
	"metiq/internal/gateway/ws"
)

func TestFrozenMemoryGraphTraceSchema(t *testing.T) {
	replies := map[string]string{
		methods.MethodMemoryGet:              "MemoryGetResult",
		methods.MethodMemoryList:             "MemoryListResult",
		methods.MethodMemoryRecordForget:     "MemoryRecordForgetResult",
		methods.MethodMemoryPut:              "MemoryPutResult",
		methods.MethodMemoryGraphGet:         "MemoryGraphResult",
		methods.MethodMemoryLinkEvidence:     "MemoryLinkEvidenceResult",
		methods.MethodMemoryLinkPut:          "MemoryLinkPutResult",
		methods.MethodMemoryLinkRemove:       "MemoryLinkRemoveResult",
		methods.MethodMemoryEntityResolve:    "MemoryEntityResolveResult",
		methods.MethodMemoryEnrichmentRetry:  "MemoryEnrichmentRetryResult",
		methods.MethodMemorySyncStatus:       "MemorySyncStatusResult",
		methods.MethodMemorySyncRetry:        "MemorySyncRetryResult",
		methods.MethodMemorySyncConnectStart: "MemorySyncConnectStartResult",
		methods.MethodMemorySyncDisconnect:   "MemorySyncDisconnectResult",
		methods.MethodMemorySyncPairStart:    "MemorySyncPairStartResult",
		methods.MethodMemorySyncPairAccept:   "MemorySyncPairAcceptResult",
		methods.MethodMemorySyncPairConfirm:  "MemorySyncPairConfirmResult",
		methods.MethodMemorySyncDevicesList:  "MemorySyncDevicesListResult",
	}
	raw, err := contractfixture.MemoryGraphTrace()
	if err != nil {
		t.Fatal(err)
	}
	server, _ := parseTrace(t, raw)
	requestSchema, eventSchema := loadSchema(t, "Request"), loadSchema(t, "Event")
	success, pushed := map[string]bool{}, map[string]bool{}
	for _, steps := range server {
		methodsByID := map[string]string{}
		for _, s := range steps {
			switch s.Op {
			case "expect":
				methodsByID[s.ID] = s.Method
				if replies[s.Method] != "" {
					accepts(t, requestSchema, protocol.RequestFrame{Type: "req", ID: s.ID, Method: s.Method, Params: s.Params})
				}
			case "reply":
				method := methodsByID[s.ID]
				if def := replies[method]; def != "" && s.Error == "" {
					accepts(t, loadSchema(t, def), s.Payload)
					success[method] = true
				}
			case "push":
				accepts(t, eventSchema, map[string]any{"type": "event", "event": s.Event, "payload": s.Payload})
				pushed[s.Event] = true
			}
		}
	}
	for method := range replies {
		if !success[method] {
			t.Errorf("missing successful exchange for %s", method)
		}
	}
	for _, event := range []string{ws.EventMemoryChanged, ws.EventMemorySyncPairing} {
		if !pushed[event] {
			t.Errorf("missing event %s", event)
		}
	}
}
