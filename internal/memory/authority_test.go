package memory

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"metiq/internal/memory/lancedb"

	"metiq/internal/store/state"
)

type authorityExportFixture struct {
	contextAwareBackendStub
	snapshot LegacyMemorySnapshot
	err      error
}

func (f *authorityExportFixture) ExportLegacyMemory(context.Context) (LegacyMemorySnapshot, error) {
	return f.snapshot, f.err
}

var registerAuthorityFixtures sync.Once

func TestAuthoritySelection(t *testing.T) {
	ctx := t.Context()
	data := LegacyMemorySnapshot{
		Records: []IndexedMemory{
			{MemoryID: "backend-only", Text: "joined from backend", Keywords: []string{"memory_scope:user", "memory_agent:main"}, Unix: 10},
			{MemoryID: "denied", Text: "must not import", Unix: 10},
			{MemoryID: "forgotten", SessionID: "gone", Text: "must not import", Unix: 10},
			{MemoryID: "unbound", Text: "quarantine this record", Unix: 10},
		},
		ForgottenSessions: []string{"gone"}, DeniedRecords: []string{"denied"},
	}
	registerAuthorityFixtures.Do(func() {
		RegisterBackend("mg22-complete", func(string) (Backend, error) { return &authorityExportFixture{snapshot: data}, nil })
		RegisterBackend("mg22-no-export", func(string) (Backend, error) { return &contextAwareBackendStub{}, nil })
		RegisterBackend("mg22-partial", func(string) (Backend, error) {
			return &authorityExportFixture{snapshot: data, err: errors.New("no guard export")}, nil
		})
	})
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/embeddings":
			io.WriteString(w, `{"embedding":[1,2,3]}`)
		case r.URL.Path == "/collections/mg22" && r.Method == http.MethodGet:
			w.WriteHeader(http.StatusNotFound)
		case r.URL.Path == "/collections/mg22" && r.Method == http.MethodPut:
			io.WriteString(w, `{"result":true}`)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer fixture.Close()
	for _, tc := range []struct{ name, want string }{
		{"", "sqlite"}, {"sqlite", "sqlite"}, {"memory", "json"}, {"json-fts", "json"},
		{"local-vector", "json"}, {"lancedb", "json"}, {"qdrant", "json"}, {"mg22-complete", "json"},
		{"mg22-no-export", "unavailable"}, {"mg22-partial", "unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			idx, err := OpenIndex(filepath.Join(dir, "base.json"))
			if err != nil {
				t.Fatal(err)
			}
			backendPath := filepath.Join(dir, "backend")
			if tc.name == "qdrant" {
				backendPath = fixture.URL + "|" + fixture.URL + "|mg22"
			}
			graphPath := filepath.Join(dir, "graph.json")
			opts := SQLiteRecoveryOptions{BackupEnabledSet: true, LegacyWriteBindingsSet: true,
				LegacyWriteBindings: LegacyWriteBindings{AgentIDs: []string{"main"}, SoleResidentPubKey: legacyOwner}}
			if slices.Contains([]string{"memory", "json-fts", "local-vector", "lancedb"}, tc.name) {
				// Seed only the configured projection. The lexical index alone cannot
				// prove this record exists. Use a direct vector fixture to avoid models.
				seed, err := OpenBackend(tc.name, backendPath)
				if err != nil {
					t.Fatal(err)
				}
				doc := state.MemoryDoc{MemoryID: "backend-only", Text: "joined from backend", Keywords: []string{"memory_scope:user", "memory_agent:main"}, Unix: 10}
				if lv, ok := seed.(*LanceDBBackend); ok {
					err = lv.store.Upsert(ctx, []lancedb.VectorDocument{{ID: doc.MemoryID, Text: doc.Text, Vector: []float32{1}, Metadata: map[string]any{
						"keywords": doc.Keywords, "unix": float64(doc.Unix),
					}}})
				} else {
					err = seed.Add(doc)
				}
				if err != nil {
					t.Fatal(err)
				}
				if err := seed.Close(); err != nil {
					t.Fatal(err)
				}
			}
			h, b, openErr := OpenAuthorityStore(ctx, idx, tc.name, backendPath, graphPath, opts)
			t.Cleanup(func() {
				if err := h.ClosePortableAuthority(); err != nil {
					t.Error(err)
				}
				if b != nil {
					if err := b.Close(); err != nil {
						t.Error(err)
					}
				}
			})
			if (openErr != nil) != (tc.want == "unavailable") {
				t.Fatalf("open: %v", openErr)
			}
			status, err := MemoryAuthorityStatus(ctx, h)
			if err != nil || status.Authority != tc.want || status.Ready != (tc.want != "unavailable") {
				t.Fatalf("status: %+v, %v", status, err)
			}
			if (MemoryEditorAuthority(h) != nil) != status.Ready {
				t.Fatal("editor advertisement diverged from authority")
			}
			if tc.want != "json" {
				if _, err := os.Stat(graphPath); !os.IsNotExist(err) {
					t.Fatalf("unexpected portable authority: %v", err)
				}
			}
			if tc.want == "unavailable" {
				if status.Reason != "incomplete_legacy_export" {
					t.Fatalf("reason: %+v", status)
				}
				if err := h.Add(state.MemoryDoc{MemoryID: "v1", Text: "legacy still writable"}); err != nil {
					t.Fatal(err)
				}
				if hits := h.Search("legacy", 5); len(hits) != 1 {
					t.Fatalf("v1 search: %v", hits)
				}
				if g, err := OpenJSONGraph(ctx, graphPath, JSONGraphLegacySources{}); !errors.Is(err, ErrAuthorityLocked) {
					if g != nil {
						_ = g.Close()
					}
					t.Fatalf("v1 writer did not exclude cutover: %v", err)
				}
				return
			}
			wantVersion := sqliteSchemaVersion
			if status.Authority == "json" {
				wantVersion = jsonGraphSchemaVersion
			}
			if status.SchemaVersion != wantVersion || status.MigrationState != "complete" || status.MemoryGraphDiagnostics == nil {
				t.Fatalf("full status: %+v", status)
			}
			if tc.name == "mg22-complete" || slices.Contains([]string{"memory", "json-fts", "local-vector", "lancedb"}, tc.name) {
				r, found, err := h.GetMemoryRecord(ctx, "backend-only")
				if err != nil || !found || r.Text != "joined from backend" {
					t.Fatalf("complete export not imported: %+v %t %v", r, found, err)
				}
			}
			if _, err := h.authority.ApplyGraphMutation(ctx, GraphMutation{Work: []GraphWork{graphTestWork("lag")}}, graphTestActor()); err != nil {
				t.Fatal(err)
			}
			status, err = MemoryAuthorityStatus(ctx, h)
			if err != nil || status.ProjectionLag != 1 || status.SyncHealth == "" || status.EnrichmentHealth == "" {
				t.Fatalf("work status: %+v %v", status, err)
			}
			if tc.name == "mg22-complete" {
				g := h.authority.(*JSONGraph)
				s := g.current.Load()
				if !s.forgotten["gone"] || !s.denials[[2]string{"record", "denied"}] || len(s.Records) != 2 || status.QuarantinedRecords["scope_unbound"] != 1 || status.Consistency != (graphConsistency{}) {
					t.Fatalf("incomplete guard import or diagnostics: %+v", status.MemoryGraphDiagnostics)
				}
			}
		})
	}
}

func TestAuthoritySQLiteOpenFailureIsReadOnly(t *testing.T) {
	for _, withTombstones := range []bool{false, true} {
		name := "without_tombstones"
		if withTombstones {
			name = "with_tombstones"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			dir := t.TempDir()
			index, err := OpenIndex(filepath.Join(dir, "lexical.json"))
			if err != nil {
				t.Fatal(err)
			}
			if withTombstones {
				if err := index.installForgetMirror(forgetEntry{ForgetReceipt: ForgetReceipt{SessionID: "gone"}, Aliases: []string{"gone"}}); err != nil {
					t.Fatal(err)
				}
				index, err = OpenIndex(filepath.Join(dir, "lexical.json"))
				if err != nil {
					t.Fatal(err)
				}
			}
			if err := index.Add(state.MemoryDoc{MemoryID: "old", Text: "historical lexical recall"}); err != nil {
				t.Fatal(err)
			}
			// A directory cannot be opened as the SQLite authority.
			path := filepath.Join(dir, "blocked.sqlite")
			if err := os.Mkdir(path, 0700); err != nil {
				t.Fatal(err)
			}
			graphPath := filepath.Join(dir, "graph.json")
			h, b, err := OpenAuthorityStore(ctx, index, "sqlite", path, graphPath, SQLiteRecoveryOptions{BackupEnabledSet: true})
			if err == nil || b != nil {
				t.Fatalf("SQLite should fail: %T, %v", b, err)
			}
			if status, e := MemoryAuthorityStatus(ctx, h); e != nil || status.Ready || status.Authority != "unavailable" || status.Reason != "backend_open_failed" {
				t.Fatalf("status: %+v %v", status, e)
			}
			if _, err := os.Stat(graphPath); !os.IsNotExist(err) {
				t.Fatalf("unexpected portable authority: %v", err)
			}
			if hits := h.Search("historical", 5); len(hits) != 1 || hits[0].MemoryID != "old" {
				t.Fatalf("legacy search: %v", hits)
			}
			rec := MemoryRecord{ID: "new", Text: "cannot write"}
			for _, e := range []error{h.WriteMemoryRecord(ctx, rec), AddDoc(ctx, h, rec.ToDoc()), h.Save(), WithSessionSourceWrite(h, "other", func() error { t.Error("source write ran"); return nil })} {
				if !isGraphUnavailable(e) {
					t.Fatalf("expected unavailable, got %v", e)
				}
			}
			if _, err := h.QueryMemoryRecords(ctx, MemoryQuery{Query: "historical"}); !isGraphUnavailable(err) {
				t.Fatalf("typed lookup: %v", err)
			}
			if _, _, err := h.GetMemoryRecord(ctx, "old"); !isGraphUnavailable(err) {
				t.Fatalf("typed exact lookup: %v", err)
			}
			if MemoryEditorAuthority(h) != nil || h.Delete("old") || index.Count() != 1 || SessionForgotten(h, "gone") != withTombstones {
				t.Fatal("failed authority left a write route or lost the lifecycle fence")
			}
		})
	}
}

func TestAuthorityDoesNotFallBackOnEmptyReadsOrFailedWrites(t *testing.T) {
	for _, name := range []string{"sqlite", "json-fts"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "lexical.json")
			idx, err := OpenIndex(path)
			if err != nil {
				t.Fatal(err)
			}
			bePath := path
			if name == "sqlite" {
				bePath = filepath.Join(dir, "memory.sqlite")
			}
			ctx := WithMemoryWriteActor(t.Context(), graphTestActor())
			h, b, err := OpenAuthorityStore(ctx, idx, name, bePath, filepath.Join(dir, "authority.json"), SQLiteRecoveryOptions{BackupEnabledSet: true})
			if err != nil {
				t.Fatal(err)
			}
			defer b.Close()
			defer h.ClosePortableAuthority()
			if err := idx.Add(state.MemoryDoc{MemoryID: "stale", Text: "projectiononly"}); err != nil {
				t.Fatal(err)
			}
			if cards, err := h.QueryMemoryRecords(ctx, MemoryQuery{Query: "projectiononly"}); err != nil || len(cards) != 0 {
				t.Fatalf("typed query fell back: %+v %v", cards, err)
			}
			if _, found, err := h.GetMemoryRecord(ctx, "stale"); found || err != nil {
				t.Fatalf("typed exact lookup fell back: %t %v", found, err)
			}
			if exp, err := h.ExplainMemoryQuery(ctx, MemoryQuery{Query: "projectiononly"}); err != nil || len(exp.Results) != 0 {
				t.Fatalf("typed explain fell back: %+v %v", exp, err)
			}
			fault := errors.New("injected portable commit failure")
			switch g := h.authority.(type) {
			case *SQLiteBackend:
				if _, err := g.db.Exec(`CREATE TRIGGER reject_mg22 BEFORE INSERT ON memory_records BEGIN SELECT RAISE(ABORT, 'injected'); END`); err != nil {
					t.Fatal(err)
				}
			case *JSONGraph:
				g.replace = func(string, string) error {
					if h.mirrorMu.TryLock() {
						h.mirrorMu.Unlock()
						t.Error("portable commit is not serialized with lexical publication")
					}
					return fault
				}
			}
			rec := MemoryRecord{ID: "failed", Text: "never a projection", CreatedAt: time.Unix(20, 0)}
			if err := WriteMemoryRecord(ctx, h, rec); err == nil || !strings.Contains(err.Error(), "injected") {
				t.Fatalf("typed write did not reach injected failure: %v", err)
			}
			if err := AddDoc(ctx, h, state.MemoryDoc{MemoryID: "failed-doc", Text: "never a projection", Unix: 20}); err == nil || !strings.Contains(err.Error(), "injected") {
				t.Fatalf("document write did not reach injected failure: %v", err)
			}
			if idx.Count() != 1 || len(idx.Search("projectiononly", 10)) != 1 {
				t.Fatal("failed write mutated the projection")
			}
		})
	}
}

func TestPortableLegacySearchKeepsFreshLexicalResults(t *testing.T) {
	dir := t.TempDir()
	idx, err := OpenIndex(filepath.Join(dir, "index.json"))
	if err != nil {
		t.Fatal(err)
	}
	g, err := OpenJSONGraph(t.Context(), filepath.Join(dir, "graph.json"), JSONGraphLegacySources{})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	ctx := WithMemoryWriteActor(t.Context(), graphTestActor())
	if err := g.WriteMemoryRecord(ctx, MemoryRecord{ID: "older", Text: "needle match"}); err != nil {
		t.Fatal(err)
	}
	stale := IndexedMemory{MemoryID: "older", Text: "stale projection payload"}
	h := NewHybridIndex(idx, &contextAwareBackendStub{searchResult: []IndexedMemory{stale}})
	h.authority = g
	h.repairQueue = nil
	if err := h.WriteMemoryRecord(WithMemoryWriteActor(t.Context(), graphTestActor()), MemoryRecord{ID: "fresh", Text: "needle new"}); err != nil {
		t.Fatal(err)
	}
	got := h.Search("needle", 2)
	if len(got) != 2 || got[0].MemoryID != "fresh" || got[1].MemoryID != "older" || got[1].Text != "needle match" {
		t.Fatalf("legacy search: %+v", got)
	}
}
