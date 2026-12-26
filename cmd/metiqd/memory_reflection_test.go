package main

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"metiq/internal/agent/toolbuiltin"
	"metiq/internal/memory"
)

func TestPortableMemoryReflectionToolsAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	open := func() (*memory.HybridIndex, func()) {
		t.Helper()
		idx, err := memory.OpenIndex(filepath.Join(dir, "index.json"))
		if err != nil {
			t.Fatal(err)
		}
		store, backend, err := memory.OpenAuthorityStore(t.Context(), idx, "json-fts", filepath.Join(dir, "backend"), filepath.Join(dir, "graph.json"), memory.SQLiteRecoveryOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return store, func() {
			if err := store.ClosePortableAuthority(); err != nil {
				t.Fatal(err)
			}
			if err := backend.Close(); err != nil {
				t.Fatal(err)
			}
		}
	}
	binding := memory.PartitionBinding{OwnerPubKey: strings.Repeat("a", 64), AgentID: "main"}
	ctx := memory.WithMemoryAccess(t.Context(), memory.NewMemoryAccess(memory.AccessBinding{PartitionBinding: binding, Agents: []string{"main"}}))
	key, err := binding.Key(memory.MemoryRecordScopeUser)
	if err != nil {
		t.Fatal(err)
	}
	store, closeStore := open()
	write := memory.WithMemoryWriteActor(ctx, memory.GraphActor{ID: "agent:main", AgentID: "main", PartitionKey: key})
	if err := store.WriteMemoryRecord(write, memory.MemoryRecord{ID: "Source", Type: memory.MemoryRecordTypeEpisode, Scope: memory.MemoryRecordScopeUser, Subject: "deploy", Text: "We decided to require a canary rollout before deploying.", OriginClass: memory.MemoryOriginAgent, SessionKind: memory.MemorySessionInteractive}); err != nil {
		t.Fatal(err)
	}
	reflect := func(store *memory.HybridIndex) memory.ReflectionCandidate {
		t.Helper()
		raw, err := toolbuiltin.MemoryReflectTool(store)(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		var result memory.MemoryReflectResult
		if err := json.Unmarshal([]byte(raw), &result); err != nil || len(result.Candidates) != 1 {
			t.Fatalf("reflect: %s, %v", raw, err)
		}
		return result.Candidates[0]
	}
	pending := reflect(store)
	closeStore()
	store, closeStore = open()
	if loaded := reflect(store); loaded.ID != pending.ID || loaded.Status != memory.ReflectionCandidateStatusPending || !loaded.CreatedAt.Equal(pending.CreatedAt) {
		t.Fatalf("wrong pending candidate after restart: %+v", loaded)
	}
	raw, err := toolbuiltin.MemoryApplyReflectionTool(store)(ctx, map[string]any{"candidate_id": pending.ID})
	if err != nil {
		t.Fatal(err)
	}
	var applied memory.MemoryApplyReflectionResult
	if err := json.Unmarshal([]byte(raw), &applied); err != nil || !applied.Applied || applied.Candidate.Status != memory.ReflectionCandidateStatusPromoted || applied.Record == nil {
		t.Fatalf("apply: %s, %v", raw, err)
	}
	closeStore()
	store, closeStore = open()
	defer closeStore()
	raw, err = toolbuiltin.MemoryApplyReflectionTool(store)(ctx, map[string]any{"candidate_id": pending.ID})
	if err != nil {
		t.Fatal(err)
	}
	var replay memory.MemoryApplyReflectionResult
	if err := json.Unmarshal([]byte(raw), &replay); err != nil || replay.Applied || replay.Candidate.Status != memory.ReflectionCandidateStatusPromoted || replay.Candidate.AppliedRecordID != applied.Record.ID {
		t.Fatalf("replay: %s, %v", raw, err)
	}
	if r, ok, err := store.GetMemoryRecord(ctx, applied.Record.ID); err != nil || !ok || r.Text != applied.Record.Text {
		t.Fatalf("not reloaded with candidate: %+v, %v", r, err)
	}
}
