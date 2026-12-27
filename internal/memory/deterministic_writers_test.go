package memory

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"
)

func runReflectionContract(t *testing.T, newStore graphContractConstructor) {
	t.Run("reflection", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			run  func(*testing.T, graphContractFixture)
		}{
			{"merge exact source union", reflectionMergesNewEvidenceForIdenticalText},
			{"atomic supersession and rollback", reflectionRollsBackAtCandidateStatus},
			{"stale candidate generation", reflectionDoesNotPersistStaleEvidence},
			{"stale apply evidence", reflectionRejectsStaleApply},
			{"shared access", reflectionAccessContract},
			{"cross-session promotion", reflectionPromotesCrossSessionEvidence},
		} {
			t.Run(tc.name, func(t *testing.T) { tc.run(t, newStore(t)) })
		}
	})
}

func writeContractReflectionRecord(t *testing.T, f graphContractFixture, ctx context.Context, rec MemoryRecord) {
	t.Helper()
	rec.OriginClass = MemoryOriginAgent
	rec.SessionKind = MemorySessionInteractive
	actor, _ := memoryWriteActor(ctx)
	actor.SessionID = rec.Source.SessionID
	if err := f.write(WithMemoryWriteActor(ctx, actor), rec); err != nil {
		t.Fatal(err)
	}
}

func checkContractReflectionDerivation(t *testing.T, f graphContractFixture, result, source string) {
	t.Helper()
	id := StableMemoryRecordID("graph-derived-from", string(GraphSourceReflection), result, source)
	revision, err := f.head(id)
	p := revision.Provenance
	if err != nil || revision.State != LinkActive || p.ActorID != "system:reflection" || p.SourceClass != GraphSourceReflection ||
		!slices.Equal(p.Evidence, []GraphEvidence{{result, EvidenceSource}, {source, EvidenceTarget}}) {
		t.Fatalf("wrong reflection derivation: %+v, %v", revision, err)
	}
}

func failReflectionCommit(t *testing.T, f graphContractFixture) func() {
	t.Helper()
	switch b := f.GraphStore.(type) {
	case *SQLiteBackend:
		migrationExec(t, b, `CREATE TRIGGER fail_reflection_status BEFORE UPDATE ON memory_reflection_candidates WHEN NEW.status='superseded' BEGIN SELECT RAISE(ABORT,'forced reflection status failure'); END`)
		return func() { migrationExec(t, b, `DROP TRIGGER fail_reflection_status`) }
	case *JSONGraph:
		replace := b.replace
		b.replace = func(_, _ string) error { return errors.New("forced reflection snapshot failure") }
		return func() { b.replace = replace }
	default:
		t.Fatal("missing rollback injection for authority")
		return nil
	}
}

func assertReflectionCounts(t *testing.T, f graphContractFixture, records, links, evidence int) {
	t.Helper()
	switch b := f.GraphStore.(type) {
	case *SQLiteBackend:
		assertWriterCounts(t, b, records, links, evidence)
	case *JSONGraph:
		s := b.current.Load()
		if len(s.Records) != records || len(s.Links) != links || len(s.Evidence) != evidence {
			t.Fatalf("record/link/evidence counts: got %d/%d/%d want %d/%d/%d", len(s.Records), len(s.Links), len(s.Evidence), records, links, evidence)
		}
	default:
		t.Fatal("missing counts for authority")
	}
}

func reflectionMergesNewEvidenceForIdenticalText(t *testing.T, f graphContractFixture) {
	store := graphContractStore(t, f)
	ctx := sqliteFixtureContext(t, MemoryRecordScopeUser, "")
	now := time.Now().UTC()
	var first, last MemoryRecord
	for i, source := range []string{"SourceA", "sourceA"} {
		writeContractReflectionRecord(t, f, ctx, MemoryRecord{ID: source, Type: MemoryRecordTypeEpisode, Scope: MemoryRecordScopeUser, Subject: "editor", Text: "User prefers concise editor tips.", Source: MemorySource{Kind: MemorySourceKindTurn, SessionID: source}, CreatedAt: now, UpdatedAt: now})
		result, err := MemoryReflect(ctx, store, MemoryReflectRequest{SessionID: source, Since: now.Add(-time.Hour)})
		if err != nil {
			t.Fatal(err)
		}
		action := []string{ReflectionActionPromote, ReflectionActionMerge}[i]
		candidate := findReflectionCandidate(t, result.Candidates, action, MemoryRecordTypePreference)
		applied, err := MemoryApplyReflection(ctx, store, MemoryApplyReflectionRequest{CandidateID: candidate.ID})
		if err != nil || !applied.Applied || applied.Record == nil {
			t.Fatalf("apply: %+v, %v", applied, err)
		}
		last = *applied.Record
		checkContractReflectionDerivation(t, f, last.ID, source)
		if i == 0 {
			first = last
		}
	}
	old, ok, err := f.read(ctx, first.ID)
	if err != nil || !ok || first.ID == last.ID || old.SupersededBy != last.ID || last.LineageID != first.LineageID || old.Text != last.Text || !slices.Equal(reflectionSourceIDs(old), []string{"SourceA"}) || !slices.Equal(reflectionSourceIDs(last), []string{"SourceA", "sourceA"}) {
		t.Fatalf("source union or immutable history lost: old=%+v, current=%+v, err=%v", old, last, err)
	}
}

func reflectionPromotesCrossSessionEvidence(t *testing.T, f graphContractFixture) {
	store := graphContractStore(t, f)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	binding := PartitionBinding{OwnerPubKey: testResidentPubKey, AgentID: "fixture", WorkspaceID: "fixture-workspace"}
	partition, err := binding.Key(MemoryRecordScopeProject)
	if err != nil {
		t.Fatal(err)
	}
	ctx := WithMemoryWriteActor(context.Background(), GraphActor{ID: "system:test", AgentID: binding.AgentID, PartitionKey: partition, Now: now})
	ids := []string{"session-a", "session-b"}
	for _, id := range ids {
		writeContractReflectionRecord(t, f, ctx, MemoryRecord{ID: id, Type: MemoryRecordTypeEpisode, Scope: MemoryRecordScopeProject,
			Text: "Project input " + id, Source: MemorySource{Kind: MemorySourceKindTurn, SessionID: id}, CreatedAt: now, UpdatedAt: now})
	}
	if sqlite, ok := f.GraphStore.(*SQLiteBackend); ok {
		if err := sqlite.ensureReflectionSchema(); err != nil {
			t.Fatal(err)
		}
	}
	authority := f.GraphStore.(reflectionAuthorityStore)
	c, err := authority.upsertReflectionCandidate(ctx, ReflectionCandidate{ID: "cross-session", SourceIDs: ids,
		Text: "Project decision from both sessions", Type: MemoryRecordTypeDecision, Scope: MemoryRecordScopeProject,
		ProposedAction: ReflectionActionPromote, CreatedAt: now, UpdatedAt: now})
	if err != nil {
		t.Fatal(err)
	}
	request := MemoryApplyReflectionRequest{CandidateID: c.ID}
	access := NewMemoryAccess(AccessBinding{PartitionBinding: binding, SessionAllows: func(_ context.Context, id string) bool { return id == ids[0] }})
	if _, err := MemoryApplyReflection(WithMemoryAccess(ctx, access), store, request); !errors.Is(err, ErrGraphNotFound) {
		t.Fatalf("reflection accepted inaccessible source: %v", err)
	}
	assertReflectionCounts(t, f, 6, 0, 0)
	access = NewMemoryAccess(AccessBinding{PartitionBinding: binding, SessionAllows: func(_ context.Context, id string) bool { return slices.Contains(ids, id) }})
	result, err := MemoryApplyReflection(WithMemoryAccess(ctx, access), store, request)
	if err != nil || !result.Applied || result.Record == nil || result.Record.PartitionKey != partition {
		t.Fatalf("reflection promotion: %+v, %v", result, err)
	}
	assertReflectionCounts(t, f, 7, 2, 4)
	for _, id := range ids {
		checkContractReflectionDerivation(t, f, result.Record.ID, id)
		source, found, err := f.read(ctx, id)
		if err != nil || !found || source.Source.SessionID != id {
			t.Fatalf("source %s lost its session: %+v, %v", id, source.Source, err)
		}
	}
}

func reflectionRollsBackAtCandidateStatus(t *testing.T, f graphContractFixture) {
	store := graphContractStore(t, f)
	ctx := sqliteFixtureContext(t, MemoryRecordScopeUser, "")
	for _, r := range []MemoryRecord{
		{ID: "Target", Type: MemoryRecordTypeDecision, Scope: MemoryRecordScopeUser, Subject: "deploy", Text: "Deployment decision: use blue-green."},
		{ID: "Source", Type: MemoryRecordTypeEpisode, Scope: MemoryRecordScopeUser, Subject: "deploy", Text: "Correction: we decided to use canary deploys instead.", Source: MemorySource{Kind: MemorySourceKindTurn, SessionID: "correction"}},
	} {
		writeContractReflectionRecord(t, f, ctx, r)
	}
	result, err := MemoryReflect(ctx, store, MemoryReflectRequest{SessionID: "correction"})
	if err != nil {
		t.Fatal(err)
	}
	c := findReflectionCandidate(t, result.Candidates, ReflectionActionSupersede, MemoryRecordTypeDecision)
	restore := failReflectionCommit(t, f)
	b := f.GraphStore.(reflectionAuthorityStore)
	if _, err := MemoryApplyReflection(ctx, store, MemoryApplyReflectionRequest{CandidateID: c.ID}); err == nil {
		t.Fatal("expected candidate status failure")
	}
	pending, ok, err := b.getReflectionCandidate(c.ID)
	if err != nil || !ok || pending.Status != ReflectionCandidateStatusPending || pending.AppliedRecordID != "" || !pending.UpdatedAt.Equal(c.UpdatedAt) {
		t.Fatalf("candidate changed after rollback: %+v, %v", pending, err)
	}
	old, ok, err := f.read(ctx, "Target")
	if err != nil || !ok || old.SupersededBy != "" {
		t.Fatalf("old version changed after rollback: %+v, %v", old, err)
	}
	assertReflectionCounts(t, f, 6, 0, 0)
	lineage, err := f.lineage(old.LineageID)
	if err != nil || lineage.HeadRecordID != old.ID {
		t.Fatalf("head changed: %+v, %v", lineage, err)
	}
	restore()
	applied, err := MemoryApplyReflection(ctx, store, MemoryApplyReflectionRequest{CandidateID: c.ID})
	if err != nil || !applied.Applied || applied.Record == nil {
		t.Fatalf("supersession: %+v, %v", applied, err)
	}
	assertReflectionCounts(t, f, 7, 2, 4)
	lineage, err = f.lineage(old.LineageID)
	if err != nil || lineage.HeadRecordID != applied.Record.ID {
		t.Fatalf("head did not advance: %+v, %v", lineage, err)
	}
	checkContractReflectionDerivation(t, f, applied.Record.ID, "Source")
}

func reflectionDoesNotPersistStaleEvidence(t *testing.T, f graphContractFixture) {
	store := graphContractStore(t, f)
	ctx := sqliteFixtureContext(t, MemoryRecordScopeUser, "")
	writeContractReflectionRecord(t, f, ctx, MemoryRecord{ID: "Source", Type: MemoryRecordTypeEpisode, Scope: MemoryRecordScopeUser, Text: "We decided to keep this private."})
	b, err := reflectionAuthority(store)
	if err != nil {
		t.Fatal(err)
	}
	c := ReflectionCandidate{ID: "StaleCandidate", SourceIDs: []string{"Source"}, Text: "We decided to keep this private."}
	if ok, err := ForgetMemoryRecord(ctx, store, "Source", "local_only"); err != nil || !ok {
		t.Fatalf("forget: %v, %v", ok, err)
	}
	if _, err := b.upsertReflectionCandidate(ctx, c); !errors.Is(err, ErrGraphNotFound) {
		t.Fatalf("stale evidence was not rejected: %v", err)
	}
	if _, ok, err := b.getReflectionCandidate(c.ID); err != nil || ok {
		t.Fatalf("candidate persisted after source erasure: %v, %v", ok, err)
	}
}
func reflectionRejectsStaleApply(t *testing.T, f graphContractFixture) {
	ctx := sqliteFixtureContext(t, MemoryRecordScopeUser, "")
	store := graphContractStore(t, f)
	writeContractReflectionRecord(t, f, ctx, MemoryRecord{ID: "Source", Type: MemoryRecordTypeEpisode, Scope: MemoryRecordScopeUser, Text: "We decided to keep this private."})
	result, err := MemoryReflect(ctx, store, MemoryReflectRequest{})
	if err != nil {
		t.Fatal(err)
	}
	c := findReflectionCandidate(t, result.Candidates, ReflectionActionPromote, MemoryRecordTypeDecision)
	// Simulate a lifecycle change after admission but before the writer begins.
	if _, err := store.UpdateMemoryRecord(ctx, "Source", map[string]any{"text": "We decided to share this."}); err != nil {
		t.Fatal(err)
	}
	b := f.GraphStore.(reflectionAuthorityStore)
	if _, err := b.applyBoundReflection(ctx, c, c.TargetIDs, ReflectionActionPromote, ""); !errors.Is(err, ErrGraphNotFound) {
		t.Fatalf("stale apply was not rejected: %v", err)
	}
	pending, ok, err := b.getReflectionCandidate(c.ID)
	if err != nil || !ok || pending.Status != ReflectionCandidateStatusPending || pending.AppliedRecordID != "" {
		t.Fatalf("candidate changed: %+v, %v", pending, err)
	}
}

func TestDeterministicPromotionClaimsAndEvidenceCommitTogether(t *testing.T) {
	for _, fault := range []string{"evidence", "stale-claim"} {
		t.Run(fault, func(t *testing.T) {
			b, _ := createTestSQLiteBackend(t)
			defer b.Close()
			cfg := DefaultPromotionConfig()
			cfg.MinRecallCount, cfg.MinUniqueQueries, cfg.MinScore = 1, 1, 0.1
			m := NewPromotionManager(b, cfg)
			for _, id := range []string{"SourceA", "sourceA"} {
				addTestMemory(t, b, id, "source "+id, "topic")
				m.Tracker().TrackRecall(id, "query", 0.95)
			}
			if err := m.Tracker().Flush(); err != nil {
				t.Fatal(err)
			}
			cs, err := m.FindCandidates()
			if err != nil || len(cs) != 2 {
				t.Fatalf("candidates %v, %v", cs, err)
			}
			now := time.Now().Unix()
			if fault == "evidence" {
				migrationExec(t, b, `CREATE TRIGGER fail_promotion_evidence BEFORE INSERT ON memory_graph_evidence WHEN NEW.record_id='sourceA' BEGIN SELECT RAISE(ABORT,'forced evidence failure'); END`)
			} else {
				migrationExec(t, b, `UPDATE recall_tracking SET promoted_at=1 WHERE memory_id=?`, cs[1].Memory.MemoryID)
			}
			promoted, err := m.promoteSummarizedGroup("topic", "both sources", cs, now)
			if len(promoted) != 0 || (err != nil) != (fault == "evidence") {
				t.Fatalf("partial summary: %v, %v", promoted, err)
			}
			assertWriterCounts(t, b, 2, 0, 0)
			var claimed int
			if err := b.db.QueryRow(`SELECT COUNT(*) FROM recall_tracking WHERE promoted_at=?`, now).Scan(&claimed); err != nil || claimed != 0 {
				t.Fatalf("claim survived rollback: %d, %v", claimed, err)
			}
			if fault == "evidence" {
				migrationExec(t, b, `DROP TRIGGER fail_promotion_evidence`)
			} else {
				migrationExec(t, b, `UPDATE recall_tracking SET promoted_at=NULL WHERE promoted_at=1`)
			}
			promoted, err = m.promoteSummarizedGroup("topic", "both sources", cs, now)
			if err != nil || len(promoted) != 2 {
				t.Fatalf("promotion: %v, %v", promoted, err)
			}
			assertWriterCounts(t, b, 3, 2, 4)
			for _, id := range promoted {
				r, err := m.Tracker().GetRecallRecord(id)
				if err != nil || r.PromotedAt != now || r.PromotedTo == "" {
					t.Fatalf("claim not committed: %+v, %v", r, err)
				}
				checkDeterministicDerivation(t, b, r.PromotedTo, id, GraphSourcePromotion, "system:promotion")
			}
		})
	}
}

func checkDeterministicDerivation(t *testing.T, b *SQLiteBackend, result, source string, class GraphSourceClass, actor string) {
	t.Helper()
	var provenance GraphProvenance
	var body, producer string
	if err := b.db.QueryRow(`SELECT r.provenance_json,l.producer FROM memory_graph_links l JOIN memory_graph_link_revisions r ON r.revision_id=l.head_revision_id WHERE l.kind='derived_from' AND l.link_id=?`, StableMemoryRecordID("graph-derived-from", string(class), result, source)).Scan(&body, &producer); err != nil {
		t.Fatal(err)
	}
	if err := decodeJSONGraphValue([]byte(body), &provenance); err != nil {
		t.Fatal(err)
	}
	if producer != actor || provenance.ActorID != actor || provenance.SourceClass != class || !reflect.DeepEqual(provenance.Evidence, []GraphEvidence{{result, EvidenceSource}, {source, EvidenceTarget}}) {
		t.Fatalf("wrong derivation: %+v, producer %q", provenance, producer)
	}
}

func assertWriterCounts(t *testing.T, b *SQLiteBackend, records, links, evidence int) {
	t.Helper()
	var got [3]int
	if err := b.db.QueryRow(`SELECT (SELECT COUNT(*) FROM memory_records), (SELECT COUNT(*) FROM memory_graph_links), (SELECT COUNT(*) FROM memory_graph_evidence)`).Scan(&got[0], &got[1], &got[2]); err != nil {
		t.Fatal(err)
	}
	if want := [3]int{records, links, evidence}; got != want {
		t.Fatalf("record/link/evidence counts: got %v want %v", got, want)
	}
}

func TestDeterministicCompactionRecordsRetirementEvidence(t *testing.T) {
	for name, fixture := range map[string]graphContractConstructor{
		"sqlite":   func(t *testing.T) graphContractFixture { f, _ := sqliteGraphFixture(t); return f },
		"portable": jsonGraphContractFixture,
	} {
		t.Run(name, func(t *testing.T) {
			f := fixture(t)
			actor := graphTestActor()
			ctx := WithMemoryWriteActor(context.Background(), actor)
			for _, id := range []string{"Keep", "Retire"} {
				if err := f.write(ctx, MemoryRecord{ID: id, Text: "same deterministic duplicate", Scope: MemoryRecordScopeLocal}); err != nil {
					t.Fatal(err)
				}
			}
			compact := f.GraphStore.(interface {
				CompactMemoryRecords(context.Context, CompactionConfig) (CompactionResult, error)
			})
			got, err := compact.CompactMemoryRecords(ctx, CompactionConfig{Now: actor.Now})
			if err != nil || got.Deduped != 1 || got.Superseded != 1 {
				t.Fatalf("compaction: %+v, %v", got, err)
			}
			loser, ok, err := f.read(ctx, "Retire")
			if err != nil || !ok || loser.SupersededBy != "Keep" {
				t.Fatalf("retired record: %+v, %v", loser, err)
			}
			lineage, err := f.lineage(loser.LineageID)
			if err != nil || lineage.RetiredAt == nil {
				t.Fatalf("lineage not retired: %+v, %v", lineage, err)
			}
			edge, err := f.head(StableMemoryRecordID("graph-supersedes", "Keep", "Retire"))
			if err != nil || edge.Provenance.ActorID != "system:compaction" || !reflect.DeepEqual(edge.Provenance.Evidence, []GraphEvidence{{"Keep", EvidenceSource}, {"Retire", EvidenceTarget}}) {
				t.Fatalf("invalid compaction evidence: %+v, %v", edge, err)
			}
			got, err = compact.CompactMemoryRecords(ctx, CompactionConfig{Now: actor.Now})
			if err != nil || got.Deduped != 0 {
				t.Fatalf("repeated compaction should be a no-op: %+v, %v", got, err)
			}
		})
	}
}
