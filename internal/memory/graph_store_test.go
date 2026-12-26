package memory

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"metiq/internal/store/state"
)

var graphFixtureTime = time.Unix(1700000000, 0).UTC()

const graphFixturePartition = `mg1:["local","GraphFixture"]`

// The shared suite observes stored state through typed fixture reads. A JSON
// constructor can seed its own record/lineage fixtures without a SQLite shim.
type graphContractFixture struct {
	GraphStore
	head             func(string) (MemoryLinkRevision, error)
	assignment       func(string) (MentionAssignment, error)
	aliases          func(string) ([]EntityAlias, error)
	work             func() ([]GraphWork, error)
	read             func(context.Context, string) (MemoryRecord, bool, error)
	write            func(context.Context, MemoryRecord) error
	lineage          func(string) (MemoryLineage, error)
	assertQuarantine func(*testing.T)
}
type graphContractConstructor func(*testing.T) graphContractFixture

func sqliteGraphFixture(t *testing.T) (graphContractFixture, *SQLiteBackend) {
	t.Helper()
	b := newUnifiedTestSQLiteBackend(t)
	for i, row := range [][3]string{{"R1", "L1", "Éditeur"}, {"R2", "L2", "Editeur"}, {"R3", "L3", "Third"}} {
		_, err := b.db.Exec(`INSERT INTO memory_records(id,type,scope,text,created_at,updated_at,lineage_id,partition_key)
   VALUES(?,'fact','local',?,?,?,?,?)`, row[0], row[2], graphFixtureTime.Unix()+int64(i), graphFixtureTime.Unix(), row[1], graphFixturePartition)
		if err != nil {
			t.Fatal(err)
		}
		_, err = b.db.Exec(`INSERT INTO memory_lineages(id,partition_key,head_record_id,created_at) VALUES(?,?,?,?)`,
			row[1], graphFixturePartition, row[0], graphFixtureTime.UnixMilli())
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, err := b.db.Exec(`INSERT INTO memory_records(id,type,scope,text,created_at,updated_at,lineage_id,partition_key)
	   VALUES('R0','fact','local','Older',?,?,'L1',?)`, graphFixtureTime.Unix()-1, graphFixtureTime.Unix()-1, graphFixturePartition); err != nil {
		t.Fatal(err)
	}
	migrationExec(t, b, `INSERT INTO forgotten_sessions(session_id) VALUES('ForgottenAlias')`)
	migrationExec(t, b, `INSERT INTO memory_graph_denials(kind,id,created_at) VALUES('record','BothDenied',0)`)
	ctx := context.Background()
	return graphContractFixture{
		GraphStore: b,
		read:       b.GetMemoryRecord,
		write:      b.WriteMemoryRecord,
		lineage: func(id string) (MemoryLineage, error) {
			var l MemoryLineage
			var pin, retired sql.NullInt64
			var created int64
			err := b.db.QueryRow(`SELECT id,partition_key,coalesce(head_record_id,''),pinned,pinned_at,coalesce(pinned_by,''),created_at,retired_at FROM memory_lineages WHERE id=?`, id).Scan(&l.ID, &l.PartitionKey, &l.HeadRecordID, &l.Pinned, &pin, &l.PinnedBy, &created, &retired)
			l.PinnedAt, l.RetiredAt, l.CreatedAt = graphFromNullMS(pin), graphFromNullMS(retired), time.UnixMilli(created).UTC()
			return l, err
		},
		assertQuarantine: assertSQLiteContractQuarantine,
		head: func(id string) (MemoryLinkRevision, error) {
			return scanGraphLinkRevision(b.db.QueryRowContext(ctx, `SELECT r.revision_id,r.link_id,coalesce(r.previous_revision_id,''),r.state,
    r.confidence,r.created_at,r.valid_from,r.valid_until,r.provenance_json,r.taint
    FROM memory_graph_links l JOIN memory_graph_link_revisions r ON l.head_revision_id=r.revision_id WHERE l.link_id=?`, id))
		},
		assignment: func(id string) (MentionAssignment, error) {
			m, err := scanGraphMention(b.db.QueryRowContext(ctx, selectGraphMention, id))
			if err != nil {
				return MentionAssignment{}, err
			}
			return scanGraphAssignment(b.db.QueryRowContext(ctx, selectGraphAssignment, m.HeadAssignmentID))
		},
		aliases: func(id string) ([]EntityAlias, error) { return b.graphAliases(ctx, id) },
		work:    func() ([]GraphWork, error) { return b.graphDueWork(ctx, GraphWorkProjection, graphFixtureTime, 20) },
	}, b
}

func graphTestActor() GraphActor {
	return GraphActor{ID: "Operator", PartitionKey: graphFixturePartition, Admin: true, Now: graphFixtureTime.Add(time.Hour)}
}
func graphTestProvenance() GraphProvenance {
	return GraphProvenance{SourceClass: GraphSourceOperator, ActorID: graphTestActor().ID}
}
func graphTestLink() PutGraphLink {
	p := graphTestProvenance()
	p.Evidence = []GraphEvidence{{"R1", EvidenceSource}, {"R2", EvidenceTarget}}
	return PutGraphLink{
		Link:     MemoryLink{LinkID: "Link", Kind: LinkRelatedTo, PartitionKey: graphFixturePartition, SrcLineageID: "L1", DstLineageID: "L2", Producer: "Operator", AssertionKey: "Assertion"},
		Revision: MemoryLinkRevision{RevisionID: "Rev1", LinkID: "Link", State: LinkActive, Confidence: 0.8, CreatedAt: graphFixtureTime, Provenance: p},
	}
}
func graphTestWork(key string) GraphWork {
	return GraphWork{Kind: GraphWorkProjection, Key: key, Payload: []byte(`{"rev":"Rev1","schema":1}`), DueAt: graphFixtureTime}
}
func applyGraphTest(t *testing.T, s GraphStore, change GraphChange, work ...GraphWork) GraphReceipt {
	t.Helper()
	got, err := s.ApplyGraphMutation(context.Background(), GraphMutation{change, work}, graphTestActor())
	if err != nil {
		t.Fatal(err)
	}
	return got
}
func wantGraphErr(t *testing.T, s GraphStore, change GraphChange, want error) {
	t.Helper()
	r, err := s.ApplyGraphMutation(context.Background(), GraphMutation{Change: change}, graphTestActor())
	if !errors.Is(err, want) || len(r.Changed) != 0 {
		t.Fatalf("receipt=%+v err=%v, want %v and no changes", r, err, want)
	}
}

func graphContractStore(t *testing.T, fixture graphContractFixture) *HybridIndex {
	t.Helper()
	idx, err := OpenIndex(filepath.Join(t.TempDir(), "index.json"))
	if err != nil {
		t.Fatal(err)
	}
	if b, ok := fixture.GraphStore.(*SQLiteBackend); ok {
		return NewHybridIndex(idx, b)
	}
	h := NewHybridIndex(idx, &IndexBackend{idx: idx})
	h.authority = fixture.GraphStore
	return h
}

func runGraphForgetContract(t *testing.T, newStore graphContractConstructor) {
	for _, mode := range []string{"", "local_only"} {
		name := mode
		if name == "" {
			name = "default"
		}
		t.Run("record forget "+name, func(t *testing.T) {
			s := newStore(t)
			h := graphContractStore(t, s)
			ctx := WithMemoryWriteActor(context.Background(), graphTestActor())
			l := graphTestLink()
			// Forget an evidence version that is NOT an endpoint's current head.
			l.Revision.Provenance.Evidence[0].RecordID = "R0"
			applyGraphTest(t, s, l)
			read := s.GraphStore.(interface {
				graphVisibleLinkRevision(context.Context, string) (MemoryLinkRevision, error)
			})
			if _, err := read.graphVisibleLinkRevision(ctx, "Rev1"); err != nil {
				t.Fatal(err)
			}
			// Both the current assertion and its history must become invisible.
			latest := l
			latest.Link.HeadRevisionID = "Rev2"
			latest.Revision.RevisionID, latest.Revision.PreviousRevisionID = "Rev2", "Rev1"
			latest.Revision.CreatedAt = graphFixtureTime.Add(time.Minute)
			applyGraphTest(t, s, latest)
			if ok, err := h.ForgetMemoryRecord(ctx, "R0", mode); err != nil || !ok {
				t.Fatalf("historical forget: %v %v", ok, err)
			}
			for _, revision := range []string{"Rev1", "Rev2"} {
				if _, err := read.graphVisibleLinkRevision(ctx, revision); !errors.Is(err, ErrGraphNotFound) {
					t.Fatalf("visible history %s: %v", revision, err)
				}
			}
			if _, err := s.head("Link"); (err == nil) != (mode == "") {
				t.Fatalf("link storage after %q: %v", mode, err)
			}
			rec, found, err := s.read(ctx, "R0")
			if err != nil || found != (mode == "") || (found && rec.DeletedAt == nil) {
				t.Fatalf("forgotten typed row: found=%v deleted=%v err=%v", found, rec.DeletedAt, err)
			}
			if _, found, err := MemoryEditorAuthority(h).MemoryEditorHead(ctx, "L1"); !found || err != nil {
				t.Fatalf("older forget hid current head: %v %v", found, err)
			}
			if ok, err := h.ForgetMemoryRecord(ctx, "R1", mode); err != nil || !ok {
				t.Fatalf("head forget: %v %v", ok, err)
			}
			if _, err := h.CompactMemoryRecords(ctx, CompactionConfig{Now: graphFixtureTime.Add(2 * time.Hour)}); err != nil {
				t.Fatal(err)
			}
			if _, found, err := MemoryEditorAuthority(h).MemoryEditorHead(ctx, "L1"); found || err != nil {
				t.Fatalf("forgotten lineage: %v %v", found, err)
			}
			if mode == "local_only" {
				// A different session/partition cannot reuse the denied ID.
				other := graphTestActor()
				other.PartitionKey = `mg1:["local","other"]`
				if err := s.write(WithMemoryWriteActor(ctx, other), MemoryRecord{ID: "R0", Text: "replay"}); !errors.Is(err, ErrSessionForgotten) {
					t.Fatalf("compaction cleared record denial: %v", err)
				}
			}
		})
	}
	t.Run("forgotten head hides intact predecessor", func(t *testing.T) {
		for _, mode := range []string{"soft_delete", "local_only"} {
			t.Run(mode, func(t *testing.T) {
				s := newStore(t)
				h := graphContractStore(t, s)
				ctx := WithMemoryWriteActor(context.Background(), graphTestActor())
				if ok, err := h.ForgetMemoryRecord(ctx, "R1", mode); !ok || err != nil {
					t.Fatalf("forget head: %v %v", ok, err)
				}
				if _, err := h.CompactMemoryRecords(ctx, CompactionConfig{Now: graphFixtureTime.Add(2 * time.Hour)}); err != nil {
					t.Fatal(err)
				}
				if _, ok, err := s.read(ctx, "R0"); ok || err != nil {
					t.Fatalf("intact predecessor exposed: %v %v", ok, err)
				}
				if _, ok, err := MemoryEditorAuthority(h).MemoryEditorHead(ctx, "L1"); ok || err != nil {
					t.Fatalf("forgotten head exposed: %v %v", ok, err)
				}
			})
		}
	})
	t.Run("record Markdown cleanup retries after commit", func(t *testing.T) {
		s := newStore(t)
		h := graphContractStore(t, s)
		ctx := WithMemoryWriteActor(context.Background(), graphTestActor())
		root := resolvedWorkspaceRoot(t.TempDir())
		r := MemoryRecord{ID: "Durable", Text: "protected note", Scope: MemoryRecordScopeLocal, OriginClass: MemoryOriginOwner, SessionKind: MemorySessionInteractive}
		// The portable writer accepts the same trusted file provenance as SQLite.
		path, err := WriteDurableMemoryFile(root, r)
		if err != nil {
			t.Fatal(err)
		}
		r.Source = MemorySource{Kind: MemorySourceKindFile, FilePath: path}
		if err := h.WriteMemoryRecord(ctx, r); err != nil {
			t.Fatal(err)
		}
		backup := path + ".fixture"
		if err := os.Rename(path, backup); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(backup, path); err != nil {
			t.Fatal(err)
		}
		if ok, err := h.ForgetMemoryRecord(ctx, r.ID, "soft_delete"); !ok || err == nil {
			t.Fatalf("expected committed soft delete and pending cleanup: %v %v", ok, err)
		}
		if got, ok, err := s.read(ctx, r.ID); !ok || err != nil || got.DeletedAt == nil {
			t.Fatalf("lost authority intent: %v %v", ok, err)
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		path = filepath.Join(filepath.Dir(path), "moved-topic.md")
		if err := os.Rename(backup, path); err != nil {
			t.Fatal(err)
		}
		if _, err := h.ForgetMemoryRecord(ctx, r.ID, "soft_delete"); err != nil {
			t.Fatal(err)
		}
		if got, ok, err := ParseDurableMemoryFile(path); !ok || err != nil || got.DeletedAt == nil {
			t.Fatalf("missing durable deleted_at: %v %v", ok, err)
		}
		if ok, err := h.ForgetMemoryRecord(ctx, r.ID, "local_only"); !ok || err != nil {
			t.Fatalf("hard cleanup: %v %v", ok, err)
		}
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("hard-forgotten Markdown survived: %v", err)
		}
		reopened, err := OpenIndex(h.Index.path)
		if err != nil {
			t.Fatal(err)
		}
		if err := reopened.Add(state.MemoryDoc{MemoryID: r.ID, Text: r.Text}); err != nil {
			t.Fatal(err)
		}
		if !reopened.blocked("", r.ID) || slices.Contains(reopened.projectionIDs(), r.ID) {
			t.Fatal("reopened lexical guard accepted replay")
		}
	})
	t.Run("session erasure follows evidence purged by local-only", func(t *testing.T) {
		s := newStore(t)
		h := graphContractStore(t, s)
		ctx := WithMemoryWriteActor(context.Background(), graphTestActor())
		if err := s.write(ctx, MemoryRecord{ID: "Tracked", Text: "trusted source"}); err != nil {
			t.Fatal(err)
		}
		r, ok, err := s.read(ctx, "Tracked")
		if err != nil || !ok {
			t.Fatalf("trusted source: %v %v", ok, err)
		}
		link := graphTestLink()
		link.Link.Kind, link.Link.DstLineageID = LinkDerivedFrom, r.LineageID
		link.Revision.Provenance.Evidence = []GraphEvidence{{"R1", EvidenceSource}, {"Tracked", EvidenceTarget}}
		applyGraphTest(t, s, link)
		// Simulate a crash after the hard-forget commit but before projection acknowledgement.
		applyGraphTest(t, s, ForgetGraphRecord{RecordID: "Tracked", Mode: "local_only"})
		if _, err := s.head("Link"); err == nil {
			t.Fatal("local only retained the link payload")
		}
		if _, ok, err := s.read(ctx, "R1"); !ok || err != nil {
			t.Fatalf("local-only erased derivative prematurely: %v %v", ok, err)
		}
		if _, err := ForgetSession(ctx, h, ForgetSessionRequest{AgentID: "main", Owner: "owner", SessionID: "GraphFixture"}, &forgetRelayFixture{sessions: []string{"GraphFixture"}}); err != nil {
			t.Fatal(err)
		}
		if _, ok, err := s.read(ctx, "R1"); ok || err != nil {
			t.Fatalf("session erasure missed prior hard-forgotten source's derivative: %v %v", ok, err)
		}
		pending := s.GraphStore.(interface {
			graphDueWork(context.Context, GraphWorkKind, time.Time, int) ([]GraphWork, error)
		})
		if jobs, err := pending.graphDueWork(ctx, GraphWorkMarkdown, time.Now(), 10); err != nil || len(jobs) != 0 {
			t.Fatalf("unfinished record cleanup after completed session erasure: %+v %v", jobs, err)
		}
	})
	t.Run("session erasure cleans dependencies and projections", func(t *testing.T) {
		ctx := context.Background()
		s := newStore(t)
		h := graphContractStore(t, s)
		p := graphTestProvenance()
		entity := MemoryEntity{ID: "E", PartitionKey: graphFixturePartition, Kind: EntityTool, CreatedAt: graphFixtureTime, Provenance: p}
		applyGraphTest(t, s, PutGraphMentions{Entity: &entity,
			Mentions: []MemoryMention{
				{ID: "M1", RecordID: "R1", Kind: EntityTool, Label: "Éditeur", ByteEnd: len("Éditeur"), Confidence: 1, Provenance: p},
				{ID: "M2", RecordID: "R2", Kind: EntityTool, Label: "Editeur", ByteEnd: len("Editeur"), Confidence: 1, Provenance: p},
			}, Assignments: []MentionAssignment{
				{RevisionID: "A1", MentionID: "M1", EntityID: "E", CreatedAt: graphFixtureTime, Provenance: p},
				{RevisionID: "A2", MentionID: "M2", EntityID: "E", CreatedAt: graphFixtureTime, Provenance: p},
			},
		})
		link := graphTestLink()
		work := graphTestWork("opaque-job")
		work.Payload = []byte(`{"nested":[{"record":"R1"}]}`)
		work.Refs = []GraphWorkRef{{"record", "R1"}}
		applyGraphTest(t, s, link, work)
		derived := graphTestLink()
		derived.Link.LinkID, derived.Link.AssertionKey, derived.Link.Kind = "Derivative", "Derivative", LinkDerivedFrom
		derived.Link.SrcLineageID, derived.Link.DstLineageID = "L3", "L1"
		derived.Revision.LinkID, derived.Revision.RevisionID = "Derivative", "Derivation"
		derived.Revision.Provenance.Evidence = []GraphEvidence{{"R3", EvidenceSource}, {"R1", EvidenceTarget}}
		applyGraphTest(t, s, derived)
		for _, doc := range []state.MemoryDoc{{MemoryID: "R1", SessionID: "GraphFixture", Text: "erasurefixture"}, {MemoryID: "R3", SessionID: "other", Text: "erasurefixture"}, {MemoryID: "R2", SessionID: "other", Text: "survivorfixture"}} {
			if err := h.Index.Add(doc); err != nil {
				t.Fatal(err)
			}
		}
		workspace := resolvedWorkspaceRoot(t.TempDir())
		topic, err := WriteDurableMemoryFile(filepath.Join(workspace, projectAgentMemoryDirName, "main"), MemoryRecord{
			ID: "R3", Text: "erasurefixture", Scope: MemoryRecordScopeProject, OriginClass: MemoryOriginOwner, SessionKind: MemorySessionInteractive,
		})
		if err != nil {
			t.Fatal(err)
		}
		receipt, err := ForgetSession(ctx, h, ForgetSessionRequest{AgentID: "main", Owner: "owner", SessionID: "physical", Aliases: []string{"GraphFixture"}, Workspaces: []string{workspace}}, &forgetRelayFixture{sessions: []string{"GraphFixture", "physical"}})
		if err != nil || receipt.CompletedAt == 0 {
			t.Fatalf("erasure receipt: %+v %v", receipt, err)
		}
		if _, err := os.Stat(topic); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("derived Markdown survived: %v", err)
		}
		for _, id := range []string{"R0", "R1", "R3"} {
			if _, found, err := s.read(ctx, id); found || err != nil {
				t.Fatalf("erased version %s: %v %v", id, found, err)
			}
		}
		for _, id := range []string{"Link", "Derivative"} {
			if _, err := s.head(id); err == nil {
				t.Fatalf("erased link %s survived", id)
			}
		}
		if _, err := s.assignment("M1"); err == nil {
			t.Fatal("erased mention assignment survived")
		}
		if aliases, err := s.aliases("E"); err != nil || len(aliases) != 1 || aliases[0].MentionID != "M2" {
			t.Fatalf("aliases=%+v, %v", aliases, err)
		}
		if work, err := s.work(); err != nil || len(work) != 0 {
			t.Fatalf("dependent work survived: %+v %v", work, err)
		}
		if _, err := s.ApplyGraphMutation(ctx, GraphMutation{Work: []GraphWork{GraphWork{Kind: GraphWorkProjection, Key: "late", Payload: []byte(`{}`), Refs: []GraphWorkRef{{"assignment", "A1"}}, DueAt: graphFixtureTime}}}, graphTestActor()); !errors.Is(err, ErrGraphNotFound) {
			t.Fatalf("erased revision accepted delayed work: %v", err)
		}
		if status, err := s.GraphStatus(ctx); err != nil || status.MemoryGraphDiagnostics.Consistency.MissingVersions != 0 {
			t.Fatalf("dangling evidence: %+v %v", status, err)
		}
		if _, err := h.CompactMemoryRecords(ctx, CompactionConfig{Now: graphFixtureTime.Add(2 * time.Hour)}); err != nil {
			t.Fatal(err)
		}
		if err := s.write(WithMemoryWriteActor(ctx, graphTestActor()), MemoryRecord{ID: "NeverSeen", Text: "new replay"}); !errors.Is(err, ErrSessionForgotten) {
			t.Fatalf("session guard lost: %v", err)
		}
		// Exercise MG2.3's actual startup backfill and work consumer, then
		// reopen the lexical projection it wrote to disk.
		now := time.Now().Add(time.Hour)
		switch authority := s.GraphStore.(type) {
		case *SQLiteBackend:
			if err := authority.RebuildFTSIndex(); err != nil {
				t.Fatal(err)
			}
			if err := h.seedSQLiteProjectionWork(ctx, authority); err != nil {
				t.Fatal(err)
			}
			if _, err := h.drainSQLiteProjectionWork(ctx, authority, now); err != nil {
				t.Fatal(err)
			}
		case *JSONGraph:
			if err := h.seedProjectionWork(ctx, authority); err != nil {
				t.Fatal(err)
			}
			if _, err := h.drainProjectionWork(ctx, authority, now); err != nil {
				t.Fatal(err)
			}
		}
		rebuilt, err := OpenIndex(h.Index.path)
		if err != nil {
			t.Fatal(err)
		}
		if hits := rebuilt.Search("erasurefixture", 10); len(hits) != 0 {
			t.Fatalf("rebuilt forgotten projection: %+v", hits)
		}
		if hits := rebuilt.Search("Editeur", 10); len(hits) != 1 || hits[0].MemoryID != "R2" {
			t.Fatalf("surviving projection: %+v", hits)
		}
	})
}

func TestSQLiteGraphStoreContract(t *testing.T) {
	runGraphStoreContract(t, func(t *testing.T) graphContractFixture { f, _ := sqliteGraphFixture(t); return f })
}

func runGraphStoreContract(t *testing.T, newStore graphContractConstructor) {
	runWorkRefForgetContract(t, newStore)
	t.Run("agent explicit link ownership", func(t *testing.T) {
		s := newStore(t)
		ctx := t.Context()
		a := GraphActor{ID: "agent:Writer", AgentID: "Writer", PartitionKey: graphFixturePartition, Now: graphFixtureTime}
		other := GraphActor{ID: "agent:writer", AgentID: "writer", PartitionKey: graphFixturePartition, Now: graphFixtureTime}
		put := graphTestLink()
		put.Link.Producer = string(GraphSourceAgent)
		put.Revision.Provenance.SourceClass, put.Revision.Provenance.ActorID = GraphSourceAgent, a.ID
		apply := func(actor GraphActor, change GraphChange, want error) {
			t.Helper()
			if _, err := s.ApplyGraphMutation(ctx, GraphMutation{Change: change}, actor); !errors.Is(err, want) {
				t.Fatalf("%T: %v, want %v", change, err, want)
			}
		}
		apply(other, put, ErrGraphForbidden)
		apply(a, put, nil)
		l, err := s.GraphStore.(graphEditReader).editLink(ctx, put.Link.LinkID)
		if err != nil || l.Producer != "agent" || l.AssertionKey != put.Link.AssertionKey {
			t.Fatalf("stored assertion: %+v %v", l, err)
		}
		rm := RemoveGraphLink{LinkID: l.LinkID, ExpectedRevisionID: put.Revision.RevisionID, RevisionID: "removed", CreatedAt: graphFixtureTime.Add(time.Second)}
		apply(other, rm, ErrGraphForbidden)
		apply(a, rm, nil)
		head, err := s.head(l.LinkID)
		if err != nil || head.State != LinkRemoved || head.Provenance.ActorID != a.ID {
			t.Fatalf("removed assertion: %+v %v", head, err)
		}
	})
	t.Helper()
	runGraphForgetContract(t, newStore)
	runReflectionContract(t, newStore)
	t.Run("companion sync envelope and object mapping", func(t *testing.T) { runSyncEnvelopeContract(t, newStore(t).GraphStore.(SyncObjectStore)) })
	t.Run("trusted record creation, immutable revisions and pin", func(t *testing.T) {
		s := newStore(t)
		ctx := context.Background()
		actor := graphTestActor()
		original := MemoryRecord{ID: "Record", Text: "original text", Source: MemorySource{SessionID: "untrusted claim"}}
		if err := s.write(ctx, original); !errors.Is(err, ErrGraphForbidden) {
			t.Fatalf("unbound write: %v", err)
		}
		if err := s.write(WithMemoryWriteActor(ctx, actor), original); err != nil {
			t.Fatal(err)
		}
		if r := applyGraphTest(t, s, CreateGraphRecord{Record: original}); len(r.Changed) != 0 {
			t.Fatal(r)
		}
		wantGraphErr(t, s, CreateGraphRecord{Record: MemoryRecord{ID: original.ID, Text: "different"}}, ErrGraphConflict)
		get := func(id string) MemoryRecord {
			t.Helper()
			r, ok, err := s.read(ctx, id)
			if !ok || err != nil {
				t.Fatalf("read %s: %v %v", id, ok, err)
			}
			return r
		}
		before := get(original.ID)
		if before.LineageID == "" || before.PartitionKey != actor.PartitionKey || before.Source.SessionID != "GraphFixture" {
			t.Fatalf("untrusted binding: %+v", before)
		}
		for _, patch := range []map[string]any{{"scope": "user"}, {"partition_key": "other"}, {"session_id": "other"}} {
			wantGraphErr(t, s, ReviseGraphRecord{ExpectedRecordID: before.ID, Patch: patch}, ErrGraphInvalid)
		}
		r := applyGraphTest(t, s, ReviseGraphRecord{ExpectedRecordID: before.ID, Patch: map[string]any{"pinned": true}})
		l, err := s.lineage(before.LineageID)
		if err != nil || l.HeadRecordID != before.ID || !l.Pinned || l.PinnedAt == nil || !l.PinnedAt.Equal(actor.Now) ||
			l.PinnedBy != actor.ID || !get(before.ID).Pinned || len(r.Changed) != 1 || r.Changed[0].Kind != "lineage" {
			t.Fatalf("pin created a version or lost attribution: %+v %+v %v", l, r, err)
		}
		if r := applyGraphTest(t, s, ReviseGraphRecord{ExpectedRecordID: before.ID, Patch: map[string]any{"pinned": true}}); len(r.Changed) != 0 {
			t.Fatal(r)
		}
		head := before
		for _, patch := range []map[string]any{{"text": "new content"}, {"tags": []string{"changed"}}, {"subject": "new subject"}, {"type": "decision"}, {"confidence": 0.81}} {
			applyGraphTest(t, s, ReviseGraphRecord{ExpectedRecordID: head.ID, Patch: patch})
			prior := get(head.ID)
			if prior.SupersededBy == "" || prior.Text != head.Text || !prior.CreatedAt.Equal(head.CreatedAt) || !reflect.DeepEqual(prior.Tags, head.Tags) {
				t.Fatalf("predecessor rewritten: %+v before %+v", prior, head)
			}
			head = get(prior.SupersededBy)
			if !head.Pinned || head.LineageID != before.LineageID || head.PartitionKey != before.PartitionKey {
				t.Fatalf("successor widened or lost pin: %+v", head)
			}
		}
		wantGraphErr(t, s, ReviseGraphRecord{ExpectedRecordID: before.ID, Patch: map[string]any{"text": "stale"}}, ErrGraphConflict)
		applyGraphTest(t, s, ForgetGraphRecord{RecordID: head.ID})
		l, err = s.lineage(before.LineageID)
		if err != nil || l.RetiredAt == nil || l.HeadRecordID != head.ID || get(head.ID).DeletedAt == nil {
			t.Fatalf("soft delete advanced or failed to retire the selected head: %+v %v", l, err)
		}
		applyGraphTest(t, s, ForgetGraphRecord{RecordID: head.ID, Mode: "local_only"})
		if _, ok, err := s.read(ctx, head.ID); ok || err != nil {
			t.Fatalf("purged record found=%v err=%v", ok, err)
		}
		wantGraphErr(t, s, CreateGraphRecord{Record: MemoryRecord{ID: head.ID, Text: "replay"}}, ErrSessionForgotten)
	})
	t.Run("forgotten session guard precedes graph denials", func(t *testing.T) {
		s := newStore(t)
		ctx := context.Background()
		actor := graphTestActor()
		actor.PartitionKey = `mg1:["local","ForgottenAlias"]`
		for _, id := range []string{"UnseenId", "BothDenied"} {
			change := CreateGraphRecord{Record: MemoryRecord{ID: id, Text: "guarded", Source: MemorySource{SessionID: "Bypass"}}}
			r, err := s.ApplyGraphMutation(ctx, GraphMutation{Change: change, Work: []GraphWork{graphTestWork(id)}}, actor)
			if !errors.Is(err, ErrSessionForgotten) || len(r.Changed) != 0 {
				t.Fatalf("%s: %+v %v", id, r, err)
			}
			if _, found, err := s.read(ctx, id); err != nil || found {
				t.Fatalf("guarded row persisted: %v %v", found, err)
			}
		}
		if work, err := s.work(); err != nil || len(work) != 0 {
			t.Fatalf("guarded work persisted: %v %v", work, err)
		}
		applyGraphTest(t, s, CreateGraphRecord{Record: MemoryRecord{ID: "Good", Text: "ordinary", Source: MemorySource{SessionID: "ForgottenAlias"}}})
	})
	t.Run("legacy quarantine remains non-graph", func(t *testing.T) { newStore(t).assertQuarantine(t) })
	t.Run("immutable link history, terminal removal and work", func(t *testing.T) {
		s := newStore(t)
		create := graphTestLink()
		create.Link.LinkID, create.Revision.LinkID = " Link ", " Link "
		w := graphTestWork("Rev1")
		if got := applyGraphTest(t, s, create, w); len(got.Changed) != 2 {
			t.Fatalf("receipt: %+v", got)
		}
		if got := applyGraphTest(t, s, create, w); len(got.Changed) != 0 {
			t.Fatalf("replay: %+v", got)
		}
		different := create
		different.Revision.Confidence = 0.2
		wantGraphErr(t, s, different, ErrGraphConflict)
		next := create
		next.Revision.RevisionID, next.Revision.PreviousRevisionID = "Rev2", "Rev1"
		next.Revision.Confidence = 0.7
		applyGraphTest(t, s, next)
		if got := applyGraphTest(t, s, create, w); len(got.Changed) != 0 {
			t.Fatalf("past replay: %+v", got)
		}
		stale := next
		stale.Revision.RevisionID = "Stale"
		wantGraphErr(t, s, stale, ErrGraphConflict)
		remove := next
		remove.Revision.RevisionID, remove.Revision.PreviousRevisionID = "Rev3", "Rev2"
		remove.Revision.State = LinkRemoved
		removeRequest := RemoveGraphLink{LinkID: "Link", ExpectedRevisionID: "Rev2", RevisionID: "Rev3", CreatedAt: graphFixtureTime}
		applyGraphTest(t, s, removeRequest)
		if got := applyGraphTest(t, s, removeRequest); len(got.Changed) != 0 {
			t.Fatalf("remove request replay: %+v", got)
		}
		if got := applyGraphTest(t, s, RemoveGraphLink{LinkID: "Link", ExpectedRevisionID: "Rev3"}); len(got.Changed) != 0 {
			t.Fatalf("remove retry with returned revision: %+v", got)
		}
		wantGraphErr(t, s, RemoveGraphLink{LinkID: "Link", ExpectedRevisionID: "Rev1"}, ErrGraphConflict)
		if got := applyGraphTest(t, s, remove); len(got.Changed) != 0 {
			t.Fatalf("terminal replay: %+v", got)
		}
		resurrect := remove
		resurrect.Revision.RevisionID, resurrect.Revision.PreviousRevisionID = "Rev4", "Rev3"
		resurrect.Revision.State = LinkActive
		wantGraphErr(t, s, resurrect, ErrGraphConflict)
		duplicate := graphTestLink()
		duplicate.Link.LinkID, duplicate.Revision.LinkID, duplicate.Revision.RevisionID = "Other", "Other", "OtherRev"
		wantGraphErr(t, s, duplicate, ErrGraphConflict)
		head, err := s.head("Link")
		if err != nil || head.RevisionID != "Rev3" || head.State != LinkRemoved {
			t.Fatalf("head=%+v err=%v", head, err)
		}
		rows, err := s.work()
		if err != nil || len(rows) != 1 || rows[0].Key != "Rev1" || !reflect.DeepEqual(rows[0].Payload, w.Payload) {
			t.Fatalf("work=%+v err=%v", rows, err)
		}
	})
	t.Run("validations", func(t *testing.T) {
		s := newStore(t)
		for _, mutate := range []func(*PutGraphLink){
			func(x *PutGraphLink) { x.Revision.Confidence = math.NaN() },
			func(x *PutGraphLink) { x.Revision.Confidence = math.Inf(1) },
			func(x *PutGraphLink) { x.Link.Kind = LinkMentions },
			func(x *PutGraphLink) { x.Link.DstLineageID = x.Link.SrcLineageID },
			func(x *PutGraphLink) {
				x.Revision.ValidFrom = &graphFixtureTime
				x.Revision.ValidUntil = &graphFixtureTime
			},
		} {
			v := graphTestLink()
			mutate(&v)
			wantGraphErr(t, s, v, ErrGraphInvalid)
		}
		v := graphTestLink()
		v.Link.DstLineageID = "Unknown"
		wantGraphErr(t, s, v, ErrGraphNotFound)
		other := graphTestActor()
		other.PartitionKey = `mg1:["local","AnotherPartition"]`
		ctx := context.Background()
		if err := s.write(WithMemoryWriteActor(ctx, other), MemoryRecord{ID: "OtherPartitionRecord", Text: "private"}); err != nil {
			t.Fatal(err)
		}
		cross, found, err := s.read(ctx, "OtherPartitionRecord")
		if err != nil || !found {
			t.Fatal(found, err)
		}
		v.Link.DstLineageID = cross.LineageID
		wantGraphErr(t, s, v, ErrGraphNotFound)
		p := graphTestProvenance()
		bad := PutGraphMentions{Mentions: []MemoryMention{{ID: "bad", RecordID: "R1", Kind: EntityTool, Label: "É", ByteStart: 1, ByteEnd: 2, Confidence: 1, Provenance: p}}}
		wantGraphErr(t, s, bad, ErrGraphInvalid)
	})
	t.Run("same-lineage supersession requires distinct versions", func(t *testing.T) {
		s := newStore(t)
		v := graphTestLink()
		v.Link.Kind, v.Link.DstLineageID = LinkSupersedes, v.Link.SrcLineageID
		v.Revision.Provenance.Evidence = []GraphEvidence{{"R1", EvidenceSource}, {"R1", EvidenceTarget}}
		wantGraphErr(t, s, v, ErrGraphInvalid)
		v.Revision.Provenance.Evidence[1].RecordID = "R0"
		applyGraphTest(t, s, v)
	})
	t.Run("mention assignments, split and undo", func(t *testing.T) {
		s := newStore(t)
		p := graphTestProvenance()
		entity := MemoryEntity{ID: "E1", PartitionKey: graphFixturePartition, Kind: EntityTool, CreatedAt: graphFixtureTime, Provenance: p}
		m1 := MemoryMention{ID: "M2", RecordID: "R1", Kind: EntityTool, Label: "Éditeur", ByteEnd: len("Éditeur"), Confidence: .93, Provenance: p}
		m2 := MemoryMention{ID: "M1", RecordID: "R2", Kind: EntityTool, Label: "Editeur", ByteEnd: len("Editeur"), Confidence: .95, Provenance: p}
		a := MentionAssignment{RevisionID: "A", MentionID: m1.ID, EntityID: entity.ID, CreatedAt: graphFixtureTime, Provenance: p}
		a2 := a
		a2.RevisionID, a2.MentionID = "A2", m2.ID
		add := PutGraphMentions{Mentions: []MemoryMention{m1, m2}, Entity: &entity, Assignments: []MentionAssignment{a, a2}}
		applyGraphTest(t, s, add)
		if got := applyGraphTest(t, s, add); len(got.Changed) != 0 {
			t.Fatalf("mention replay: %+v", got)
		}
		modified := a
		modified.EntityID = ""
		wantGraphErr(t, s, PutGraphMentions{Assignments: []MentionAssignment{modified}}, ErrGraphConflict)
		checkAliases := func(id string, want ...string) {
			t.Helper()
			as, err := s.aliases(id)
			if err != nil || len(as) != len(want) {
				t.Fatalf("aliases=%+v want=%v err=%v", as, want, err)
			}
			for i, d := range want {
				if as[i].DisplayLabel != d {
					t.Fatalf("aliases=%+v want=%v", as, want)
				}
			}
		}
		checkAliases("E1", "Éditeur", "Editeur")
		e2 := entity
		e2.ID = "E2"
		unrecorded := a
		unrecorded.PreviousRevisionID, unrecorded.RevisionID, unrecorded.EntityID = a.RevisionID, "Unrecorded", e2.ID
		wantGraphErr(t, s, PutGraphMentions{Entity: &e2, Assignments: []MentionAssignment{unrecorded}}, ErrGraphInvalid)
		out := a
		out.EntityID, out.PreviousRevisionID, out.RevisionID, out.DecisionID = "E2", "A", "B", "Split"
		split := ResolveGraphAssignments{EntityDecision{"Split", graphFixturePartition, EntitySplit, "", graphFixtureTime, p,
			[]MentionAssignmentChange{{a, out}}}, &e2}
		applyGraphTest(t, s, split)
		if got := applyGraphTest(t, s, split); len(got.Changed) != 0 {
			t.Fatalf("decision replay: %+v", got)
		}
		checkAliases("E1", "Editeur")
		checkAliases("E2", "Éditeur")
		back := out
		back.RevisionID, back.PreviousRevisionID, back.EntityID, back.DecisionID = "C", "B", "E1", "Undo"
		back.CreatedAt = graphFixtureTime.Add(time.Hour)
		undo := ResolveGraphAssignments{Decision: EntityDecision{"Undo", graphFixturePartition, EntityUndo, "Split", back.CreatedAt, p,
			[]MentionAssignmentChange{{out, back}}}}
		applyGraphTest(t, s, undo)
		checkAliases("E1", "Éditeur", "Editeur")
		checkAliases("E2")
		stale := undo
		stale.Decision.ID = "UndoAgain"
		stale.Decision.Changes = []MentionAssignmentChange{{out, back}}
		stale.Decision.Changes[0].After.DecisionID = "UndoAgain"
		stale.Decision.Changes[0].After.RevisionID = "D"
		wantGraphErr(t, s, stale, ErrGraphConflict)
		assignment, err := s.assignment(m1.ID)
		if err != nil || assignment.RevisionID != "C" {
			t.Fatalf("assignment=%+v err=%v", assignment, err)
		}
	})
	t.Run("concurrent compare and set", func(t *testing.T) {
		s := newStore(t)
		create := graphTestLink()
		applyGraphTest(t, s, create)
		ready := make(chan struct{})
		results := make(chan error, 2)
		var workers sync.WaitGroup
		for _, id := range []string{"WinnerA", "WinnerB"} {
			workers.Add(1)
			go func() {
				defer workers.Done()
				v := create
				v.Revision.RevisionID, v.Revision.PreviousRevisionID = id, "Rev1"
				<-ready
				_, err := s.ApplyGraphMutation(context.Background(), GraphMutation{Change: v}, graphTestActor())
				results <- err
			}()
		}
		close(ready)
		workers.Wait()
		close(results)
		var ok, conflict int
		for err := range results {
			switch {
			case err == nil:
				ok++
			case errors.Is(err, ErrGraphConflict):
				conflict++
			default:
				t.Fatal(err)
			}
		}
		if ok != 1 || conflict != 1 {
			t.Fatalf("successes=%d conflicts=%d", ok, conflict)
		}
	})
}

func TestSQLiteGraphMutationAbortRollsBack(t *testing.T) {
	s, b := sqliteGraphFixture(t)
	create := graphTestLink()
	applyGraphTest(t, s, create)
	next := create
	next.Revision.RevisionID, next.Revision.PreviousRevisionID = "Rev2", "Rev1"
	if _, err := b.db.Exec(`CREATE TRIGGER graph_test_abort BEFORE INSERT ON memory_graph_work
 BEGIN SELECT RAISE(ABORT,'injected graph fault'); END`); err != nil {
		t.Fatal(err)
	}
	r, err := b.ApplyGraphMutation(context.Background(), GraphMutation{next, []GraphWork{graphTestWork("Rev2")}}, graphTestActor())
	if err == nil || !strings.Contains(err.Error(), "injected graph fault") || len(r.Changed) != 0 {
		t.Fatalf("receipt=%+v err=%v", r, err)
	}
	head, err := s.head("Link")
	if err != nil || head.RevisionID != "Rev1" {
		t.Fatalf("head=%+v err=%v", head, err)
	}
	for _, q := range []string{
		`SELECT count(*) FROM memory_graph_link_revisions WHERE revision_id='Rev2'`,
		`SELECT count(*) FROM memory_graph_evidence WHERE revision_id='Rev2'`,
		`SELECT count(*) FROM memory_graph_work`,
	} {
		var count int
		if err := b.db.QueryRow(q).Scan(&count); err != nil || count != 0 {
			t.Fatalf("%s: count=%d err=%v", q, count, err)
		}
	}
	if _, err := b.db.Exec(`DROP TRIGGER graph_test_abort`); err != nil {
		t.Fatal(err)
	}
	applyGraphTest(t, s, next, graphTestWork("Rev2"))
}

func TestSQLiteGraphDDLAndConnectionSettings(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "memory #1%.sqlite")
	b, err := OpenSQLiteBackend(path)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if err := b.ensureGraphSchema(ctx); err != nil {
		t.Fatal(err)
	}
	var version int
	if err := b.db.QueryRow(`SELECT version FROM schema_version`).Scan(&version); err != nil || version != 2 {
		t.Fatalf("version=%d err=%v", version, err)
	}
	c1, err := b.db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer c1.Close()
	c2, err := b.db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()
	for _, c := range []*sql.Conn{c1, c2} {
		for pragma, want := range map[string]int{"busy_timeout": sqliteBusyTimeoutMs, "synchronous": 1} {
			var got int
			if err := c.QueryRowContext(ctx, "PRAGMA "+pragma).Scan(&got); err != nil || got != want {
				t.Fatalf("%s=%d err=%v", pragma, got, err)
			}
		}
	}
	if _, err := c2.ExecContext(ctx, `PRAGMA busy_timeout=0`); err != nil {
		t.Fatal(err)
	}
	tx, err := c1.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := c2.ExecContext(ctx, `INSERT INTO memory_graph_denials VALUES('record','R',0)`); err == nil || !strings.Contains(err.Error(), "locked") {
		t.Fatalf("write before tx performed any statements: %v", err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO memory_lineages(id,partition_key,pinned,created_at) VALUES('L','P',2,0)`,
		`INSERT INTO memory_graph_sync_operations(space,operation_id,event_id,object_kind,object_id,envelope_json,state,created_at)
   VALUES('S','O','E','link','L','{}','wrong',0)`,
		`INSERT INTO memory_graph_sync_events(space,event_id,event_kind,created_at,disposition,event_json) VALUES('S','E',1,0,'invalid','{}')`,
		`INSERT INTO memory_graph_sync_outcomes(space,event_id,relay_url,accepted) VALUES('S','E','relay',2)`,
	} {
		if _, err := c1.ExecContext(ctx, q); err == nil || !strings.Contains(err.Error(), "constraint") {
			t.Fatalf("expected constraint: %s: %v", q, err)
		}
	}
	for _, q := range []string{
		`INSERT INTO memory_graph_sync_operations(space,operation_id,event_id,object_kind,object_id,envelope_json,state,created_at)
   VALUES('S','O','E','link','L','{}','pending',0)`,
		`INSERT INTO memory_graph_sync_pending VALUES('S','missing','O')`,
		`INSERT INTO memory_graph_sync_events(space,event_id,event_kind,created_at,disposition,event_json) VALUES('S','E',30174,0,'unverified','{}')`,
	} {
		if _, err := c1.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
}

func TestGraphListRecordsContract(t *testing.T) {
	for _, backend := range []string{"sqlite", "json"} {
		t.Run(backend, func(t *testing.T) {
			var fixture graphContractFixture
			if backend == "sqlite" {
				fixture, _ = sqliteGraphFixture(t)
			} else {
				fixture = jsonGraphContractFixture(t)
			}
			ctx := t.Context()
			binding := PartitionBinding{OwnerPubKey: strings.Repeat("a", 64), AgentID: "main"}
			key, err := binding.Key("agent")
			if err != nil {
				t.Fatal(err)
			}
			actor := GraphActor{ID: "agent:main", AgentID: "main", PartitionKey: key}
			for _, id := range []string{"new-a", "new-z", "filtered"} {
				r := MemoryRecord{ID: id, Scope: "agent", Text: id, Tags: []string{"wanted"}}
				if id == "filtered" {
					r.Tags = []string{"other"}
				}
				if _, err := fixture.ApplyGraphMutation(ctx, GraphMutation{Change: CreateGraphRecord{Record: r}}, actor); err != nil {
					t.Fatal(err)
				}
			}
			access := NewMemoryAccess(AccessBinding{PartitionBinding: binding, Agents: []string{"main"}})
			filter := GraphRecordFilter{Scopes: []string{"agent"}, Tags: []string{"wanted"}, Limit: 1}
			first, err := fixture.ListRecords(ctx, filter, access)
			if err != nil || len(first.Records) != 1 || first.NextCursor != first.Records[0].LineageID {
				t.Fatalf("first: %+v, %v", first, err)
			}
			filter.AfterLineageID = first.NextCursor
			next, err := fixture.ListRecords(ctx, filter, access)
			if err != nil || len(next.Records) != 1 || next.NextCursor != "" || next.Records[0].LineageID <= first.NextCursor {
				t.Fatalf("next: %+v, %v", next, err)
			}
			binding.OwnerPubKey = strings.Repeat("b", 64)
			denied, err := fixture.ListRecords(ctx, GraphRecordFilter{}, NewMemoryAccess(AccessBinding{PartitionBinding: binding, Agents: []string{"main"}}))
			if err != nil || len(denied.Records) != 0 || denied.NextCursor != "" {
				t.Fatalf("denied owner: %+v, %v", denied, err)
			}
		})
	}
}

func TestSQLiteGraphDeferredOperations(t *testing.T) {
	b := newUnifiedTestSQLiteBackend(t)
	ctx := context.Background()
	for _, change := range []GraphChange{ApplyGraphImport{}} {
		if _, err := b.ApplyGraphMutation(ctx, GraphMutation{Change: change}, graphTestActor()); !isGraphUnavailable(err) {
			t.Fatalf("%T: expected typed unavailable, got %v", change, err)
		}
	}
	page, readErr := b.ReadGraph(ctx, GraphQuery{}, MemoryAccess{})
	if readErr != nil || len(page.Nodes) != 0 || len(page.Edges) != 0 || page.Truncated {
		t.Fatalf("ready graph without read admission: %+v, %v", page, readErr)
	}
	list, listErr := b.ListRecords(ctx, GraphRecordFilter{}, MemoryAccess{})
	if listErr != nil || len(list.Records) != 0 || list.NextCursor != "" {
		t.Fatalf("list without authority to read: %+v, %v", list, listErr)
	}
	status, err := b.GraphStatus(ctx)
	if err != nil || !status.Ready || status.Authority != "sqlite" || status.SchemaVersion != 2 || status.MemoryGraphDiagnostics == nil {
		t.Fatalf("GraphStatus: %+v, %v", status, err)
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := b.ReadGraph(ctx, GraphQuery{}, MemoryAccess{}); !isGraphUnavailable(err) {
		t.Fatalf("closed graph: expected typed unavailable, got %v", err)
	}
}

func isGraphUnavailable(err error) bool {
	var unavailable *GraphUnavailableError
	return errors.As(err, &unavailable)
}

func TestSQLiteGraphDecisionAbortRollsBack(t *testing.T) {
	s, b := sqliteGraphFixture(t)
	p := graphTestProvenance()
	a := MentionAssignment{RevisionID: "A1", MentionID: "M1", EntityID: "E1", CreatedAt: graphFixtureTime, Provenance: p}
	a2 := a
	a2.RevisionID, a2.MentionID = "A2", "M2"
	e := MemoryEntity{ID: "E1", PartitionKey: graphFixturePartition, Kind: EntityTool, CreatedAt: graphFixtureTime, Provenance: p}
	applyGraphTest(t, s, PutGraphMentions{
		Entity: &e,
		Mentions: []MemoryMention{
			{ID: "M1", RecordID: "R1", Kind: EntityTool, Label: "Éditeur", ByteEnd: len("Éditeur"), Confidence: 1, Provenance: p},
			{ID: "M2", RecordID: "R2", Kind: EntityTool, Label: "Editeur", ByteEnd: len("Editeur"), Confidence: 1, Provenance: p},
		},
		Assignments: []MentionAssignment{a, a2},
	})
	e2 := e
	e2.ID = "E2"
	after1, after2 := a, a2
	after1.RevisionID, after1.PreviousRevisionID, after1.EntityID, after1.DecisionID = "B1", "A1", "E2", "Split"
	after2.RevisionID, after2.PreviousRevisionID, after2.EntityID, after2.DecisionID = "B2", "A2", "E2", "Split"
	split := ResolveGraphAssignments{NewEntity: &e2, Decision: EntityDecision{
		ID: "Split", PartitionKey: graphFixturePartition, Operation: EntitySplit, CreatedAt: graphFixtureTime, Provenance: p,
		Changes: []MentionAssignmentChange{{a, after1}, {a2, after2}},
	}}
	if _, err := b.db.Exec(`CREATE TRIGGER graph_test_assignment_abort BEFORE INSERT ON memory_graph_assignments
 WHEN new.revision_id='B2' BEGIN SELECT RAISE(ABORT,'injected assignment fault'); END`); err != nil {
		t.Fatal(err)
	}
	receipt, err := b.ApplyGraphMutation(context.Background(), GraphMutation{Change: split}, graphTestActor())
	if err == nil || !strings.Contains(err.Error(), "injected assignment fault") || len(receipt.Changed) != 0 {
		t.Fatalf("receipt=%+v err=%v", receipt, err)
	}
	for _, prior := range []MentionAssignment{a, a2} {
		head, err := s.assignment(prior.MentionID)
		if err != nil || !reflect.DeepEqual(head, prior) {
			t.Fatalf("head=%+v err=%v", head, err)
		}
	}
	aliases, err := s.aliases("E1")
	if err != nil || len(aliases) != 2 {
		t.Fatalf("aliases=%+v err=%v", aliases, err)
	}
	for _, q := range []string{
		`SELECT count(*) FROM memory_graph_entities WHERE id='E2'`,
		`SELECT count(*) FROM memory_graph_decisions WHERE id='Split'`,
		`SELECT count(*) FROM memory_graph_assignments WHERE revision_id IN ('B1','B2')`,
		`SELECT count(*) FROM memory_graph_aliases WHERE entity_id='E2'`,
		`SELECT count(*) FROM memory_graph_evidence WHERE revision_id IN ('B1','B2','Split')`,
	} {
		var count int
		if err := b.db.QueryRow(q).Scan(&count); err != nil || count != 0 {
			t.Fatalf("%s: count=%d err=%v", q, count, err)
		}
	}
}
