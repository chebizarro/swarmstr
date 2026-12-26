package memory

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func durableTestGraph(t *testing.T, kind string) GraphStore {
	t.Helper()
	if kind == "sqlite" {
		return newUnifiedTestSQLiteBackend(t)
	}
	g, err := OpenJSONGraph(context.Background(), filepath.Join(t.TempDir(), "graph.json"), JSONGraphLegacySources{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := g.Close(); err != nil {
			t.Error(err)
		}
	})
	return g
}

func durableTestSnapshot(t *testing.T, g GraphStore) *jsonGraphSnapshot {
	t.Helper()
	if j, ok := g.(*JSONGraph); ok {
		return j.current.Load()
	}
	b := g.(*SQLiteBackend)
	tx, err := b.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	s, err := b.durableSnapshot(context.Background(), tx)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func durableTestBinding(t *testing.T) DurableRootBinding {
	t.Helper()
	b, err := BindDurableRoot(t.TempDir(), MemoryRecordScopeLocal, PartitionBinding{SessionID: "GraphFixture"})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestDurableGraphRoundTrip(t *testing.T) {
	for _, kind := range []string{"sqlite", "json"} {
		t.Run(kind, func(t *testing.T) {
			ctx := context.Background()
			b := durableTestBinding(t)
			g := durableTestGraph(t, kind)
			for _, id := range []string{"R1", "R2", "Retired", "Forgotten"} {
				applyGraphTest(t, g, CreateGraphRecord{Record: MemoryRecord{ID: id, Text: "editor tool", OriginClass: MemoryOriginOwner, SessionKind: MemorySessionInteractive, Metadata: map[string]any{"durable": true}}})
			}
			before := durableTestSnapshot(t, g)
			link := graphTestLink()
			link.Link.SrcLineageID = before.Records["R1"].LineageID
			link.Link.DstLineageID = before.Records["R2"].LineageID
			applyGraphTest(t, g, link)
			p := graphTestProvenance()
			applyGraphTest(t, g, PutGraphMentions{Entity: &MemoryEntity{ID: "Tool", Kind: EntityTool, PartitionKey: graphFixturePartition, CreatedAt: graphFixtureTime, Provenance: p}, Mentions: []MemoryMention{{ID: "M", RecordID: "R1", Kind: EntityTool, Label: "editor", ByteStart: 0, ByteEnd: 6, Confidence: 1, Provenance: p}}, Assignments: []MentionAssignment{{RevisionID: "A", MentionID: "M", EntityID: "Tool", CreatedAt: graphFixtureTime, Provenance: p}}})
			if _, err := exportDurableGraph(ctx, b, durableTestSnapshot(t, g)); err != nil {
				t.Fatal(err)
			}
			stalePath := filepath.Join(b.RootDir, durableGraphFilename)
			stale, err := os.ReadFile(stalePath)
			if err != nil {
				t.Fatal(err)
			}
			applyGraphTest(t, g, ReviseGraphRecord{ExpectedRecordID: "Retired", Patch: map[string]any{"text": "replacement"}})
			applyGraphTest(t, g, ForgetGraphRecord{RecordID: "Forgotten", Mode: "local_only"})
			before = durableTestSnapshot(t, g)
			report, err := exportDurableGraph(ctx, b, before)
			if err != nil || report.Records != 4 {
				t.Fatalf("export: %+v %v", report, err)
			}
			fresh := durableTestGraph(t, kind)
			missing := graphTopicPath(b.RootDir, before.Records["R2"])
			payload, err := os.ReadFile(missing)
			if err != nil {
				t.Fatal(err)
			}
			if err = os.Remove(missing); err != nil {
				t.Fatal(err)
			}
			report, err = IngestDurableGraph(ctx, fresh, b)
			if err != nil || report.Records != 3 || report.Omitted == 0 || durableTestSnapshot(t, fresh).Links[link.Link.LinkID].LinkID != "" {
				t.Fatalf("incomplete import: %+v %v", report, err)
			}
			if _, err = exportDurableGraph(ctx, b, durableTestSnapshot(t, fresh)); err == nil {
				t.Fatal("export replaced a manifest with pending dependencies")
			}
			if err = os.WriteFile(missing, payload, 0600); err != nil {
				t.Fatal(err)
			}
			report, err = IngestDurableGraph(ctx, fresh, b)
			if err != nil || report.Records != 1 {
				t.Fatalf("retry import: %+v %v", report, err)
			}
			after := durableTestSnapshot(t, fresh)
			if !reflect.DeepEqual(before.Lineages, after.Lineages) || !reflect.DeepEqual(before.Links, after.Links) || !reflect.DeepEqual(before.Entities, after.Entities) || !reflect.DeepEqual(durableManifestFrom(before, b.PartitionKey).Denials, durableManifestFrom(after, b.PartitionKey).Denials) || !reflect.DeepEqual(before.Assignments, after.Assignments) {
				t.Fatalf("graph round trip mismatch: before=%+v after=%+v", before, after)
			}
			if r := after.Records["Retired"]; r.SupersededBy == "" || r.Text != "editor tool" {
				t.Fatalf("retired version lost: %+v", r)
			}
			if _, ok := after.Records["Forgotten"]; ok {
				t.Fatal("forgotten version resurrected")
			}
			denied := ErrGraphNotFound
			if kind == "json" {
				denied = ErrSessionForgotten
			}
			wantGraphErr(t, fresh, CreateGraphRecord{Record: MemoryRecord{ID: "Forgotten", Text: "stale replay"}}, denied)
			if r := after.Records["R1"]; r.OriginClass != MemoryOriginOwner || IsDurableMemorySyncEligible(r) {
				t.Fatalf("import grants eligibility or changes local origin: %+v", r)
			}
			report, err = IngestDurableGraph(ctx, fresh, b)
			if err != nil || report.Records != 0 || report.Conflicts != 0 {
				t.Fatalf("reimport: %+v %v", report, err)
			}
			if err = os.WriteFile(stalePath, stale, 0600); err != nil {
				t.Fatal(err)
			}
			report, err = IngestDurableGraph(ctx, fresh, b)
			if err != nil || report.Records != 0 || report.Conflicts == 0 {
				t.Fatalf("stale manifest: %+v %v", report, err)
			}
			if got := durableTestSnapshot(t, fresh); !reflect.DeepEqual(after.Lineages, got.Lineages) || len(got.Records) != 4 {
				t.Fatalf("stale manifest altered authority: %+v", got)
			}
			foreign := graphTestActor()
			foreign.PartitionKey = `mg1:["local","Different"]`
			if _, err := fresh.ApplyGraphMutation(ctx, GraphMutation{Change: CreateGraphRecord{Record: MemoryRecord{ID: "Forgotten", Text: "another partition"}}}, foreign); err != nil {
				t.Fatalf("root denial escaped its partition: %v", err)
			}
		})
	}
}

func TestDurableGraphPinAndUnknownYAML(t *testing.T) {
	ctx := context.Background()
	b := durableTestBinding(t)
	g := durableTestGraph(t, "json")
	applyGraphTest(t, g, CreateGraphRecord{Record: MemoryRecord{ID: "full-version-A", Text: "notes", Metadata: map[string]any{"durable": true}}})
	if _, err := exportDurableGraph(ctx, b, durableTestSnapshot(t, g)); err != nil {
		t.Fatal(err)
	}
	paths, err := graphTopics(b)
	if err != nil {
		t.Fatal(err)
	}
	path := paths["full-version-A"]
	old, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	old = bytes.Replace(old, []byte("\n---\n"), []byte("\ncustom:\n  list: [one, two]\n---\n"), 1)
	if err = os.WriteFile(path, old, 0600); err != nil {
		t.Fatal(err)
	}
	applyGraphTest(t, g, ReviseGraphRecord{ExpectedRecordID: "full-version-A", Patch: map[string]any{"pinned": true}})
	if _, err = exportDurableGraph(ctx, b, durableTestSnapshot(t, g)); err != nil {
		t.Fatal(err)
	}
	next, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(next, []byte("pinned: true")) || !bytes.Contains(next, []byte("list: [one, two]")) {
		t.Fatalf("pin or unknown key lost: %s", next)
	}
	if got, err := graphTopics(b); err != nil || !reflect.DeepEqual(got, paths) {
		t.Fatalf("pin created or renamed files: %v %v", got, err)
	}
	if err = os.WriteFile(path, bytes.Replace(next, []byte("\n---\n"), []byte("\ncustom: duplicate\n---\n"), 1), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = exportDurableGraph(ctx, b, durableTestSnapshot(t, g)); err == nil || !strings.Contains(err.Error(), "duplicate") {
		t.Fatalf("duplicate YAML accepted: %v", err)
	}
}

func TestDurableGraphPreservesUnappliedEdit(t *testing.T) {
	ctx := context.Background()
	b := durableTestBinding(t)
	g := durableTestGraph(t, "json")
	applyGraphTest(t, g, CreateGraphRecord{Record: MemoryRecord{ID: "Edit", Text: "old text", Metadata: map[string]any{"durable": true}}})
	snapshot := durableTestSnapshot(t, g)
	if _, err := exportDurableGraph(ctx, b, snapshot); err != nil {
		t.Fatal(err)
	}
	path := graphTopicPath(b.RootDir, snapshot.Records["Edit"])
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	raw = bytes.Replace(raw, []byte("\nold text\n"), []byte("\nnew text\n"), 1)
	if err = os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if r, err := IngestDurableGraph(ctx, g, b); err != nil || r.Conflicts != 1 {
		t.Fatalf("changed topic: %+v %v", r, err)
	}
	if _, err = exportDurableGraph(ctx, b, snapshot); err == nil {
		t.Fatal("export overwrote pending edit")
	}
	got, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(got, raw) {
		t.Fatalf("changed input was replaced: %v", err)
	}
	if _, err = ApplyDurableTopicEdit(ctx, g, b, path, "Edit", graphTestActor()); err != nil {
		t.Fatal(err)
	}
	after := durableTestSnapshot(t, g)
	old := after.Records["Edit"]
	if old.Text != "old text" || after.Records[old.SupersededBy].Text != "new text" {
		t.Fatalf("expected-head edit did not mint an immutable successor: %+v", old)
	}
	if _, err = exportDurableGraph(ctx, b, after); err != nil {
		t.Fatal(err)
	}
}

func TestDurableGraphErasurePreservesUnrelatedRecovery(t *testing.T) {
	ctx := context.Background()
	root := durableTestBinding(t)
	source := durableTestGraph(t, "json")
	for _, id := range []string{"erase", "keep"} {
		applyGraphTest(t, source, CreateGraphRecord{Record: MemoryRecord{ID: id, Text: id, Metadata: map[string]any{"durable": true}}})
	}
	if _, err := exportDurableGraph(ctx, root, durableTestSnapshot(t, source)); err != nil {
		t.Fatal(err)
	}
	// Crash boundary: the filtered manifest is durable but the erased topic
	// is still on disk. It must not come back during independent recovery.
	if err := eraseDurableManifestVersions(root.RootDir, []string{"erase"}); err != nil {
		t.Fatal(err)
	}
	fresh := durableTestGraph(t, "json")
	report, err := IngestDurableGraph(ctx, fresh, root)
	if err != nil || report.Records != 1 {
		t.Fatalf("erasure import: %+v %v", report, err)
	}
	s := durableTestSnapshot(t, fresh)
	if s.Records["keep"].ID == "" || s.Records["erase"].ID != "" || !s.scopedDenied[[3]string{root.PartitionKey, "record", "erase"}] {
		t.Fatalf("unrelated data lost or erased data restored: %+v", s)
	}
}

func TestDurableGraphManifestExcludedFromPrompt(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, fileMemoryDirName)
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	manifest := []byte("---\nname: hidden-manifest\ndescription: manifest-only-secret\ntype: user\ngraph_format: 1\n---\nprivate graph")
	if err := os.WriteFile(filepath.Join(dir, durableGraphFilename), manifest, 0600); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(BuildFileMemoryPrompt(root), "manifest-only-secret") {
		t.Fatal("manifest entered prompt")
	}
	r, err := ScanFileMemoryTopics(root)
	if err != nil || len(r.Topics) != 0 || r.InvalidFileCount != 0 {
		t.Fatalf("manifest reached topic scanner: %+v %v", r, err)
	}
}

func TestDurableGraphRetryFromPersistedWork(t *testing.T) {
	ctx := context.Background()
	root := durableTestBinding(t)
	path := filepath.Join(t.TempDir(), "graph.json")
	g, err := OpenJSONGraph(ctx, path, JSONGraphLegacySources{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = g.Close() }()
	g.durableWorkEnabled = true
	applyGraphTest(t, g, CreateGraphRecord{Record: MemoryRecord{ID: "Retry", Text: "not lost", Metadata: map[string]any{"durable": true}}})
	manifest := filepath.Join(root.RootDir, durableGraphFilename)
	if err = os.Mkdir(manifest, 0700); err != nil {
		t.Fatal(err)
	}
	now := time.Now().Add(time.Minute)
	due, err := g.drainDurableWork(ctx, []DurableRootBinding{root}, now)
	if err != nil || !due.After(now) {
		t.Fatalf("retry not persisted: %v %v", due, err)
	}
	// Simulate the other interruption point as well: a topic rename survived
	// but there is still no published manifest for the version.
	r := g.current.Load().Records["Retry"]
	topic := graphTopicPath(root.RootDir, r)
	f, err := graphTopic(r, g.current.Load().Lineages[r.LineageID])
	if err != nil {
		t.Fatal(err)
	}
	data, err := renderDurableTopic(topic, f, r.Text)
	if err != nil {
		t.Fatal(err)
	}
	if err = writeFileAtomic(topic, data, 0600); err != nil {
		t.Fatal(err)
	}
	if err = g.Close(); err != nil {
		t.Fatal(err)
	}
	if err = os.Remove(manifest); err != nil {
		t.Fatal(err)
	}
	g, err = OpenJSONGraph(ctx, path, JSONGraphLegacySources{})
	if err != nil {
		t.Fatal(err)
	}
	if len(g.current.Load().Work) == 0 {
		t.Fatal("restart lost export work")
	}
	next, err := g.drainDurableWork(ctx, []DurableRootBinding{root}, due)
	if err != nil || !next.IsZero() {
		t.Fatalf("retry failed: %v %v", next, err)
	}
	if m, err := readDurableManifest(manifest); err != nil || m.Versions["Retry"] == "" {
		t.Fatalf("manifest not published: %+v %v", m, err)
	}
}

func TestDurableGraphRejectsUnboundPartitionAndDowngradesRemote(t *testing.T) {
	ctx := context.Background()
	b := durableTestBinding(t)
	g := durableTestGraph(t, "json")
	applyGraphTest(t, g, CreateGraphRecord{Record: MemoryRecord{ID: "Remote", Text: "a claim", OriginClass: MemoryOriginOwner, Source: MemorySource{Kind: MemorySourceKindNostr, NostrEventID: "remote"}, Metadata: map[string]any{"durable": true, "approved": true}}})
	if _, err := exportDurableGraph(ctx, b, durableTestSnapshot(t, g)); err != nil {
		t.Fatal(err)
	}
	fresh := durableTestGraph(t, "json")
	r, err := IngestDurableGraph(ctx, fresh, b)
	if err != nil || r.Downgraded != 1 {
		t.Fatalf("remote import: %+v %v", r, err)
	}
	remote := durableTestSnapshot(t, fresh).Records["Remote"]
	if remote.OriginClass != MemoryOriginDurableImport || IsDurableMemorySyncEligible(remote) {
		t.Fatalf("remote claim widened eligibility: %+v", remote)
	}
	mp := filepath.Join(b.RootDir, durableGraphFilename)
	m, err := readDurableManifest(mp)
	if err != nil {
		t.Fatal(err)
	}
	m.PartitionKey = `mg1:["local","Another"]`
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(mp, []byte("---\n"+string(raw)+"\n---\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if report, err := IngestDurableGraph(ctx, durableTestGraph(t, "json"), b); err == nil || report.Rejected != 1 {
		t.Fatalf("foreign partition admitted: %+v %v", report, err)
	}
}
