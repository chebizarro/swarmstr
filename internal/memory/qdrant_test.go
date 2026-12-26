package memory

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"metiq/internal/store/state"
)

type ctxKey string

type contextAwareBackendStub struct {
	addCalled           bool
	searchCalled        bool
	searchSessionCalled bool
	ctxValue            string
	searchResult        []IndexedMemory
	sessionSearchResult []IndexedMemory
	listSessionResult   []IndexedMemory
	listTopicResult     []IndexedMemory
	listTypeResult      []IndexedMemory
	listTaskResult      []IndexedMemory
	addedDocs           []state.MemoryDoc
	deleteIDs           []string
	deleteResult        bool
	status              BackendStatus
}

func (b *contextAwareBackendStub) Add(doc state.MemoryDoc) error { return nil }
func (b *contextAwareBackendStub) AddWithContext(ctx context.Context, doc state.MemoryDoc) {
	b.addCalled = true
	b.addedDocs = append(b.addedDocs, doc)
	if v, _ := ctx.Value(ctxKey("marker")).(string); v != "" {
		b.ctxValue = v
	}
}
func (b *contextAwareBackendStub) Search(query string, limit int) []IndexedMemory {
	return b.searchResult
}
func (b *contextAwareBackendStub) SearchWithContext(ctx context.Context, query string, limit int) []IndexedMemory {
	b.searchCalled = true
	if v, _ := ctx.Value(ctxKey("marker")).(string); v != "" {
		b.ctxValue = v
	}
	return b.searchResult
}
func (b *contextAwareBackendStub) SearchSession(sessionID, query string, limit int) []IndexedMemory {
	return b.sessionSearchResult
}
func (b *contextAwareBackendStub) SearchSessionWithContext(ctx context.Context, sessionID, query string, limit int) []IndexedMemory {
	b.searchSessionCalled = true
	if v, _ := ctx.Value(ctxKey("marker")).(string); v != "" {
		b.ctxValue = v
	}
	return b.sessionSearchResult
}
func (b *contextAwareBackendStub) ListSession(sessionID string, limit int) []IndexedMemory {
	return b.listSessionResult
}
func (b *contextAwareBackendStub) BackendStatus() BackendStatus {
	if b.status.Name != "" {
		return b.status
	}
	return BackendStatus{Name: "stub", Available: true}
}
func (b *contextAwareBackendStub) Count() int                                         { return 0 }
func (b *contextAwareBackendStub) SessionCount() int                                  { return 0 }
func (b *contextAwareBackendStub) Compact(maxEntries int) int                         { return 0 }
func (b *contextAwareBackendStub) Save() error                                        { return nil }
func (b *contextAwareBackendStub) Store(sessionID, text string, tags []string) string { return "" }
func (b *contextAwareBackendStub) Delete(id string) bool {
	b.deleteIDs = append(b.deleteIDs, id)
	return b.deleteResult
}
func (b *contextAwareBackendStub) ListByTopic(topic string, limit int) []IndexedMemory {
	return b.listTopicResult
}
func (b *contextAwareBackendStub) ListByType(memType string, limit int) []IndexedMemory {
	return b.listTypeResult
}
func (b *contextAwareBackendStub) ListByTaskID(taskID string, limit int) []IndexedMemory {
	return b.listTaskResult
}
func (b *contextAwareBackendStub) Close() error { return nil }

func TestContextAwareHelpersUseHybridIndexContextMethods(t *testing.T) {
	idx, err := OpenIndex(filepath.Join(t.TempDir(), "memory.json"))
	if err != nil {
		t.Fatalf("OpenIndex failed: %v", err)
	}
	backend := &contextAwareBackendStub{
		searchResult:        []IndexedMemory{{MemoryID: "g1", Text: "global hit"}},
		sessionSearchResult: []IndexedMemory{{MemoryID: "s1", SessionID: "sess", Text: "session hit"}},
	}
	hybrid := NewHybridIndex(idx, backend)
	ctx := context.WithValue(context.Background(), ctxKey("marker"), "present")

	AddDoc(ctx, hybrid, state.MemoryDoc{MemoryID: "m1", SessionID: "sess", Text: "hello", Unix: 1})
	if !backend.addCalled {
		t.Fatal("expected AddDoc to call backend AddWithContext through HybridIndex")
	}
	if got := idx.Count(); got != 1 {
		t.Fatalf("expected base index to be updated, got count=%d", got)
	}

	global := SearchDocs(ctx, hybrid, "hello", 5)
	if !backend.searchCalled {
		t.Fatal("expected SearchDocs to call backend SearchWithContext through HybridIndex")
	}
	if len(global) != 1 || global[0].Text != "global hit" {
		t.Fatalf("unexpected global search result: %#v", global)
	}

	session := SearchSessionDocs(ctx, hybrid, "sess", "hello", 5)
	if !backend.searchSessionCalled {
		t.Fatal("expected SearchSessionDocs to call backend SearchSessionWithContext through HybridIndex")
	}
	if len(session) != 1 || session[0].Text != "session hit" {
		t.Fatalf("unexpected session search result: %#v", session)
	}
	if backend.ctxValue != "present" {
		t.Fatalf("expected context value to propagate, got %q", backend.ctxValue)
	}
}

func TestHybridIndexStoreDeleteListAndCompactMirrorBackend(t *testing.T) {
	idx, err := OpenIndex(filepath.Join(t.TempDir(), "memory.json"))
	if err != nil {
		t.Fatalf("OpenIndex failed: %v", err)
	}
	backend := &contextAwareBackendStub{deleteResult: true}
	hybrid := NewHybridIndex(idx, backend)

	storedID, err := hybrid.Store(context.Background(), "sess-a", "remember backend parity", []string{"parity"})
	if err != nil {
		t.Fatal(err)
	}
	if storedID == "" {
		t.Fatal("expected Store to return generated id")
	}
	if !backend.addCalled || len(backend.addedDocs) != 1 {
		t.Fatalf("expected Store to mirror through AddWithContext, got %#v", backend.addedDocs)
	}
	if got := backend.addedDocs[0]; got.MemoryID != storedID || got.SessionID != "sess-a" || got.Text != "remember backend parity" {
		t.Fatalf("unexpected mirrored doc: %#v", got)
	}
	if got := idx.Count(); got != 1 {
		t.Fatalf("expected JSON index to contain stored doc, got count=%d", got)
	}

	backend.listSessionResult = []IndexedMemory{{MemoryID: "backend-session", SessionID: "sess-a", Unix: 1}}
	if got := hybrid.ListSession("sess-a", 10); len(got) != 2 || got[0].MemoryID != storedID || got[1].MemoryID != "backend-session" {
		t.Fatalf("expected ListSession to merge backend and JSON hits newest-first, got %#v", got)
	}
	backend.listSessionResult = nil
	if got := hybrid.ListSession("sess-a", 10); len(got) != 1 || got[0].MemoryID != storedID {
		t.Fatalf("expected ListSession to fall back to JSON index, got %#v", got)
	}

	hybrid.Add(state.MemoryDoc{MemoryID: "topic-local", SessionID: "sess-a", Text: "topic text", Topic: "agent", Type: state.MemoryTypeFact, TaskID: "task-1", Unix: 20})
	backend.listTopicResult = []IndexedMemory{{MemoryID: "backend-topic", Topic: "agent", Unix: 1}}
	if got := hybrid.ListByTopic("agent", 10); len(got) != 2 || got[0].MemoryID != "topic-local" || got[1].MemoryID != "backend-topic" {
		t.Fatalf("expected ListByTopic to merge backend and JSON hits newest-first, got %#v", got)
	}
	backend.listTopicResult = nil
	if got := hybrid.ListByTopic("agent", 10); len(got) != 1 || got[0].MemoryID != "topic-local" {
		t.Fatalf("expected ListByTopic fallback to JSON index, got %#v", got)
	}
	backend.listTypeResult = []IndexedMemory{{MemoryID: "backend-type", Type: state.MemoryTypeFact, Unix: 1}}
	if got := hybrid.ListByType(state.MemoryTypeFact, 10); len(got) != 2 || got[0].MemoryID != "topic-local" || got[1].MemoryID != "backend-type" {
		t.Fatalf("expected ListByType to merge backend and JSON hits newest-first, got %#v", got)
	}
	if got := hybrid.ListByType(state.MemoryTypeFact, 1); len(got) != 1 || got[0].MemoryID != "topic-local" {
		t.Fatalf("expected ListByType limit to keep newer JSON-only hit over stale backend subset, got %#v", got)
	}
	backend.listTaskResult = []IndexedMemory{{MemoryID: "backend-task", TaskID: "task-1", Unix: 1}}
	if got := hybrid.ListByTaskID("task-1", 10); len(got) != 2 || got[0].MemoryID != "topic-local" || got[1].MemoryID != "backend-task" {
		t.Fatalf("expected ListByTaskID to merge backend and JSON hits newest-first, got %#v", got)
	}

	backend.deleteIDs = nil
	if ok := hybrid.Delete(storedID); !ok {
		t.Fatal("expected Delete to report success")
	}
	if len(backend.deleteIDs) != 1 || backend.deleteIDs[0] != storedID {
		t.Fatalf("expected Delete to mirror backend deletion, got %#v", backend.deleteIDs)
	}
	if got := idx.Search("parity", 10); len(got) != 0 {
		t.Fatalf("expected deleted doc removed from JSON index, got %#v", got)
	}

	backend.deleteIDs = nil
	hybrid.Add(state.MemoryDoc{MemoryID: "old-1", Text: "old one", Unix: 1})
	hybrid.Add(state.MemoryDoc{MemoryID: "old-2", Text: "old two", Unix: 2})
	hybrid.Add(state.MemoryDoc{MemoryID: "new-3", Text: "new three", Unix: 3})
	removed := hybrid.Compact(1)
	if removed != 3 {
		t.Fatalf("expected compact to remove 3 oldest entries, got %d", removed)
	}
	wantDeleted := map[string]bool{"old-1": true, "old-2": true, "new-3": true}
	if len(backend.deleteIDs) != len(wantDeleted) {
		t.Fatalf("expected compact backend deletes for %v, got %#v", wantDeleted, backend.deleteIDs)
	}
	for _, id := range backend.deleteIDs {
		if !wantDeleted[id] {
			t.Fatalf("unexpected compact delete id %q; all deletes %#v", id, backend.deleteIDs)
		}
	}
	if got := idx.Count(); got != 1 {
		t.Fatalf("expected one indexed doc after compact, got %d", got)
	}
}

func TestHybridIndexDurablyRepairsMissedBackendAdds(t *testing.T) {
	idxPath := filepath.Join(t.TempDir(), "memory.json")
	idx, err := OpenIndex(idxPath)
	if err != nil {
		t.Fatalf("OpenIndex failed: %v", err)
	}
	backend := &contextAwareBackendStub{
		status: BackendStatus{Name: "stub", Available: false, Degraded: true, LastError: "down"},
	}
	hybrid := NewHybridIndex(idx, backend)
	hybrid.AddWithContext(context.Background(), state.MemoryDoc{
		MemoryID:  "repair-add",
		SessionID: "sess",
		Text:      "queued while backend degraded",
		Keywords:  []string{"repair"},
		Unix:      100,
	})
	if hybrid.repairQueue == nil || hybrid.repairQueue.len() != 1 {
		t.Fatalf("expected one queued add repair, got queue=%#v", hybrid.repairQueue)
	}
	if _, err := os.Stat(idxPath + ".backend-repair.json"); err != nil {
		t.Fatalf("expected durable repair queue file: %v", err)
	}

	backend.addedDocs = nil
	backend.status = BackendStatus{Name: "stub", Available: true}
	reloaded := NewHybridIndex(idx, backend)
	result := reloaded.RepairBackendParity(context.Background())
	if result.Attempted != 1 || result.Repaired != 1 || result.Remaining != 0 {
		t.Fatalf("unexpected repair result: %#v", result)
	}
	if len(backend.addedDocs) != 1 {
		t.Fatalf("expected repaired add to replay once, got %#v", backend.addedDocs)
	}
	if got := backend.addedDocs[0]; got.MemoryID != "repair-add" || got.Text != "queued while backend degraded" || len(got.Keywords) != 1 || got.Keywords[0] != "repair" {
		t.Fatalf("unexpected repaired doc: %#v", got)
	}
	if _, err := os.Stat(idxPath + ".backend-repair.json"); !os.IsNotExist(err) {
		t.Fatalf("expected empty repair queue file to be removed, stat err=%v", err)
	}
}

func TestHybridIndexDurablyRepairsMissedBackendDeletes(t *testing.T) {
	idxPath := filepath.Join(t.TempDir(), "memory.json")
	idx, err := OpenIndex(idxPath)
	if err != nil {
		t.Fatalf("OpenIndex failed: %v", err)
	}
	backend := &contextAwareBackendStub{status: BackendStatus{Name: "stub", Available: true}}
	hybrid := NewHybridIndex(idx, backend)
	hybrid.AddWithContext(context.Background(), state.MemoryDoc{MemoryID: "repair-delete", Text: "remove me", Unix: 100})

	backend.status = BackendStatus{Name: "stub", Available: false, Degraded: true, LastError: "down"}
	backend.deleteResult = false
	if ok := hybrid.Delete("repair-delete"); !ok {
		t.Fatal("expected JSON index delete to report success")
	}
	if hybrid.repairQueue == nil || hybrid.repairQueue.len() != 1 {
		t.Fatalf("expected one queued delete repair, got queue=%#v", hybrid.repairQueue)
	}

	backend.deleteIDs = nil
	backend.status = BackendStatus{Name: "stub", Available: true}
	reloaded := NewHybridIndex(idx, backend)
	result := reloaded.RepairBackendParity(context.Background())
	if result.Attempted != 1 || result.Repaired != 1 || result.Remaining != 0 {
		t.Fatalf("unexpected delete repair result: %#v", result)
	}
	if len(backend.deleteIDs) != 1 || backend.deleteIDs[0] != "repair-delete" {
		t.Fatalf("expected delete tombstone to replay once, got %#v", backend.deleteIDs)
	}
	if _, err := os.Stat(idxPath + ".backend-repair.json"); !os.IsNotExist(err) {
		t.Fatalf("expected empty repair queue file to be removed, stat err=%v", err)
	}
}

func TestHybridIndexDeleteRepairUsesPersistedJSONAsSourceOfTruth(t *testing.T) {
	idxPath := filepath.Join(t.TempDir(), "memory.json")
	idx, err := OpenIndex(idxPath)
	if err != nil {
		t.Fatalf("OpenIndex failed: %v", err)
	}
	backend := &contextAwareBackendStub{status: BackendStatus{Name: "stub", Available: true}}
	hybrid := NewHybridIndex(idx, backend)
	hybrid.AddWithContext(context.Background(), state.MemoryDoc{MemoryID: "still-present", Text: "persisted truth", Unix: 100})
	if err := idx.Save(); err != nil {
		t.Fatalf("save JSON index before failed delete: %v", err)
	}

	backend.status = BackendStatus{Name: "stub", Available: false, Degraded: true, LastError: "down"}
	backend.deleteResult = false
	if ok := hybrid.Delete("still-present"); !ok {
		t.Fatal("expected JSON index delete to report success")
	}

	reopened, err := OpenIndex(idxPath)
	if err != nil {
		t.Fatalf("reopen JSON index: %v", err)
	}
	backend.addedDocs = nil
	backend.deleteIDs = nil
	backend.status = BackendStatus{Name: "stub", Available: true}
	reloaded := NewHybridIndex(reopened, backend)
	result := reloaded.RepairBackendParity(context.Background())
	if result.Attempted != 1 || result.Repaired != 1 || result.Remaining != 0 {
		t.Fatalf("unexpected repair result: %#v", result)
	}
	if len(backend.addedDocs) != 1 || backend.addedDocs[0].MemoryID != "still-present" {
		t.Fatalf("expected repair to re-add doc from persisted JSON index, got %#v", backend.addedDocs)
	}
	if len(backend.deleteIDs) != 0 {
		t.Fatalf("did not expect stale tombstone to delete persisted JSON doc, got %#v", backend.deleteIDs)
	}
}

func TestQdrantAddWithContextPersistsTopicKeywordsAndUnix(t *testing.T) {
	var upsert struct {
		Points []struct {
			Payload map[string]any `json:"payload"`
		} `json:"points"`
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/embeddings":
			_ = json.NewDecoder(r.Body).Decode(&map[string]any{})
			_ = json.NewEncoder(w).Encode(map[string]any{"embedding": []float32{0.1, 0.2, 0.3}})
		case "/collections/test/points":
			if err := json.NewDecoder(r.Body).Decode(&upsert); err != nil {
				t.Fatalf("decode upsert body: %v", err)
			}
			w.WriteHeader(http.StatusOK)
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer server.Close()

	backend := &QdrantBackend{
		qdrantURL:  server.URL,
		ollamaURL:  server.URL,
		collection: "test",
		client:     server.Client(),
	}
	backend.AddWithContext(context.Background(), state.MemoryDoc{
		MemoryID:  "mem-1",
		SessionID: "session-a",
		Text:      "remember this",
		Topic:     "project",
		Keywords:  []string{"project", "deadline"},
		Unix:      1712345678,
	})
	if len(upsert.Points) != 1 {
		t.Fatalf("expected one point payload, got %#v", upsert.Points)
	}
	payload := upsert.Points[0].Payload
	if got, _ := payload["topic"].(string); got != "project" {
		t.Fatalf("expected topic to persist, got %#v", payload["topic"])
	}
	keywords, _ := payload["keywords"].([]any)
	if len(keywords) != 2 || keywords[0] != "project" || keywords[1] != "deadline" {
		t.Fatalf("expected keywords to persist, got %#v", payload["keywords"])
	}
	if got, _ := payload["unix"].(float64); int64(got) != 1712345678 {
		t.Fatalf("expected unix to persist, got %#v", payload["unix"])
	}
}

func TestQdrantDeleteNormalizesIDs(t *testing.T) {
	var got struct {
		Points []string `json:"points"`
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/collections/test":
			_ = json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{"points_count": 0}})
		case "/collections/test/points/" + stringToUUID("plain-id"):
			_ = json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{"id": stringToUUID("plain-id")}})
		case "/collections/test/points/delete":
			if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
				t.Fatalf("decode delete body: %v", err)
			}
			w.WriteHeader(http.StatusOK)
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer server.Close()

	backend := &QdrantBackend{
		qdrantURL:  server.URL,
		collection: "test",
		client:     server.Client(),
	}
	if ok := backend.Delete("plain-id"); !ok {
		t.Fatal("expected delete to succeed")
	}
	if len(got.Points) != 1 {
		t.Fatalf("expected one point id, got %#v", got.Points)
	}
	if got.Points[0] != stringToUUID("plain-id") {
		t.Fatalf("expected normalized UUID %q, got %q", stringToUUID("plain-id"), got.Points[0])
	}
}

func TestQdrantSearchRepairsMissingCollectionAndClearsDegradedState(t *testing.T) {
	collectionExists := false
	collectionCreates := 0
	searchCalls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/embeddings":
			_ = json.NewEncoder(w).Encode(map[string]any{"embedding": []float32{0.1, 0.2, 0.3}})
		case "/collections/test":
			if r.Method == http.MethodGet {
				if collectionExists {
					_ = json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{"points_count": 1}})
					return
				}
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`missing collection`))
				return
			}
			if r.Method == http.MethodPut {
				collectionCreates++
				collectionExists = true
				_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok"})
				return
			}
			t.Fatalf("unexpected method: %s", r.Method)
		case "/collections/test/points/search":
			searchCalls++
			if !collectionExists {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`missing collection`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"result": []map[string]any{{
					"id":      stringToUUID("mem-1"),
					"score":   0.99,
					"payload": map[string]any{"record_id": "mem-1", "text": "remembered", "session_id": "sess"},
				}},
			})
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer server.Close()

	backend := &QdrantBackend{
		qdrantURL:  server.URL,
		ollamaURL:  server.URL,
		collection: "test",
		client:     server.Client(),
	}
	results := backend.SearchWithContext(context.Background(), "remember", 5)
	if len(results) != 1 || results[0].MemoryID != "mem-1" || results[0].Text != "remembered" {
		t.Fatalf("expected repaired search result, got %#v", results)
	}
	if collectionCreates != 1 {
		t.Fatalf("expected one collection repair, got %d", collectionCreates)
	}
	if searchCalls != 2 {
		t.Fatalf("expected search retry after repair, got %d calls", searchCalls)
	}
	status := backend.BackendStatus()
	if status.Degraded {
		t.Fatalf("expected backend to recover, got %#v", status)
	}
}

func TestQdrantSearchBackoffSuppressesImmediateRetryUntilCooldownExpires(t *testing.T) {
	embedCalls := 0
	searchCalls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/embeddings":
			embedCalls++
			if embedCalls == 1 {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`boom`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"embedding": []float32{0.1, 0.2, 0.3}})
		case "/collections/test/points/search":
			searchCalls++
			_ = json.NewEncoder(w).Encode(map[string]any{
				"result": []map[string]any{{
					"id":      stringToUUID("mem-1"),
					"score":   0.99,
					"payload": map[string]any{"record_id": "mem-1", "text": "remembered"},
				}},
			})
		case "/collections/test":
			_ = json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{"points_count": 1}})
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer server.Close()

	backend := &QdrantBackend{
		qdrantURL:  server.URL,
		ollamaURL:  server.URL,
		collection: "test",
		client:     server.Client(),
	}
	if got := backend.SearchWithContext(context.Background(), "remember", 5); got != nil {
		t.Fatalf("expected first search failure, got %#v", got)
	}
	status := backend.BackendStatus()
	if !status.Degraded || status.ConsecutiveFailures != 1 || status.NextRetryUnix == 0 {
		t.Fatalf("expected degraded status after failure, got %#v", status)
	}
	if !strings.Contains(status.LastError, "embed search") || !strings.Contains(status.LastError, "status 500") {
		t.Fatalf("expected embed HTTP status failure in status, got %#v", status)
	}
	if got := backend.SearchWithContext(context.Background(), "remember", 5); got != nil {
		t.Fatalf("expected cooldown to suppress immediate retry, got %#v", got)
	}
	if embedCalls != 1 {
		t.Fatalf("expected cooldown to skip re-embedding, got %d calls", embedCalls)
	}
	backend.mu.Lock()
	backend.nextRetryAt = time.Now().Add(-time.Second)
	backend.mu.Unlock()
	results := backend.SearchWithContext(context.Background(), "remember", 5)
	if len(results) != 1 || results[0].MemoryID != "mem-1" || results[0].Text != "remembered" {
		t.Fatalf("expected successful retry after cooldown, got %#v", results)
	}
	if searchCalls != 1 {
		t.Fatalf("expected one successful search after cooldown, got %d", searchCalls)
	}
	if status := backend.BackendStatus(); status.Degraded {
		t.Fatalf("expected recovered backend after successful retry, got %#v", status)
	}
}

func TestOpenQdrantBackendWithProviderUsesSharedEmbeddingDimensions(t *testing.T) {
	createdDims := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/collections/"):
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/collections/"):
			var body struct {
				Vectors struct {
					Size int `json:"size"`
				} `json:"vectors"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode create collection: %v", err)
			}
			createdDims = body.Vectors.Size
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	provider := StaticMemoryEmbeddingProvider{
		Provider: EmbeddingProvider{ID: "contract", Model: "test", Version: "v1"},
		Dims:     3,
	}
	backend, err := OpenQdrantBackendWithProvider(server.URL+"||test", provider)
	if err != nil {
		t.Fatal(err)
	}
	if createdDims != 3 {
		t.Fatalf("collection used %d dimensions, want provider dimensions 3", createdDims)
	}
	if got := backend.EmbeddingProvider(); got.ID != "contract" || got.Model != "test" {
		t.Fatalf("unexpected provider metadata: %#v", got)
	}
}

func TestHybridIndexMemoryStatusReflectsBackendFallback(t *testing.T) {
	idx, err := OpenIndex(filepath.Join(t.TempDir(), "memory.json"))
	if err != nil {
		t.Fatalf("OpenIndex failed: %v", err)
	}
	backend := &contextAwareBackendStub{}
	hybrid := NewHybridIndex(idx, backend)
	status := hybrid.MemoryStatus()
	if status.Kind != "hybrid" {
		t.Fatalf("expected hybrid store status, got %#v", status)
	}
	if status.FallbackActive {
		t.Fatalf("did not expect fallback active for healthy backend, got %#v", status)
	}
	if status.Primary.Name != "stub" || status.Fallback == nil || status.Fallback.Name != "json-fts" {
		t.Fatalf("unexpected hybrid status: %#v", status)
	}
}
