package main

import (
	"reflect"
	"testing"

	"metiq/internal/gateway/methods"
	"metiq/internal/gateway/protocol"
)

func TestMemoryRecordForgetOverWebSocket(t *testing.T) {
	for _, backend := range []string{"sqlite", "json-fts"} {
		t.Run(backend, func(t *testing.T) {
			f := startGraphDaemon(t, backend, 0)
			admin := f.dial(protocol.MethodScopeOperatorAdmin)
			reader := f.dial(protocol.MethodScopeOperatorRead)
			const forget = methods.MethodMemoryRecordForget

			put := func(id, text string) methods.MemoryRecordDetail {
				req := map[string]string{"agentId": "main", "text": text}
				if id != "" {
					req["id"] = id
				}
				return graphPayload[methods.MemoryPutResult](t, admin.call(methods.MethodMemoryPut, req)).Record
			}
			get := func(ref methods.MemoryReference, history bool) string {
				return graphPayload[struct{ Status string }](t, admin.call(methods.MethodMemoryGet,
					map[string]any{"agentId": "main", "reference": ref, "history": history})).Status
			}

			old := put("", "original")
			prior := put(old.ID, "retained history")
			head := put(prior.ID, "current memory")
			private := f.record("other-agent", "other")
			if denied := reader.call(forget, map[string]string{"agentId": "main", "id": head.ID}); denied.OK {
				t.Fatal("operator.read was allowed to forget")
			}
			hidden := admin.call(forget, map[string]string{"agentId": "main", "id": private.ID, "expectedRevision": "wrong"})
			unknown := admin.call(forget, map[string]string{"agentId": "main", "id": "unknown", "expectedRevision": "wrong"})
			graphErrorCode(t, hidden, "MEMORY_NOT_FOUND")
			graphErrorCode(t, unknown, "MEMORY_NOT_FOUND")
			if !reflect.DeepEqual(hidden.Error, unknown.Error) {
				t.Fatal("hidden and unknown errors differ")
			}
			for _, req := range []map[string]any{{"agentId": "main", "id": head.ID, "force": true}, {"agentId": "main", "id": head.ID, "expectedRevision": nil}} {
				if admin.call(forget, req).OK {
					t.Fatalf("accepted invalid request: %v", req)
				}
			}
			if stale := admin.call(forget, map[string]string{"agentId": "main", "id": head.ID, "expectedRevision": "wrong"}); stale.OK {
				t.Fatal("stale revision was accepted")
			}
			if get(head.Reference, false) != "ok" || get(prior.Reference, true) != "ok" {
				t.Fatal("rejected request changed memory")
			}

			historical := graphPayload[methods.MemoryRecordForgetResult](t, admin.call(forget,
				map[string]string{"agentId": "main", "id": old.ID, "expectedRevision": old.Reference.Revision}))
			if historical != (methods.MemoryRecordForgetResult{ID: old.ID, LineageID: head.LineageID}) ||
				get(old.Reference, true) != "not_found" || get(prior.Reference, true) != "ok" || get(head.Reference, false) != "ok" {
				t.Fatalf("historical forget changed the lineage: %+v", historical)
			}
			current := graphPayload[methods.MemoryRecordForgetResult](t, admin.call(forget,
				map[string]string{"agentId": "main", "id": head.ID, "expectedRevision": head.Reference.Revision}))
			if current != (methods.MemoryRecordForgetResult{ID: head.ID, LineageID: head.LineageID, LineageForgotten: true}) ||
				get(head.Reference, false) != "not_found" || get(head.Reference, true) != "not_found" || get(prior.Reference, true) != "not_found" {
				t.Fatalf("head forget did not retire the lineage: %+v", current)
			}
			graphErrorCode(t, admin.call(forget, map[string]string{"agentId": "main", "id": head.ID}), "MEMORY_NOT_FOUND")
			other := graphPayload[methods.MemoryRecordForgetResult](t, admin.call(forget, map[string]string{"agentId": "other", "id": private.ID}))
			if !other.LineageForgotten || other.LineageID != private.LineageID {
				t.Fatalf("agent selector did not target the other lineage: %+v", other)
			}
		})
	}
}
