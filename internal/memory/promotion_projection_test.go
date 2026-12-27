package memory

import (
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestPromotedSummaryProjectionPreservesTaint(t *testing.T) {
	ctx := t.Context()
	now := graphFixtureTime
	binding := PartitionBinding{OwnerPubKey: testResidentPubKey, AgentID: "fixture", SessionID: "promotion-session"}
	partition, err := binding.Key(MemoryRecordScopeUser)
	if err != nil {
		t.Fatal(err)
	}
	actor := GraphActor{ID: "system:test", PartitionKey: partition, AgentID: binding.AgentID, SessionID: binding.SessionID, Now: now}
	writeCtx := WithMemoryWriteActor(ctx, actor)
	b, dbPath := createTestSQLiteBackend(t)
	t.Cleanup(func() { b.Close() })
	m := NewPromotionManager(b, DefaultPromotionConfig())
	var candidates []PromotionCandidate
	for i, id := range []string{"external-source", "network-source"} {
		mem := IndexedMemory{MemoryID: id, Text: "Promotion source " + id, Topic: "sources", Unix: now.Unix(),
			OriginClass: string(MemoryOriginAgent), SessionKind: string(MemorySessionInteractive),
			ExternalToolTaint: i == 0, NetworkTaint: i == 1}
		if err := b.AddWithContext(writeCtx, memoryDocFromIndexed(mem)); err != nil {
			t.Fatal(err)
		}
		migrationExec(t, b, `INSERT INTO recall_tracking(memory_id, first_recall_unix, last_recall_unix, avg_score) VALUES(?,?,?,0.9)`, id, now.Unix(), now.Unix())
		// The writer must aggregate taint from stored sources, not candidate payloads.
		candidates = append(candidates, PromotionCandidate{Memory: IndexedMemory{MemoryID: id}})
	}
	const topic = "Source Notes"
	ids, err := m.promoteSummarizedGroup(topic, "Quicksilver consolidation", candidates, now.Unix())
	if err != nil || len(ids) != len(candidates) {
		t.Fatalf("promote summary: %v, %v", ids, err)
	}
	claim, err := m.Tracker().GetRecallRecord(ids[0])
	if err != nil || claim.PromotedTo == "" {
		t.Fatalf("promotion claim: %+v, %v", claim, err)
	}
	id := claim.PromotedTo
	record, found, err := b.GetMemoryRecord(ctx, id)
	if err != nil || !found || record.Taint != (MemoryTaint{ExternalTool: true, Network: true}) {
		t.Fatalf("typed summary: %+v, found=%v, err=%v", record, found, err)
	}

	assertProjection := func(t *testing.T, hits []IndexedMemory, r MemoryRecord) {
		t.Helper()
		if len(hits) != 1 || hits[0].MemoryID != id {
			t.Fatalf("expected summary in ordinary search: %+v", hits)
		}
		hit := hits[0]
		if !hit.ExternalToolTaint || !hit.NetworkTaint || hit.OriginClass != string(MemoryOriginUntrusted) ||
			hit.SessionKind != string(r.SessionKind) || hit.RecalledContent != r.RecalledContent || hit.SessionID != r.Source.SessionID {
			t.Fatalf("projection lost typed provenance: %+v", hit)
		}
		if IsIndexedMemoryPromotionEligible(hit) || len(FilterMemoryInjectionEligible(hits)) != 0 {
			t.Fatal("tainted projection was admitted for promotion or prompt injection")
		}
		access := NewMemoryAccess(AccessBinding{PartitionBinding: binding})
		if !access.allowsAt(ctx, r, now) || access.ForPrompt().allowsAt(ctx, r, now) {
			t.Fatal("graph must admit the summary in ordinary reads but not for prompt traversal")
		}
		in := SyncRecordInput{Record: r, Durable: true}
		head := &SyncRecordBody{Origin: r.OriginClass, Type: r.Type, Partition: SyncPartition{Scope: r.Scope}, Eligibility: in.eligibility()}
		if !head.Eligibility.Tainted || !errors.Is(EvaluateSyncEligibility(head, SyncEventOrder{}, SyncLocalState{}), ErrSyncIneligible) {
			t.Fatal("tainted summary was not excluded from replication")
		}
	}

	t.Run("SQLite", func(t *testing.T) {
		hits := b.Search("Quicksilver", 5)
		assertProjection(t, hits, record)
		if hits[0].Type != "consolidated" || hits[0].Topic != topic {
			t.Fatalf("legacy chunk type or topic changed: %q, %q", hits[0].Type, hits[0].Topic)
		}
	})
	t.Run("SQLite repairs existing chunk on reopen", func(t *testing.T) {
		migrationExec(t, b, `UPDATE chunks SET external_tool_taint=0, network_taint=0, origin_class='agent' WHERE id=?`, id)
		if err := b.Close(); err != nil {
			t.Fatal(err)
		}
		reopened, err := OpenSQLiteBackend(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { reopened.Close() })
		assertProjection(t, reopened.Search("Quicksilver", 5), record)
	})
	t.Run("JSON", func(t *testing.T) {
		// Promotion is SQLite-only; project the actual promoted record through
		// the JSON authority's typed write and durable projection work.
		g, err := OpenJSONGraph(ctx, filepath.Join(t.TempDir(), "graph.json"), JSONGraphLegacySources{})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { g.Close() })
		r := record
		r.LineageID = ""
		if err := g.WriteMemoryRecord(writeCtx, r); err != nil {
			t.Fatal(err)
		}
		h := graphContractStore(t, graphContractFixture{GraphStore: g})
		if _, err := h.drainProjectionWork(ctx, g, now.Add(time.Second)); err != nil {
			t.Fatal(err)
		}
		r, found, err := g.GetMemoryRecord(ctx, id)
		if err != nil || !found {
			t.Fatalf("read JSON summary: found=%v, err=%v", found, err)
		}
		assertProjection(t, h.Index.Search("Quicksilver", 5), r)
	})
}
