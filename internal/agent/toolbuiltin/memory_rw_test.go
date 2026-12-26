package toolbuiltin

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

	"metiq/internal/agent"
	"metiq/internal/memory"
)

func newTestMemoryIndex(t *testing.T) *memory.Index {
	t.Helper()
	// Use a path that doesn't exist yet — OpenIndex handles os.IsNotExist gracefully.
	dir := t.TempDir()
	name := filepath.Join(dir, "test-memory.json")
	idx, err := memory.OpenIndex(name)
	if err != nil {
		t.Fatal(err)
	}
	return idx
}

func TestMemoryStoreTool_Basic(t *testing.T) {
	idx := newTestMemoryIndex(t)
	tool := MemoryStoreTool(idx)

	result, err := tool(context.Background(), map[string]any{
		"text": "remember to buy milk",
		"tags": []interface{}{"shopping", "reminder"},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var out map[string]any
	if err := json.Unmarshal([]byte(result), &out); err != nil {
		t.Fatalf("parse result: %v", err)
	}
	if out["stored"] != true {
		t.Error("expected stored=true")
	}
	id, ok := out["id"].(string)
	if !ok || id == "" {
		t.Error("expected non-empty id")
	}

	// Verify searchability and trusted interactive provenance.
	hits := idx.Search("milk", 5)
	if len(hits) == 0 {
		t.Fatal("expected stored memory to be searchable")
	}
	if !memory.IsMemoryInjectionEligible(hits[0]) {
		t.Fatalf("interactive memory_store result should be recall eligible: %#v", hits[0])
	}
}

func TestMemoryStoreTool_WithSessionID(t *testing.T) {
	idx := newTestMemoryIndex(t)
	r := agent.NewToolRegistry()
	r.RegisterWithDef("memory_store", MemoryStoreTool(idx), MemoryStoreDef)

	_, err := r.Execute(agent.ContextWithSessionID(context.Background(), "sess-ctx"), agent.ToolCall{
		Name: "memory_store",
		Args: map[string]any{
			"text":       "session scoped note",
			"session_id": "sess-abc",
			"tags":       []any{"project", "note"},
		},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	hits := idx.ListSession("sess-abc", 10)
	if len(hits) == 0 {
		t.Fatal("expected entry scoped to sess-abc")
	}
	if hits[0].OriginClass != string(memory.MemoryOriginAgent) || hits[0].SessionKind != string(memory.MemorySessionInteractive) {
		t.Fatalf("memory_store provenance = origin %q session %q", hits[0].OriginClass, hits[0].SessionKind)
	}
}

func TestMemoryStoreCompatToolStampsProvenance(t *testing.T) {
	idx, err := memory.OpenSQLiteBackend(filepath.Join(t.TempDir(), "memory.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = idx.Close() })
	trusted := memory.PartitionBinding{AgentID: "main", SessionID: "fixture"}
	ctx := agent.ContextWithMemoryScope(t.Context(), agent.MemoryScopeContext{AgentID: "main", SessionID: "fixture"})
	ctx = memory.WithMemoryAccess(ctx, memory.NewMemoryAccess(memory.AccessBinding{PartitionBinding: trusted, Agents: []string{"main"}}))
	tool := MemoryStoreCompatTool(idx)
	raw, err := tool(ctx, map[string]any{"text": "user prefers concise status updates", "topic": "user"})
	if err != nil {
		t.Fatalf("memory_store compat: %v", err)
	}
	var result memory.MemoryWriteResult
	if err := json.Unmarshal([]byte(raw), &result); err != nil || !result.Stored {
		t.Fatalf("memory_store compat: %s %v", raw, err)
	}
	access, _ := memory.MemoryAccessFromContext(ctx)
	hits, err := memory.AdmitMemoryHits(ctx, idx, access.ForPrompt(), []memory.IndexedMemory{{MemoryID: result.ID}})
	if err != nil || len(hits) != 1 || !memory.IsMemoryInjectionEligible(hits[0]) {
		t.Fatalf("compat memory should be recall eligible: %#v %v", hits, err)
	}
}

func TestMemoryStoreTool_TagsAsString(t *testing.T) {
	idx := newTestMemoryIndex(t)
	r := agent.NewToolRegistry()
	r.RegisterWithDef("memory_store", MemoryStoreTool(idx), MemoryStoreDef)
	// Tags provided as a single string should remain valid through the schema path.
	_, err := r.Execute(context.Background(), agent.ToolCall{
		Name: "memory_store",
		Args: map[string]any{
			"text": "tagged entry",
			"tags": "work",
		},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestMemoryStoreTool_MissingText(t *testing.T) {
	idx := newTestMemoryIndex(t)
	r := agent.NewToolRegistry()
	r.RegisterWithDef("memory_store", MemoryStoreTool(idx), MemoryStoreDef)
	_, err := r.Execute(context.Background(), agent.ToolCall{Name: "memory_store"})
	if err == nil {
		t.Error("expected error for missing text")
	}
}

func TestMemoryStoreTool_WithTopic(t *testing.T) {
	idx := newTestMemoryIndex(t)
	r := agent.NewToolRegistry()
	r.RegisterWithDef("memory_store", MemoryStoreTool(idx), MemoryStoreDef)
	_, err := r.Execute(context.Background(), agent.ToolCall{
		Name: "memory_store",
		Args: map[string]any{
			"text":  "user prefers UTC timestamps",
			"topic": "user",
		},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	hits := idx.Search("UTC", 5)
	if len(hits) != 1 {
		t.Fatalf("expected one stored memory, got %d", len(hits))
	}
	if hits[0].Topic != "user" {
		t.Fatalf("expected topic=user, got %+v", hits[0])
	}
}

func TestMemoryDeleteTool_Basic(t *testing.T) {
	idx := newTestMemoryIndex(t)
	storeTool := MemoryStoreTool(idx)
	deleteTool := MemoryDeleteTool(idx)

	storeResult, _ := storeTool(context.Background(), map[string]any{"text": "delete me"})
	var stored map[string]any
	json.Unmarshal([]byte(storeResult), &stored)
	id := stored["id"].(string)

	delResult, err := deleteTool(context.Background(), map[string]any{"id": id})
	if err != nil {
		t.Fatalf("delete error: %v", err)
	}
	var delOut map[string]any
	json.Unmarshal([]byte(delResult), &delOut)
	if delOut["deleted"] != true {
		t.Error("expected deleted=true")
	}

	// Verify it's gone.
	if hits := idx.Search("delete me", 5); len(hits) > 0 {
		t.Error("expected memory entry to be deleted")
	}
}

func TestMemoryDeleteTool_NotFound(t *testing.T) {
	idx := newTestMemoryIndex(t)
	tool := MemoryDeleteTool(idx)
	_, err := tool(context.Background(), map[string]any{"id": "nonexistent-id"})
	if err == nil {
		t.Error("expected error for nonexistent id")
	}
}

func TestMemoryDeleteTool_MissingID(t *testing.T) {
	idx := newTestMemoryIndex(t)
	tool := MemoryDeleteTool(idx)
	_, err := tool(context.Background(), map[string]any{})
	if err == nil {
		t.Error("expected error for missing id")
	}
}
