package main

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"metiq/internal/agent"
	"metiq/internal/memory"
	"metiq/internal/store/state"
)

type sessionSearchTestIndex struct {
	memoryStoreStub
	searched []string
}

func (s *sessionSearchTestIndex) SearchSession(id, _ string, _ int) []memory.IndexedMemory {
	s.searched = append(s.searched, id)
	return []memory.IndexedMemory{
		{SessionID: "foreign_backend_hit", MemoryID: "unsafe", Role: "assistant", Source: memory.MemorySourceKindTurn, Text: "unsafe result"},
		{SessionID: id, MemoryID: "match-" + id, Role: "assistant", Source: memory.MemorySourceKindTurn, Text: "needle from " + id + strings.Repeat("x", 400)},
	}
}

func newSessionSearchFixture(t *testing.T) (context.Context, *state.DocsRepository, *state.SessionStore, *runtimeConfigStore) {
	t.Helper()
	docs := state.NewDocsRepository(newTestStore(), "search")
	sessions, err := state.NewSessionStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	cfg := newRuntimeConfigStore(state.ConfigDoc{})
	ctx := agent.ContextWithToolLifecycle(context.Background(), agent.ToolLifecycleContext{SessionID: "current"})
	return principalCtx(ctx, "alice", "operator.read"), docs, sessions, cfg
}

func putSearchTestSession(t *testing.T, docs *state.DocsRepository, sessions *state.SessionStore, id, owner, root string, meta map[string]any) {
	t.Helper()
	ctx := context.Background()
	if _, err := docs.PutSession(ctx, id, state.SessionDoc{Version: 1, SessionID: id, Meta: meta}); err != nil {
		t.Fatal(err)
	}
	if owner != "" {
		if _, err := docs.PutSessionSharing(ctx, id, state.SessionSharingDoc{Version: 1, SessionID: id, OwnerSubject: owner}); err != nil {
			t.Fatal(err)
		}
	}
	if err := sessions.Put(id, state.SessionEntry{SessionID: id, AgentID: "main", SpawnedWorkspace: root}); err != nil {
		t.Fatal(err)
	}
}

func TestSessionSearchFiltersBeforeSnippets(t *testing.T) {
	ctx, docs, sessions, cfg := newSessionSearchFixture(t)
	root := t.TempDir()
	putSearchTestSession(t, docs, sessions, "current", "alice", root, nil)
	putSearchTestSession(t, docs, sessions, "allowed", "alice", root, nil)
	putSearchTestSession(t, docs, sessions, "other-owner", "bob", root, nil)
	putSearchTestSession(t, docs, sessions, "other-workspace", "alice", t.TempDir(), nil)
	putSearchTestSession(t, docs, sessions, "missing-owner", "", root, nil)
	index := &sessionSearchTestIndex{}
	got, err := newSessionSearchHandler(cfg, docs, sessions, index)(ctx, map[string]any{"query": "needle"})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(index.searched)
	if !slices.Equal(index.searched, []string{"allowed", "current"}) {
		t.Fatalf("searched unauthorized keys: %v", index.searched)
	}
	if !strings.Contains(got, "needle from allowed") || !strings.Contains(got, "needle from current") || strings.Contains(got, "unsafe") || strings.Contains(got, strings.Repeat("x", 240)) {
		t.Fatalf("unexpected results: %s", got)
	}
}

func TestSessionSearchExcludesIncognitoAndEphemeral(t *testing.T) {
	ctx, docs, sessions, cfg := newSessionSearchFixture(t)
	root := t.TempDir()
	putSearchTestSession(t, docs, sessions, "current", "alice", root, nil)
	putSearchTestSession(t, docs, sessions, "agent:main:dashboard:incognito-123", "alice", root, nil)
	putSearchTestSession(t, docs, sessions, "flagged-private", "alice", root, map[string]any{"incognito": true})
	putSearchTestSession(t, docs, sessions, "flagged-ephemeral", "alice", root, map[string]any{"ephemeral": true})
	index := &sessionSearchTestIndex{}
	if _, err := newSessionSearchHandler(cfg, docs, sessions, index)(ctx, map[string]any{"query": "needle"}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(index.searched, []string{"current"}) {
		t.Fatalf("private candidates reached index: %v", index.searched)
	}
}
