package memory

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"metiq/internal/store/state"
)

func TestProjectionSearchDoesNotRepublishStaleCacheGeneration(t *testing.T) {
	idx, err := OpenIndex(filepath.Join(t.TempDir(), "index.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := idx.Add(state.MemoryDoc{MemoryID: "old", Text: "needle"}); err != nil {
		t.Fatal(err)
	}
	generation := idx.generation
	old := idx.Search("needle", 8)
	idx.Delete("old")
	idx.cacheProjectionSearch(generation, searchCacheKey("", "needle", 8), old)
	if hits := idx.Search("needle", 8); len(hits) != 0 {
		t.Fatalf("repopulated retired hit: %+v", hits)
	}
}

func TestSQLiteProjectionWorkJoinsAndRetiresVersions(t *testing.T) {
	dir := t.TempDir()
	idx, err := OpenIndex(filepath.Join(dir, "index.json"))
	if err != nil {
		t.Fatal(err)
	}
	ctx := WithMemoryWriteActor(t.Context(), graphTestActor())
	h, backend, err := OpenAuthorityStore(ctx, idx, "sqlite", filepath.Join(dir, "authority.sqlite"), "", SQLiteRecoveryOptions{BackupEnabledSet: true})
	if err != nil {
		t.Fatal(err)
	}
	defer backend.Close()
	b := backend.(*SQLiteBackend)
	if err := h.seedSQLiteProjectionWork(ctx, b); err != nil {
		t.Fatal(err)
	}
	if err := b.WriteMemoryRecord(ctx, MemoryRecord{ID: "Original", Text: "canonical needle"}); err != nil {
		t.Fatal(err)
	}
	drain := func() {
		t.Helper()
		if next, err := h.drainSQLiteProjectionWork(ctx, b, time.Now()); err != nil || !next.IsZero() {
			t.Fatalf("drain: %v %v", next, err)
		}
	}
	drain()
	if err := idx.Add(state.MemoryDoc{MemoryID: "Original", Text: "stale needle"}); err != nil {
		t.Fatal(err)
	}
	if err := idx.Add(state.MemoryDoc{MemoryID: "missing", Text: "unknown needle"}); err != nil {
		t.Fatal(err)
	}
	if hits := h.Search("needle", 10); len(hits) != 1 || hits[0].Text != "canonical needle" {
		t.Fatalf("authority join: %+v", hits)
	}
	if h.Count() != 1 {
		t.Fatal("projection-only entry counted")
	}
	successor, err := b.UpdateMemoryRecord(ctx, "Original", map[string]any{"text": "successor needle"})
	if err != nil {
		t.Fatal(err)
	}
	if hits := h.Search("needle", 10); len(hits) != 0 {
		t.Fatalf("old version exposed before work: %+v", hits)
	}
	drain()
	if hits := idx.Search("needle", 10); slices.ContainsFunc(hits, func(m IndexedMemory) bool { return m.MemoryID == "Original" }) {
		t.Fatal("old version still projected")
	}
	if hits := h.Search("needle", 10); len(hits) != 1 || hits[0].MemoryID != successor.ID {
		t.Fatalf("replacement missing: %+v", hits)
	}
}

func TestProjectionWorkerWakesForAuthorityCommit(t *testing.T) {
	dir := t.TempDir()
	idx, err := OpenIndex(filepath.Join(dir, "index.json"))
	if err != nil {
		t.Fatal(err)
	}
	ctx := WithMemoryWriteActor(t.Context(), graphTestActor())
	started := make(chan struct{})
	upserted := make(chan struct{})
	var startOnce, upsertOnce sync.Once
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/collections/wake":
		case "/collections/wake/points/delete":
			startOnce.Do(func() { close(started) })
		case "/collections/wake/points":
			upsertOnce.Do(func() { close(upserted) })
		case "/api/embeddings":
			io.WriteString(w, `{"embedding":[1,2,3]}`)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer fixture.Close()
	h, _, err := OpenAuthorityStore(ctx, idx, "qdrant", fixture.URL+"|"+fixture.URL+"|wake", filepath.Join(dir, "graph.json"), SQLiteRecoveryOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer h.ClosePortableAuthority()
	stop := h.StartProjectionWorker(ctx)
	defer stop()
	deadline, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	wait := func(ch <-chan struct{}) {
		t.Helper()
		select {
		case <-ch:
		case <-deadline.Done():
			t.Fatal("projection worker did not receive event")
		}
	}
	wait(started)
	if err := h.authority.(*JSONGraph).WriteMemoryRecord(ctx, MemoryRecord{ID: "woken", Text: "event driven"}); err != nil {
		t.Fatal(err)
	}
	wait(upserted)
}

func TestQdrantProjectionRebuildAndAuthorityJoin(t *testing.T) {
	// Requests in this test are synchronous; advancing the drain's clock does not
	// wait for a real retry timer. Both the outage and recovery cross a graph reopen.
	points := map[string]map[string]any{
		stringToUUID("MiXeD/original"): {"text": "obsolete body"},
		"999":                          {"text": "point with no reversible identity"},
	}
	var mu sync.Mutex
	down := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.URL.Path == "/api/embeddings":
			io.WriteString(w, `{"embedding":[1,2,3]}`)
		case down:
			http.Error(w, "offline", http.StatusServiceUnavailable)
		case r.URL.Path == "/collections/mg23":
			io.WriteString(w, `{"status":"ok"}`)
		case r.Method == http.MethodPut && r.URL.Path == "/collections/mg23/points":
			var request struct {
				Points []struct {
					ID      string
					Payload map[string]any
				}
			}
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Error(err)
				w.WriteHeader(400)
				return
			}
			if r.URL.Query().Get("wait") != "true" {
				t.Error("upsert must wait for server completion")
			}
			for _, p := range request.Points {
				points[p.ID] = p.Payload
			}
		case r.URL.Path == "/collections/mg23/points/delete":
			var request struct {
				Points []string
				Filter struct {
					Must []struct {
						IsEmpty struct{ Key string } `json:"is_empty"`
					}
				}
			}
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Error(err)
				w.WriteHeader(400)
				return
			}
			if r.URL.Query().Get("wait") != "true" {
				t.Error("delete must wait for server completion")
			}
			for _, id := range request.Points {
				delete(points, id)
			}
			if len(request.Filter.Must) == 1 && request.Filter.Must[0].IsEmpty.Key == "record_id" {
				for id, payload := range points {
					if payload["record_id"] == nil {
						delete(points, id)
					}
				}
			}
		case strings.HasSuffix(r.URL.Path, "/points/search"), strings.HasSuffix(r.URL.Path, "/points/scroll"):
			rows := []map[string]any{}
			for id, payload := range points {
				rows = append(rows, map[string]any{"id": id, "payload": payload})
			}
			var result any = rows
			if strings.HasSuffix(r.URL.Path, "/scroll") {
				result = map[string]any{"points": rows}
			}
			json.NewEncoder(w).Encode(map[string]any{"result": result})
		default:
			t.Errorf("unhandled %s %s", r.Method, r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	dir := t.TempDir()
	idx, err := OpenIndex(filepath.Join(dir, "index.json"))
	if err != nil {
		t.Fatal(err)
	}
	ctx := WithMemoryWriteActor(t.Context(), graphTestActor())
	open := func() (*HybridIndex, *JSONGraph, *QdrantBackend) {
		h, b, err := OpenAuthorityStore(ctx, idx, "qdrant", srv.URL+"|"+srv.URL+"|mg23", filepath.Join(dir, "graph.json"), SQLiteRecoveryOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return h, h.authority.(*JSONGraph), b.(*QdrantBackend)
	}
	h, g, _ := open()
	// Commit directly to the authority to prove this isn't a write-through test.
	const id = "MiXeD/original"
	r := MemoryRecord{ID: id, Text: "canonical needle"}
	if err := g.WriteMemoryRecord(ctx, r); err != nil {
		t.Fatal(err)
	}
	if err := h.seedProjectionWork(ctx, g); err != nil {
		t.Fatal(err)
	}
	if _, err := h.drainProjectionWork(ctx, g, time.Now()); err != nil {
		t.Fatal(err)
	}
	status, err := g.GraphStatus(ctx)
	if err != nil || status.ProjectionLag != 2 {
		t.Fatalf("outage must leave durable jobs: %+v, %v", status, err)
	}
	if err := h.ClosePortableAuthority(); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	down = false
	mu.Unlock()
	h, g, q := open()
	defer h.ClosePortableAuthority()
	now := time.Now().Add(time.Minute)
	if next, err := h.drainProjectionWork(ctx, g, now); err != nil || !next.IsZero() {
		t.Fatalf("replay: next=%v err=%v", next, err)
	}
	mu.Lock()
	if len(points) != 1 || points[stringToUUID(id)]["record_id"] != id || points[stringToUUID(id)]["text"] != r.Text {
		t.Errorf("rebuild did not replace legacy points with original ID and canonical payload: %v", points)
	}
	points[stringToUUID(id)]["text"] = "remote stale body"
	points["123"] = map[string]any{"text": "unknown point"}
	points["456"] = map[string]any{"record_id": "not-in-authority", "text": "dangling point"}
	mu.Unlock()
	direct := q.Search("needle", 10)
	if len(direct) != 2 || !slices.ContainsFunc(direct, func(m IndexedMemory) bool { return m.MemoryID == id }) {
		t.Fatalf("qdrant IDs: %+v", direct)
	}
	idx.Delete(id) // Only Qdrant can supply this hit.
	hits := h.SearchWithContext(ctx, "needle", 10)
	if len(hits) != 1 || hits[0].MemoryID != id || hits[0].Text != r.Text {
		t.Fatalf("unhydrated search hit: %+v", hits)
	}
	if hits := h.ListSession("unrelated", 10); len(hits) != 0 {
		t.Fatalf("projection-only session match: %+v", hits)
	}
	successor, err := g.UpdateMemoryRecord(ctx, id, map[string]any{"text": "successor needle"})
	if err != nil {
		t.Fatal(err)
	}
	// Both candidate lanes still contain the old hit; neither may return it.
	if err := idx.Add(state.MemoryDoc{MemoryID: id, Text: r.Text}); err != nil {
		t.Fatal(err)
	}
	if hits := h.SearchWithContext(ctx, "needle", 10); len(hits) != 0 {
		t.Fatalf("superseded hit leaked: %+v", hits)
	}
	if next, err := h.drainProjectionWork(ctx, g, now); err != nil || !next.IsZero() {
		t.Fatalf("revision drain: next=%v err=%v", next, err)
	}
	mu.Lock()
	_, oldExists := points[stringToUUID(id)]
	_, newExists := points[stringToUUID(successor.ID)]
	mu.Unlock()
	if oldExists || !newExists {
		t.Fatalf("Qdrant revision transition: old=%t new=%t", oldExists, newExists)
	}
	if hits := idx.Search("canonical", 10); slices.ContainsFunc(hits, func(m IndexedMemory) bool { return m.MemoryID == id }) {
		t.Fatalf("predecessor still in base index: %+v", hits)
	}
	if ok, err := g.ForgetMemoryRecord(ctx, successor.ID, ""); !ok || err != nil {
		t.Fatalf("forget: %t %v", ok, err)
	}
	mu.Lock()
	down = true
	mu.Unlock()
	if hits := h.SearchWithContext(ctx, "needle", 10); len(hits) != 0 {
		t.Fatalf("outage returned deleted content from base: %+v", hits)
	}
	if hits := h.ListSession(successor.Source.SessionID, 10); len(hits) != 0 {
		t.Fatalf("outage returned deleted session hit: %+v", hits)
	}
}
