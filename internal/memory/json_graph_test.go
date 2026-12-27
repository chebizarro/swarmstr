package memory

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"metiq/internal/memory/lancedb"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"metiq/internal/store/state"
)

func jsonGraphContractFixture(t *testing.T) graphContractFixture {
	t.Helper()
	ctx := context.Background()
	idx, err := OpenIndex(filepath.Join(t.TempDir(), "index.json"))
	if err != nil {
		t.Fatal(err)
	}
	idx.lifecycle.Forgotten = map[string]forgetEntry{"receipt": {Aliases: []string{"ForgottenAlias"}}}
	g, err := OpenJSONGraph(ctx, filepath.Join(t.TempDir(), "graph.json"), JSONGraphLegacySources{Index: idx})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { g.Close() })
	s := g.current.Load().copy()
	s.Denials = append(s.Denials, jsonGraphDenial{Kind: "record", ID: "BothDenied"})
	for i, row := range [][3]string{{"R1", "L1", "Éditeur"}, {"R2", "L2", "Editeur"}, {"R3", "L3", "Third"}, {"R0", "L1", "Older"}} {
		r := MemoryRecord{ID: row[0], LineageID: row[1], Text: row[2], Type: MemoryRecordTypeFact, Scope: MemoryRecordScopeLocal,
			PartitionKey: graphFixturePartition, CreatedAt: graphFixtureTime.AddDate(0, 0, i), UpdatedAt: graphFixtureTime}
		s.Records[r.ID] = r
		if r.ID != "R0" {
			s.Lineages[r.LineageID] = MemoryLineage{ID: r.LineageID, PartitionKey: r.PartitionKey, HeadRecordID: r.ID, CreatedAt: r.CreatedAt}
		}
	}
	if err := g.commit(ctx, s); err != nil {
		t.Fatal(err)
	}
	return graphContractFixture{
		GraphStore: g, read: g.GetMemoryRecord, write: g.WriteMemoryRecord, assertQuarantine: assertJSONContractQuarantine,
		lineage: func(id string) (MemoryLineage, error) {
			l, ok := g.current.Load().Lineages[id]
			if !ok {
				return l, ErrGraphNotFound
			}
			return l, nil
		},
		head: func(id string) (MemoryLinkRevision, error) {
			s := g.current.Load()
			r, ok := s.LinkRevisions[s.Links[id].HeadRevisionID]
			if !ok {
				return r, ErrGraphNotFound
			}
			return r, nil
		},
		assignment: func(id string) (MentionAssignment, error) {
			s := g.current.Load()
			a, ok := s.Assignments[s.Mentions[id].HeadAssignmentID]
			if !ok {
				return a, ErrGraphNotFound
			}
			return a, nil
		},
		aliases: func(id string) ([]EntityAlias, error) { return g.graphAliases(ctx, id) },
		work:    func() ([]GraphWork, error) { return g.graphDueWork(ctx, GraphWorkProjection, graphFixtureTime, 20) },
	}
}

func TestJSONGraphStoreContract(t *testing.T) { runGraphStoreContract(t, jsonGraphContractFixture) }

func assertSQLiteContractQuarantine(t *testing.T) {
	b := migrationFixture(t, true)
	legacyVersion(t, b, "Old", "New", nil, false, "memory_scope:user", "memory_agent:main")
	legacyVersion(t, b, "New", "", nil, false)
	store, err := OpenSQLiteBackendWithRecoveryOptions(b.path, SQLiteRecoveryOptions{LegacyWriteBindingsSet: true,
		LegacyWriteBindings: LegacyWriteBindings{AgentIDs: []string{"main"}, SoleResidentPubKey: legacyOwner}, BackupEnabledSet: true})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	var count int
	if err := store.db.QueryRow(`SELECT count(*) FROM memory_legacy_assertion_quarantine WHERE src_record_id='New' AND dst_record_id='Old' AND reason='cross_partition' AND origin='superseded_by'`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("quarantine assertion=%d err=%v", count, err)
	}
	if err := store.db.QueryRow(`SELECT count(*) FROM memory_graph_links`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("graph links=%d err=%v", count, err)
	}
	verifyGraphContractQuarantine(t, ctx, store, store.GetMemoryRecord)
}

func assertJSONContractQuarantine(t *testing.T) {
	idx, err := OpenIndex(filepath.Join(t.TempDir(), "index.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, doc := range []state.MemoryDoc{
		{MemoryID: "Old", Text: "older", Unix: 10, SupersededBy: "New", Keywords: []string{"memory_scope:user", "memory_agent:main"}},
		{MemoryID: "New", Text: "newer", Unix: 11},
	} {
		if err := idx.Add(doc); err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	g, err := OpenJSONGraph(ctx, filepath.Join(t.TempDir(), "graph.json"), JSONGraphLegacySources{Index: idx, Bindings: LegacyWriteBindings{AgentIDs: []string{"main"}, SoleResidentPubKey: legacyOwner}})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	s := g.current.Load()
	q := s.QuarantinedAssertions
	if len(q) != 1 || q[0].Src != "New" || q[0].Dst != "Old" || q[0].Origin != "superseded_by" ||
		q[0].Reason != "cross_partition" || len(q[0].Evidence) != 2 || len(s.Links) != 0 {
		t.Fatalf("lost quarantined evidence or created a live link: %+v", q)
	}
	verifyGraphContractQuarantine(t, ctx, g, g.GetMemoryRecord)
}

func verifyGraphContractQuarantine(t *testing.T, ctx context.Context, s GraphStore, read func(context.Context, string) (MemoryRecord, bool, error)) {
	t.Helper()
	for _, id := range []string{"New", "Old"} {
		if r, ok, err := read(ctx, id); ok || err != nil {
			t.Fatalf("quarantine or originally hidden record leaked: %+v %v %v", r, ok, err)
		}
	}
	actor := GraphActor{ID: "system:test", PartitionKey: QuarantinePartitionKey, Now: graphFixtureTime}
	_, err := s.ApplyGraphMutation(ctx, GraphMutation{Change: CreateGraphRecord{Record: MemoryRecord{ID: "NewUnbound", Text: "untrusted"}}}, actor)
	if !errors.Is(err, ErrGraphForbidden) {
		t.Fatalf("new writes into quarantine: %v", err)
	}
}

func TestJSONGraphLegacyImportOnceAndDisagreement(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	idx, err := OpenIndex(filepath.Join(dir, "index.json"))
	if err != nil {
		t.Fatal(err)
	}
	doc := state.MemoryDoc{MemoryID: "Shared", Text: "local JSON", Unix: 10, SessionID: "source", Keywords: []string{"memory_scope:user", "memory_agent:main"}}
	if err := idx.Add(doc); err != nil {
		t.Fatal(err)
	}
	idx.lifecycle.Forgotten = map[string]forgetEntry{"receipt": {Aliases: []string{"OldAlias"}, IDs: []string{"Gone"}}}
	opts := JSONGraphLegacySources{Index: idx, Bindings: LegacyWriteBindings{AgentIDs: []string{"main"}, SoleResidentPubKey: legacyOwner,
		Sessions: map[string]LegacySessionBinding{"OldAlias": {SessionID: "Canonical", AgentID: "main"}, "OtherAlias": {SessionID: "Canonical", AgentID: "main"}}},
		Projections: map[string][]IndexedMemory{"local-vector": {
			{MemoryID: "Shared", Text: "disagrees"},
			{MemoryID: "LocalOnly", Text: "no binding", Unix: 10},
			{MemoryID: "Forgotten", Text: "must never be copied", SessionID: "OtherAlias"},
			{MemoryID: "Gone", Text: "must never be copied"},
		}}}
	path := filepath.Join(dir, "graph.json")
	g, err := OpenJSONGraph(ctx, path, opts)
	if err != nil {
		t.Fatal(err)
	}
	s := g.current.Load()
	if len(s.Records) != 2 || s.Records["Shared"].Text != doc.Text || s.Records["Shared"].Summary != "" || len(s.Records["Shared"].Tags) != 0 ||
		s.Records["LocalOnly"].PartitionKey != QuarantinePartitionKey || len(s.LegacyConflicts) != 1 ||
		s.LegacyConflicts[0].Preferred != "json-index" || s.LegacyConflicts[0].RecordID != "Shared" {
		t.Fatalf("migration: records=%+v conflicts=%+v", s.Records, s.LegacyConflicts)
	}
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	doc.Text = "later mutation in projection"
	if err := idx.Add(doc); err != nil {
		t.Fatal(err)
	}
	again, err := OpenJSONGraph(ctx, path, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer again.Close()
	s = again.current.Load()
	if s.Records["Shared"].Text != "local JSON" || !s.forgotten["Canonical"] || !s.forgotten["OtherAlias"] || len(s.LegacyConflicts) != 1 {
		t.Fatalf("import repeated or guard not persisted: %+v", s.Migration)
	}
}

func TestJSONGraphRefusesCorruptAndFutureSchema(t *testing.T) {
	for name, raw := range map[string]string{
		"syntax":    `{"schema_version":1,`,
		"future":    `{"schema_version":4}`,
		"null":      `null`,
		"missing":   `{"schema_version":1,"generation":0}`,
		"duplicate": `{"schema_version":1,"schema_version":2}`,
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "graph.json")
			if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
				t.Fatal(err)
			}
			if g, err := OpenJSONGraph(context.Background(), path, JSONGraphLegacySources{}); err == nil {
				g.Close()
				t.Fatal("opened invalid graph")
			}
			got, err := os.ReadFile(path)
			if err != nil || string(got) != raw {
				t.Fatalf("corrupt snapshot modified: %q %v", got, err)
			}
			if lock, err := lockMemoryAuthority(path); err != nil {
				t.Fatalf("open failure leaked lock: %v", err)
			} else {
				lock.Close()
			}
		})
	}
}

func TestJSONGraphMigratesV1ReflectionCollection(t *testing.T) {
	f := jsonGraphContractFixture(t)
	g := f.GraphStore.(*JSONGraph)
	path := g.path
	old := g.current.Load()
	raw, err := json.Marshal(old)
	if err != nil {
		t.Fatal(err)
	}
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(raw, &envelope); err != nil {
		t.Fatal(err)
	}
	delete(envelope, "candidates")
	envelope["schema_version"] = json.RawMessage(`1`)
	encode := func() []byte {
		t.Helper()
		data, err := json.Marshal(envelope)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	v1 := encode()
	envelope["unknown"] = json.RawMessage(`true`)
	if _, err := decodeJSONGraph(encode()); err == nil {
		t.Fatal("accepted unknown v1 field")
	}
	envelope["schema_version"] = json.RawMessage(`2`)
	envelope["candidates"] = json.RawMessage(`{}`)
	if _, err := decodeJSONGraph(encode()); err == nil {
		t.Fatal("accepted unknown v2 field")
	}
	delete(envelope, "unknown")
	envelope["candidates"] = json.RawMessage(`{"bad":{"id":"bad"}}`)
	if _, err := decodeJSONGraph(encode()); err == nil {
		t.Fatal("accepted corrupt candidate")
	}
	delete(envelope, "candidates")
	if _, err := decodeJSONGraph(encode()); err == nil {
		t.Fatal("accepted v2 without candidates")
	}
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, v1, 0600); err != nil {
		t.Fatal(err)
	}
	readonly, err := OpenJSONGraphReadOnly(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { readonly.Close() })
	if r, ok, err := readonly.GetMemoryRecord(t.Context(), "R1"); err != nil || !ok || r.Text != old.Records["R1"].Text || len(readonly.current.Load().Candidates) != 0 {
		t.Fatalf("incorrect v1 read: %+v, %v", r, err)
	}
	if unchanged, err := os.ReadFile(path); err != nil || !bytes.Equal(unchanged, v1) {
		t.Fatalf("read-only open modified v1: %v", err)
	}
	writer, err := OpenJSONGraph(t.Context(), path, JSONGraphLegacySources{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { writer.Close() })
	if _, err := writer.upsertReflectionCandidate(t.Context(), ReflectionCandidate{ID: "Pending", Text: "review", SourceIDs: []string{"R1"}}); err != nil {
		t.Fatal(err)
	}
	raw, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var header struct {
		SchemaVersion int `json:"schema_version"`
	}
	if err := json.Unmarshal(raw, &header); err != nil || header.SchemaVersion != jsonGraphSchemaVersion {
		t.Fatalf("schema not upgraded on write: %+v, %v", header, err)
	}
	got, err := decodeJSONGraph(raw)
	if err != nil || got.Candidates["Pending"].Status != ReflectionCandidateStatusPending || got.Records["R1"].Text != old.Records["R1"].Text || got.Generation != old.Generation+1 {
		t.Fatalf("current schema did not retain graph and candidate: %v", err)
	}
}

func TestJSONGraphCrashBeforeRename(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "graph.json")
	g, err := OpenJSONGraph(ctx, path, JSONGraphLegacySources{})
	if err != nil {
		t.Fatal(err)
	}
	applyGraphTest(t, g, CreateGraphRecord{Record: MemoryRecord{ID: "Survivor", Text: "first committed generation"}})
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(testExecutable(t), "-test.run=^TestAuthorityChild$", "--", "json-crash", path)
	out, err := cmd.CombinedOutput()
	var exited *exec.ExitError
	if !errors.As(err, &exited) || exited.ExitCode() != 23 {
		t.Fatalf("child did not reach commit boundary: %v %s", err, out)
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("crash changed committed snapshot: %v", err)
	}
	temps, err := filepath.Glob(path + ".*.tmp")
	if err != nil || len(temps) != 1 {
		t.Fatalf("crash left no prepared snapshot: %v %v", temps, err)
	}
	reopened, err := OpenJSONGraph(ctx, path, JSONGraphLegacySources{})
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if _, err := os.Stat(temps[0]); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("prepared file retained: %v", err)
	}
	if _, ok, err := reopened.GetMemoryRecord(ctx, "Survivor"); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if _, ok, err := reopened.GetMemoryRecord(ctx, "Uncommitted"); ok || err != nil {
		t.Fatal(ok, err)
	}
	applyGraphTest(t, reopened, CreateGraphRecord{Record: MemoryRecord{ID: "AfterCrash", Text: "writer restarted"}})
}

func testExecutable(t *testing.T) string {
	t.Helper()
	path, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return path
}

func TestAuthorityChild(t *testing.T) {
	if len(os.Args) < 4 || os.Args[len(os.Args)-3] != "--" {
		return
	}
	kind, path := os.Args[len(os.Args)-2], os.Args[len(os.Args)-1]
	if kind == "json-crash" {
		g, err := OpenJSONGraph(context.Background(), path, JSONGraphLegacySources{})
		if err != nil {
			t.Fatal(err)
		}
		g.replace = func(string, string) error { os.Exit(23); return nil }
		applyGraphTest(t, g, CreateGraphRecord{Record: MemoryRecord{ID: "Uncommitted", Text: "never renamed"}})
		t.Fatal("rename boundary not reached")
	}
	close, err := openLockTestAuthority(kind, path)
	if err != nil {
		t.Fatal(err)
	}
	defer close()
	fmt.Println("locked")
	// EOF ends a normal run. The parent kills this process while its pipe is
	// open to test kernel release without Close or unlink.
	var b [1]byte
	_, _ = os.Stdin.Read(b[:])
}

func TestJSONGraphCommitFailureDoesNotPublish(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "graph.json")
	g, err := OpenJSONGraph(ctx, path, JSONGraphLegacySources{})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	old := g.current.Load()
	rejected := errors.New("rename refused")
	g.replace = func(src, dst string) error {
		if g.current.Load() != old {
			t.Fatal("snapshot published before rename")
		}
		if info, err := os.Stat(src); err != nil || info.Size() == 0 {
			t.Fatalf("missing prepared snapshot: %v %v", info, err)
		}
		return rejected
	}
	a := graphTestActor()
	receipt, err := g.ApplyGraphMutation(ctx, GraphMutation{Change: CreateGraphRecord{Record: MemoryRecord{ID: "No", Text: "failed"}}, Work: []GraphWork{graphTestWork("No")}}, a)
	if !errors.Is(err, rejected) || len(receipt.Changed) != 0 || g.current.Load() != old {
		t.Fatalf("receipt=%+v err=%v", receipt, err)
	}
	ro, err := OpenJSONGraphReadOnly(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	if got := ro.current.Load(); got.Generation != old.Generation || len(got.Work) != 0 || len(got.Records) != 0 {
		t.Fatalf("failed commit changed file: %+v", got)
	}
	tmp, err := filepath.Glob(path + ".*.tmp")
	if err != nil || len(tmp) != 0 {
		t.Fatalf("rename failure leaked scratch: %v %v", tmp, err)
	}
}

func TestSQLiteAuthorityRefusesFutureSchema(t *testing.T) {
	fixture := migrationFixture(t, true)
	migrationExec(t, fixture, `UPDATE schema_version SET version=999`)
	path := fixture.path
	if err := fixture.Close(); err != nil {
		t.Fatal(err)
	}
	if b, err := OpenSQLiteBackend(path); err == nil {
		b.Close()
		t.Fatal("future schema opened for writes")
	}
	if ro, err := OpenSQLiteBackendReadOnly(path); err == nil {
		ro.Close()
		t.Fatal("future schema opened for reads")
	}
	lock, err := lockMemoryAuthority(path)
	if err != nil {
		t.Fatalf("open failure leaked lock: %v", err)
	}
	lock.Close()
}

func TestJSONGraphImportsNativeLocalVectorSnapshot(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	vectors, err := lancedb.New(lancedb.Options{Path: filepath.Join(dir, "vectors.json")})
	if err != nil {
		t.Fatal(err)
	}
	if err := vectors.Upsert(ctx, []lancedb.VectorDocument{
		{ID: "RemoteOrigin", Text: "must not become bound", Vector: []float32{1}, Metadata: map[string]any{"source": MemorySourceKindNostr, "keywords": []string{"memory_scope:user", "memory_agent:main"}}},
		{ID: "NativeId", Text: "original local ID", Vector: []float32{1, 2}},
	}); err != nil {
		t.Fatal(err)
	}
	g, err := OpenJSONGraph(ctx, filepath.Join(dir, "graph.json"), JSONGraphLegacySources{LocalVectors: &LanceDBBackend{store: vectors},
		Bindings: LegacyWriteBindings{AgentIDs: []string{"main"}, SoleResidentPubKey: legacyOwner}})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	s := g.current.Load()
	if len(s.Records) != 2 || s.Records["NativeId"].Text != "original local ID" ||
		s.Records["RemoteOrigin"].PartitionKey != QuarantinePartitionKey || s.Migration.QuarantinedRecords["legacy_sync_unbound"] != 1 {
		t.Fatalf("local vector snapshot missed a record or trusted unbound relay input: %+v", s.Migration)
	}
}

func TestJSONGraphRefusesCorruptRevisionCycles(t *testing.T) {
	f := jsonGraphContractFixture(t)
	g := f.GraphStore.(*JSONGraph)
	const second = "SecondRevision"
	v := graphTestLink()
	applyGraphTest(t, g, v)
	v.Revision.RevisionID, v.Revision.PreviousRevisionID = second, v.Revision.RevisionID
	applyGraphTest(t, g, v)
	s := g.current.Load().copy()
	rev := s.LinkRevisions["Rev1"]
	rev.PreviousRevisionID = second
	s.LinkRevisions["Rev1"] = rev
	raw, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(g.path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if opened, err := OpenJSONGraph(context.Background(), g.path, JSONGraphLegacySources{}); err == nil {
		opened.Close()
		t.Fatal("corrupt revision cycle accepted")
	}
}
