package memory

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"metiq/internal/store/state"
)

func TestSQLiteGraphBoundLegacyAddAndPut(t *testing.T) {
	b := newUnifiedTestSQLiteBackend(t)
	actor := graphTestActor()
	ctx := WithMemoryWriteActor(context.Background(), actor)
	doc := state.MemoryDoc{MemoryID: "Legacy", SessionID: "caller-supplied", Text: "legacy text", Unix: actor.Now.Unix()}
	if err := AddDoc(ctx, b, doc); err != nil {
		t.Fatal(err)
	}
	if err := AddDoc(ctx, b, doc); err != nil {
		t.Fatalf("legacy replay: %v", err)
	}
	old, found, err := b.GetMemoryRecord(ctx, doc.MemoryID)
	if err != nil || !found || old.PartitionKey != actor.PartitionKey || old.Source.SessionID != "GraphFixture" {
		t.Fatalf("legacy record: %+v found=%v err=%v", old, found, err)
	}
	put := CreateGraphRecord{Record: MemoryRecord{ID: "Put", Text: "replacement text", Supersedes: []string{old.ID}}}
	applyGraphTest(t, b, put)
	a, _, err := b.GetMemoryRecord(ctx, old.ID)
	if err != nil {
		t.Fatal(err)
	}
	z, found, err := b.GetMemoryRecord(ctx, put.Record.ID)
	if err != nil || !found || a.Text != old.Text || a.SupersededBy != z.ID || z.LineageID != a.LineageID {
		t.Fatalf("put did not preserve predecessor: old=%+v new=%+v err=%v", a, z, err)
	}
	if err := AddDoc(ctx, b, doc); err != nil {
		t.Fatal(err)
	}
	if got := b.Search("legacy", 5); len(got) != 0 {
		t.Fatalf("replay restored a retired legacy search entry: %+v", got)
	}
	applyGraphTest(t, b, ForgetGraphRecord{RecordID: z.ID, Mode: "local_only"})
	if _, found, err := b.GetMemoryRecord(ctx, z.ID); found || err != nil {
		t.Fatalf("locally forgotten head: found=%v err=%v", found, err)
	}
	deniedCreate := CreateGraphRecord{Record: MemoryRecord{ID: z.ID, Text: z.Text}}
	wantGraphErr(t, b, deniedCreate, ErrSessionForgotten)
	var assertions int
	if err := b.db.QueryRow(`SELECT count(*) FROM memory_graph_links`).Scan(&assertions); err != nil || assertions != 0 {
		t.Fatalf("assertions after purge=%d err=%v", assertions, err)
	}
}

func TestSQLiteGraphSessionErasureFollowsRevisionsOfDerivedContent(t *testing.T) {
	b := newUnifiedTestSQLiteBackend(t)
	ctx := context.Background()
	partition, err := (PartitionBinding{OwnerPubKey: testResidentPubKey}).Key(MemoryRecordScopeUser)
	if err != nil {
		t.Fatal(err)
	}
	actor := GraphActor{ID: "system:test", PartitionKey: partition, Now: graphFixtureTime}
	apply := func(change GraphChange) {
		t.Helper()
		if _, err := b.ApplyGraphMutation(ctx, GraphMutation{Change: change}, actor); err != nil {
			t.Fatal(err)
		}
	}
	actor.SessionID = "source-session"
	apply(CreateGraphRecord{Record: MemoryRecord{ID: "Source", Text: "forget this", Scope: MemoryRecordScopeUser}})
	actor.SessionID = "other-session"
	apply(CreateGraphRecord{Record: MemoryRecord{ID: "Derived", Text: "derived from source", Scope: MemoryRecordScopeUser}})
	apply(CreateGraphRecord{Record: MemoryRecord{ID: "Independent", Text: "keep this", Scope: MemoryRecordScopeUser}})
	source, _, _ := b.GetMemoryRecord(ctx, "Source")
	derived, _, _ := b.GetMemoryRecord(ctx, "Derived")
	apply(PutGraphLink{Link: MemoryLink{LinkID: "Derivation", PartitionKey: partition, Kind: LinkDerivedFrom, SrcLineageID: derived.LineageID, DstLineageID: source.LineageID, Producer: actor.ID, AssertionKey: "derived"},
		Revision: MemoryLinkRevision{RevisionID: "Evidence", LinkID: "Derivation", State: LinkActive, Confidence: 1, CreatedAt: actor.Now, Provenance: GraphProvenance{SourceClass: GraphSourceReflection, ActorID: actor.ID, Evidence: []GraphEvidence{{derived.ID, EvidenceSource}, {source.ID, EvidenceTarget}}}}})
	next, err := b.UpdateMemoryRecord(WithMemoryWriteActor(ctx, actor), derived.ID, map[string]any{"tags": []string{"revision"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := b.purgeForgotten(ctx, forgetEntry{Aliases: []string{"source-session"}}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{source.ID, derived.ID, next.ID} {
		if _, found, err := b.GetMemoryRecord(ctx, id); err != nil || found {
			t.Fatalf("forgotten %s: found=%v err=%v", id, found, err)
		}
	}
	if _, found, err := b.GetMemoryRecord(ctx, "Independent"); err != nil || !found {
		t.Fatalf("independent: found=%v err=%v", found, err)
	}
}

func TestSQLiteGraphRecordAtomicUpdate(t *testing.T) {
	b := newUnifiedTestSQLiteBackend(t)
	actor := graphTestActor()
	ctx := WithMemoryWriteActor(context.Background(), actor)
	base := MemoryRecord{ID: "Original", Text: "predecessoronly text", Scope: MemoryRecordScopeLocal}
	applyGraphTest(t, b, CreateGraphRecord{Record: base})
	if got := applyGraphTest(t, b, CreateGraphRecord{Record: base}); len(got.Changed) != 0 {
		t.Fatalf("create replay: %+v", got)
	}
	wantGraphErr(t, b, CreateGraphRecord{Record: MemoryRecord{ID: base.ID, Text: "different"}}, ErrGraphConflict)
	read := func(id string) MemoryRecord {
		t.Helper()
		r, ok, err := b.GetMemoryRecord(ctx, id)
		if !ok || err != nil {
			t.Fatalf("read %s: found=%v err=%v", id, ok, err)
		}
		return r
	}
	count := func(q string, args ...any) int {
		t.Helper()
		var n int
		if err := b.db.QueryRow(q, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	original := read(base.ID)
	if original.LineageID == "" || original.PartitionKey != actor.PartitionKey {
		t.Fatalf("missing binding: %+v", original)
	}
	if _, err := b.db.Exec(`CREATE TRIGGER fault_successor BEFORE INSERT ON memory_records WHEN NEW.id <> 'Original' BEGIN SELECT RAISE(ABORT,'successor fault'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := b.UpdateMemoryRecord(ctx, base.ID, map[string]any{"text": "successoronly changed", "pinned": true}); err == nil || !strings.Contains(err.Error(), "successor fault") {
		t.Fatalf("missing fault: %v", err)
	}
	if recordJSON(read(base.ID)) != recordJSON(original) || count(`SELECT count(*) FROM memory_lineages WHERE head_record_id=?`, base.ID) != 1 || count(`SELECT count(*) FROM memory_graph_evidence`) != 0 || count(`SELECT count(*) FROM memory_fts WHERE memory_fts MATCH 'predecessoronly'`) != 1 || count(`SELECT count(*) FROM memory_fts WHERE memory_fts MATCH 'successoronly'`) != 0 {
		t.Fatal("failed successor changed persisted state")
	}
	if _, err := b.db.Exec(`DROP TRIGGER fault_successor`); err != nil {
		t.Fatal(err)
	}
	actor.ID = "system:test"
	actor.Now = actor.Now.Add(time.Minute)
	ctx = WithMemoryWriteActor(context.Background(), actor)
	pinned, err := b.UpdateMemoryRecord(ctx, base.ID, map[string]any{"pinned": true})
	if err != nil || pinned.ID != base.ID || !read(pinned.ID).Pinned || count(`SELECT count(*) FROM memory_records`) != 1 || count(`SELECT count(*) FROM memory_lineages WHERE pinned=1 AND pinned_at=? AND pinned_by=?`, actor.Now.UnixMilli(), actor.ID) != 1 {
		t.Fatalf("pin: %+v err=%v", pinned, err)
	}
	if _, err := b.UpdateMemoryRecord(ctx, pinned.ID, map[string]any{"scope": "session"}); !errors.Is(err, ErrGraphInvalid) {
		t.Fatalf("scope change: %v", err)
	}
	for _, patch := range []map[string]any{{"tags": []string{"green"}}, {"subject": "new-topic"}, {"type": "decision"}, {"confidence": 0.71}} {
		next, err := b.UpdateMemoryRecord(ctx, pinned.ID, patch)
		if err != nil || next.ID == pinned.ID || next.LineageID != original.LineageID || !read(next.ID).Pinned || read(pinned.ID).SupersededBy != next.ID {
			t.Fatalf("patch %v: next=%+v err=%v", patch, next, err)
		}
		pinned = next
	}
	start := make(chan struct{})
	results := make(chan error, 2)
	var ready sync.WaitGroup
	ready.Add(2)
	for _, text := range []string{"successoronly first", "successoronly second"} {
		go func(text string) {
			ready.Done()
			<-start
			_, err := b.UpdateMemoryRecord(ctx, pinned.ID, map[string]any{"text": text})
			results <- err
		}(text)
	}
	ready.Wait()
	close(start)
	a, c := <-results, <-results
	if !((a == nil && errors.Is(c, ErrGraphConflict)) || (c == nil && errors.Is(a, ErrGraphConflict))) {
		t.Fatalf("concurrent results: %v, %v", a, c)
	}
	head := read(read(pinned.ID).SupersededBy)
	if read(base.ID).Text != base.Text || count(`SELECT count(*) FROM memory_graph_links WHERE kind='supersedes'`) != 5 || count(`SELECT count(*) FROM memory_graph_evidence`) != 10 || count(`SELECT count(*) FROM memory_fts WHERE memory_fts MATCH 'successoronly'`) != 1 {
		t.Fatal("history, edges, evidence or FTS inconsistent")
	}
	applyGraphTest(t, b, ForgetGraphRecord{RecordID: head.ID})
	if read(head.ID).DeletedAt == nil || count(`SELECT count(*) FROM memory_lineages WHERE id=? AND retired_at IS NOT NULL`, head.LineageID) != 1 {
		t.Fatal("forget did not retire selected head")
	}
}
