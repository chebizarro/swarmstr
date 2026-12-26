package memory

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"
)

var partitionDreamTime = time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)

func seedPartitionDreamSource(t *testing.T, b *SQLiteBackend, id, session, topic string) {
	t.Helper()
	addSQLiteFixtureDoc(t, b, memoryDocFromIndexed(IndexedMemory{
		MemoryID: id, SessionID: session, Topic: topic, Text: "Private source " + id,
		Unix: partitionDreamTime.Unix(), Confidence: 0.9,
		OriginClass: string(MemoryOriginAgent), SessionKind: string(MemorySessionInteractive),
	}))
	if _, err := b.db.Exec(`INSERT INTO recall_tracking
		(memory_id, recall_count, unique_queries, query_hashes, last_recall_unix, first_recall_unix, avg_score)
		VALUES (?, 5, 3, '[]', ?, ?, 0.9)`, id, partitionDreamTime.Unix(), partitionDreamTime.Add(-time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
}

func TestREMHarnessPartitionsAndGlobalCap(t *testing.T) {
	b, _ := createTestSQLiteBackend(t)
	t.Cleanup(func() { b.Close() })
	ctx := context.Background()
	// Equal scores and interleaved partition IDs exercise the tie-break before
	// the global cap. Insertion order is deliberately different.
	seedPartitionDreamSource(t, b, "4", "session-a", "same-topic")
	seedPartitionDreamSource(t, b, "3", "session-b", "same-topic")
	seedPartitionDreamSource(t, b, "2", "session-a", "same-topic")
	seedPartitionDreamSource(t, b, "1", "session-b", "same-topic")

	dry, err := b.RunREMHarness(ctx, REMHarnessOptions{Limit: 3})
	if err != nil || dry.Candidates != 3 || dry.Promoted != 0 || !slices.Equal(dry.Batches, []DreamingBatchResult{{Candidates: 1}, {Candidates: 2}}) {
		t.Fatalf("dry run: %+v, %v", dry, err)
	}
	if strings.Contains(dry.Narrative, "same-topic") {
		t.Fatalf("multi-partition diagnostic disclosed topic: %s", dry.Narrative)
	}
	applied, err := b.RunREMHarness(ctx, REMHarnessOptions{Limit: 3, Apply: true})
	if err != nil || applied.Candidates != 3 || applied.Promoted != 3 || !slices.Equal(applied.Batches, []DreamingBatchResult{{1, 1}, {2, 2}}) {
		t.Fatalf("apply: %+v, %v", applied, err)
	}
	remaining, err := b.RunREMHarness(ctx, REMHarnessOptions{Apply: true})
	if err != nil || remaining.Promoted != 1 || !slices.Equal(remaining.Batches, []DreamingBatchResult{{1, 1}}) || !strings.Contains(remaining.Narrative, "same-topic=1") {
		t.Fatalf("single-partition apply: %+v, %v", remaining, err)
	}
}

func TestDreamingPartitionSummariesAndDiary(t *testing.T) {
	b, _ := createTestSQLiteBackend(t)
	t.Cleanup(func() { b.Close() })
	ctx := context.Background()
	for _, session := range []string{"session-b", "session-a"} {
		for _, suffix := range []string{"-2", "-1"} {
			seedPartitionDreamSource(t, b, session+suffix, session, "same-topic")
		}
	}

	cfg := DefaultPromotionConfig()
	cfg.EnableSummary = true
	m := NewPromotionManager(b, cfg)
	m.now = func() time.Time { return partitionDreamTime }
	var summarized []string
	m.SetSummarizer(func(memories []IndexedMemory) (string, error) {
		if len(memories) != 2 || memories[0].SessionID != memories[1].SessionID {
			t.Fatalf("summarizer got a mixed batch: %+v", memories)
		}
		summarized = append(summarized, memories[0].SessionID)
		return memories[0].Text + " / " + memories[1].Text, nil
	})

	// The promotion boundary must still refuse a mixed group when called
	// directly, even though the phases now supply partition-local batches.
	if err := b.WithMaintenanceLock(func() error {
		m.mu.Lock()
		defer m.mu.Unlock()
		candidates, err := m.FindCandidates()
		if err != nil {
			return err
		}
		ids, err := m.promoteGroup("same-topic", candidates, partitionDreamTime.Unix())
		if len(ids) != 0 || len(summarized) != 0 {
			t.Fatalf("mixed group was promoted or summarized: %v, %v", ids, summarized)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}

	// Reserve light for one unrelated candidate so the same-topic fixture is
	// exercised by the real REM phase rather than consumed by light.
	seedPartitionDreamSource(t, b, "light", "session-light", "light-topic")
	migrationExec(t, b, `UPDATE recall_tracking SET recall_count=6 WHERE memory_id='light'`)
	result, _, err := RunDreamingCycleWithDiary(ctx, m, b, DreamingConfig{LightLimit: 1}, DreamDiaryWriteOptions{Scope: "node", Now: partitionDreamTime})
	if err != nil {
		t.Fatal(err)
	}
	rem := result.Phases[1]
	if rem.Phase != DreamingPhaseREM || rem.StartedUnix != partitionDreamTime.Unix() || rem.Promoted != 4 || !slices.Equal(rem.Batches, []DreamingBatchResult{{2, 2}, {2, 2}}) {
		t.Fatalf("REM phase: %+v", rem)
	}
	if !slices.Equal(summarized, []string{"session-a", "session-b"}) {
		t.Fatalf("summarizer order: %v", summarized)
	}
	if strings.Contains(rem.Narrative, "same-topic") || strings.Contains(result.Narrative, "light-topic") {
		t.Fatalf("aggregate narrative included partition content: REM=%q total=%q", rem.Narrative, result.Narrative)
	}

	entries, err := b.ListDreamDiaryEntries(ctx, DreamDiaryFilter{Scope: "node", Phase: DreamingPhaseREM})
	if err != nil || len(entries) != 2 {
		t.Fatalf("persisted REM entries: %+v, %v", entries, err)
	}
	seen := map[string]bool{}
	for _, entry := range entries {
		if entry.Counts["batches"] != 1 || len(entry.CandidateIDs) != 2 || !slices.Equal(entry.CandidateIDs, entry.PromotedRecordIDs) {
			t.Fatalf("diary batch: %+v", entry)
		}
		session := strings.TrimSuffix(entry.CandidateIDs[0], "-1")
		if (session != "session-a" && session != "session-b") || !slices.Equal(entry.CandidateIDs, []string{session + "-1", session + "-2"}) {
			t.Fatalf("diary contained mixed sources: %+v", entry)
		}
		var target string
		for _, id := range entry.PromotedRecordIDs {
			recall, err := m.Tracker().GetRecallRecord(id)
			if err != nil || recall.PromotedAt != partitionDreamTime.Unix() || recall.PromotedTo == "" || (target != "" && target != recall.PromotedTo) {
				t.Fatalf("source %s claim: %+v, %v", id, recall, err)
			}
			target = recall.PromotedTo
			checkDeterministicDerivation(t, b, target, id, GraphSourcePromotion, "system:promotion")
		}
		if seen[target] {
			t.Fatalf("both partitions promoted to %q", target)
		}
		seen[target] = true
		summary, found, err := b.readMemoryRecord(ctx, b.db, target)
		if err != nil || !found || summary.Source.SessionID != session || summary.Text != "Private source "+session+"-1 / Private source "+session+"-2" {
			t.Fatalf("partition summary: %+v, found=%v, err=%v", summary, found, err)
		}
	}
	assertWriterCounts(t, b, 7, 4, 8)
}
