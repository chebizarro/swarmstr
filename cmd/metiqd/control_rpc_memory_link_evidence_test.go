package main

import (
	"bytes"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"metiq/internal/gateway/methods"
	"metiq/internal/gateway/sessioncoord"
	"metiq/internal/memory"
)

func TestMemoryLinkEvidencePages(t *testing.T) {
	graphBackends(t, func(t *testing.T, backend string) {
		f := startGraphDaemon(t, backend, 4096)
		src, dst := f.record("source", "main"), f.record("target", "main")
		var input []memory.GraphEvidence
		var want []methods.MemoryLinkEvidenceItem
		for i := 0; i < 42; i++ {
			id := fmt.Sprintf("evidence-%02d-%s", i, strings.Repeat("x", 38))
			f.record(id, "main")
			for _, role := range []memory.EvidenceRole{memory.EvidenceSource, memory.EvidenceSupport} {
				if i != 0 && role == memory.EvidenceSource {
					continue
				}
				input = append(input, memory.GraphEvidence{RecordID: id, Role: role})
				want = append(want, methods.MemoryLinkEvidenceItem{VersionID: id, RecordID: id, Role: string(role)})
			}
		}
		// Storage normalizes order and deduplicates identical evidence tuples.
		input = append(input, input[0])
		slices.Reverse(input)
		f.link("many", src, dst, input)
		c := f.dial("operator.read")
		method := methods.MethodMemoryLinkEvidence
		q := map[string]any{"agentId": "main", "linkId": "many", "limit": 200}
		first := graphPayload[methods.MemoryLinkEvidenceResult](t, c.call(method, q))
		if len(first.Items) == 0 || len(first.Items) >= len(want) || first.NextCursor == "" {
			t.Fatalf("first page was not frame bounded: %d items", len(first.Items))
		}
		q["cursor"] = first.NextCursor
		other := f.dial("operator.read")
		graphErrorCode(t, other.call(method, q), "MEMORY_CURSOR_STALE")
		q["linkId"] = "another-link"
		graphErrorCode(t, c.call(method, q), "MEMORY_CURSOR_STALE")
		q["linkId"], q["limit"] = " many ", 3
		got := first.Items
		for i, next := 0, first.NextCursor; next != ""; i++ {
			if i >= len(want) {
				t.Fatal("cursor did not terminate")
			}
			q["cursor"] = next
			frame := c.call(method, q)
			page := graphPayload[methods.MemoryLinkEvidenceResult](t, frame)
			if len(page.Items) == 0 || len(page.Items) > 3 {
				t.Fatalf("wrong continuation size: %d", len(page.Items))
			}
			if page.NextCursor == "" && bytes.Contains(frame.Payload, []byte(`"nextCursor"`)) {
				t.Fatal("nextCursor was not omitted on final page")
			}
			got = append(got, page.Items...)
			next = page.NextCursor
		}
		if !slices.Equal(got, want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	})
}

func TestMemoryLinkEvidenceCursorAdmission(t *testing.T) {
	graphBackends(t, func(t *testing.T, backend string) {
		var advance atomic.Int64
		start := time.Unix(1800000000, 0)
		f := startGraphDaemon(t, backend, 0, func() time.Time { return start.Add(time.Duration(advance.Load())) })
		src, dst := f.record("source", "main"), f.record("target", "main")
		hidden := f.record("hidden", "other")
		session := f.sessionRecord("session-evidence", "evidence-session", f.owner)
		evidence := []memory.GraphEvidence{{RecordID: src.ID, Role: memory.EvidenceSupport}, {RecordID: session.ID, Role: memory.EvidenceSupport}}
		visible := f.link("visible", src, dst, evidence)
		f.link("hidden-evidence", src, dst, append(slices.Clone(evidence), memory.GraphEvidence{RecordID: hidden.ID, Role: memory.EvidenceSupport}))
		f.link("hidden-endpoint", src, hidden, evidence)
		c := f.dial("operator.read")
		method := methods.MethodMemoryLinkEvidence
		q := map[string]any{"agentId": "main", "linkId": "visible", "limit": 1}
		newCursor := func() string {
			t.Helper()
			p := graphPayload[methods.MemoryLinkEvidenceResult](t, c.call(method, q))
			if len(p.Items) != 1 || p.NextCursor == "" {
				t.Fatalf("expected admitted evidence and cursor: %+v", p)
			}
			return p.NextCursor
		}
		stale := func(cursor string) {
			t.Helper()
			graphErrorCode(t, c.call(method, map[string]any{"agentId": "main", "linkId": "visible", "cursor": cursor}), "MEMORY_CURSOR_STALE")
		}
		empty := func(link string) {
			t.Helper()
			frame := c.call(method, map[string]any{"agentId": "main", "linkId": link, "limit": 1})
			_ = graphPayload[methods.MemoryLinkEvidenceResult](t, frame)
			if !bytes.Equal(frame.Payload, []byte(`{"items":[]}`)) {
				t.Fatalf("miss disclosed hidden evidence or count: %s", frame.Payload)
			}
		}
		for _, id := range []string{"missing", "hidden-evidence", "hidden-endpoint"} {
			empty(id)
		}
		graphErrorCode(t, c.call(method, map[string]any{"agentId": "main", "linkId": "visible", "includeProposed": true}), "MEMORY_FORBIDDEN")
		evicted := newCursor()
		for i := 0; i < memoryRecentSnapshots; i++ {
			newCursor()
		}
		stale(evicted)
		expired := newCursor()
		advance.Store(int64(time.Minute))
		stale(expired)
		lost := newCursor()
		owner := func(subject string) {
			t.Helper()
			if _, err := f.handler.deps.sessionCoordinator.AssignOwner(f.ctx, "evidence-session", "human", subject, sessioncoord.Actor{Admin: true}); err != nil {
				t.Fatal(err)
			}
		}
		owner("someone-else")
		stale(lost)
		empty("visible")
		owner(f.owner)
		mutated := newCursor()
		admin := f.dial("operator.admin")
		_ = graphPayload[methods.MemoryLinkPutResult](t, admin.call(methods.MethodMemoryLinkPut, map[string]any{"agentId": "main", "id": visible.LinkID, "expectedRevision": visible.RevisionID, "confidence": 0.8}))
		stale(mutated)
	})
}
