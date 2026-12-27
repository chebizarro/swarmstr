package memory

import (
	"context"
	"errors"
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

func TestSummaryPromotionCrossSessionAdmission(t *testing.T) {
	for _, tc := range []struct {
		name, scope             string
		mixedPartition, allowed bool
	}{
		{name: "agent", scope: MemoryRecordScopeAgent, allowed: true},
		{name: "project", scope: MemoryRecordScopeProject, allowed: true},
		{name: "user", scope: MemoryRecordScopeUser, allowed: true},
		{name: "team", scope: MemoryRecordScopeTeam, allowed: true},
		{name: "session", scope: MemoryRecordScopeSession},
		{name: "local", scope: MemoryRecordScopeLocal},
		{name: "mixed partitions", scope: MemoryRecordScopeSession, mixedPartition: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, _ := createTestSQLiteBackend(t)
			t.Cleanup(func() { b.Close() })
			cfg := DefaultPromotionConfig()
			cfg.EnableSummary = true
			m := NewPromotionManager(b, cfg)
			m.now = func() time.Time { return partitionDreamTime }
			ctx := context.Background()
			sessions := map[string]string{"source-a": "session-a", "source-b": "session-b"}
			var partition string
			for _, id := range []string{"source-a", "source-b"} {
				session := sessions[id]
				// Valid writes cannot bind a source to another session's partition.
				// Inject a mismatched persisted attribution to exercise that guard.
				if !tc.allowed && !tc.mixedPartition {
					session = "session-a"
				}
				binding := PartitionBinding{OwnerPubKey: testResidentPubKey, AgentID: "fixture", WorkspaceID: "fixture-workspace", SessionID: session}
				var key string
				var err error
				if tc.scope == MemoryRecordScopeTeam {
					key, err = encodePartitionKey(tc.scope, "fixture-team")
				} else {
					key, err = binding.Key(tc.scope)
				}
				if err != nil {
					t.Fatal(err)
				}
				partition = key
				actor := GraphActor{ID: "system:test", PartitionKey: key, AgentID: binding.AgentID, SessionID: session, Now: partitionDreamTime}
				doc := memoryDocFromIndexed(IndexedMemory{MemoryID: id, SessionID: session, Topic: "topic", Text: "Source " + id,
					Unix: partitionDreamTime.Unix(), Confidence: 0.9, OriginClass: string(MemoryOriginAgent), SessionKind: string(MemorySessionInteractive)})
				if err := b.AddWithContext(WithMemoryWriteActor(ctx, actor), doc); err != nil {
					t.Fatal(err)
				}
				if session != sessions[id] {
					migrationExec(t, b, `UPDATE memory_records SET source_session_id=? WHERE id=?`, sessions[id], id)
				}
				migrationExec(t, b, `INSERT INTO recall_tracking
					(memory_id, recall_count, unique_queries, query_hashes, last_recall_unix, first_recall_unix, avg_score)
					VALUES (?, 5, 3, '[]', ?, ?, 0.9)`, id, partitionDreamTime.Unix(), partitionDreamTime.Unix())
			}
			calls := 0
			m.SetSummarizer(func(memories []IndexedMemory) (string, error) {
				calls++
				if !tc.allowed || len(memories) != 2 || memories[0].SessionID == memories[1].SessionID {
					t.Fatalf("unexpected summarizer input: %+v", memories)
				}
				return "Consolidated sources", nil
			})
			if !tc.allowed {
				if err := b.WithMaintenanceLock(func() error {
					m.mu.Lock()
					defer m.mu.Unlock()
					candidates, err := m.FindCandidates()
					if err != nil || len(candidates) != 2 {
						t.Fatalf("fixture candidates: %v, %v", candidates, err)
					}
					wantErr := error(ErrGraphForbidden)
					if tc.mixedPartition {
						wantErr = nil
					}
					ids, err := m.promoteGroup("topic", candidates, partitionDreamTime.Unix())
					if len(ids) != 0 || !errors.Is(err, wantErr) || calls != 0 {
						t.Fatalf("refused batch reached summarizer or committed: %v, calls=%d, %v", ids, calls, err)
					}
					ids, err = m.promoteSummarizedGroup("topic", "Refused summary", candidates, partitionDreamTime.Unix())
					if len(ids) != 0 || !errors.Is(err, wantErr) {
						t.Fatalf("summary writer accepted refused batch: %v, %v", ids, err)
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				assertWriterCounts(t, b, 2, 0, 0)
				for id := range sessions {
					r, err := m.Tracker().GetRecallRecord(id)
					if err != nil || r.PromotedAt != 0 {
						t.Fatalf("claim on refused %s: %+v, %v", id, r, err)
					}
				}
				return
			}
			result, err := m.Promote()
			if err != nil || result.Promoted != 2 || calls != 1 {
				t.Fatalf("promotion: %+v, calls=%d, %v", result, calls, err)
			}
			assertWriterCounts(t, b, 3, 2, 4)
			var target string
			for id, session := range sessions {
				r, err := m.Tracker().GetRecallRecord(id)
				if err != nil || r.PromotedAt != partitionDreamTime.Unix() || r.PromotedTo == "" || (target != "" && r.PromotedTo != target) {
					t.Fatalf("promotion claim for %s: %+v, %v", id, r, err)
				}
				target = r.PromotedTo
				checkDeterministicDerivation(t, b, target, id, GraphSourcePromotion, "system:promotion")
				source, found, err := b.GetMemoryRecord(ctx, id)
				if err != nil || !found || source.Source.SessionID != session {
					t.Fatalf("source %s lost its session: %+v, %v", id, source.Source, err)
				}
			}
			summary, found, err := b.GetMemoryRecord(ctx, target)
			if err != nil || !found || summary.PartitionKey != partition || summary.Scope != tc.scope {
				t.Fatalf("summary not in source partition: %+v, %v", summary, err)
			}
		})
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
