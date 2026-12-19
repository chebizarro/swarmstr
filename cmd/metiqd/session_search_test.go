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
		{SessionID: id, MemoryID: id + ":removed:3", Unix: 3, Role: "assistant", Source: memory.MemorySourceKindTurn, Text: "branch-only stale result"},
		{SessionID: id, MemoryID: id + ":message:5", Unix: 5, Role: "assistant", Source: memory.MemorySourceKindTurn, Text: "needle"},
	}
}

func newSessionSearchFixture(t *testing.T) (context.Context, *state.DocsRepository, *state.SessionStore, *state.TranscriptRepository, *runtimeConfigStore) {
	t.Helper()
	backing := newTestStore()
	docs := state.NewDocsRepository(backing, "search")
	sessions, err := state.NewSessionStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	cfg := newRuntimeConfigStore(state.ConfigDoc{})
	ctx := agent.ContextWithToolLifecycle(context.Background(), agent.ToolLifecycleContext{SessionID: "current"})
	return principalCtx(ctx, "alice", "operator.read"), docs, sessions, state.NewTranscriptRepository(backing, "search").BindSessionStore(sessions), cfg
}

func putSearchTestSession(t *testing.T, docs *state.DocsRepository, sessions *state.SessionStore, transcripts *state.TranscriptRepository, id, owner, root string, meta map[string]any) {
	t.Helper()
	ctx := context.Background()
	if _, err := docs.PutSession(ctx, id, state.SessionDoc{Version: 1, SessionID: id, Meta: meta}); err != nil {
		t.Fatal(err)
	}
	if owner != "" {
		if _, err := docs.PutSessionSharing(ctx, id, state.SessionSharingDoc{Version: 1, SessionID: id, OwnerSubject: owner, Visibility: agent.ArgString(meta, "visibility")}); err != nil {
			t.Fatal(err)
		}
	}
	if err := sessions.Put(id, state.SessionEntry{SessionID: id, AgentID: "main", SpawnedWorkspace: root}); err != nil {
		t.Fatal(err)
	}
	if _, err := transcripts.PutEntry(ctx, state.TranscriptEntryDoc{SessionID: id, EntryID: "message", Role: "assistant", Unix: 5, Text: "needle from " + id + strings.Repeat("x", 400)}); err != nil {
		t.Fatal(err)
	}
}

func TestSessionSearchFiltersBeforeSnippets(t *testing.T) {
	ctx, docs, sessions, transcripts, cfg := newSessionSearchFixture(t)
	root := t.TempDir()
	putSearchTestSession(t, docs, sessions, transcripts, "current", "alice", root, map[string]any{"visibility": "draft"})
	putSearchTestSession(t, docs, sessions, transcripts, "allowed", "alice", root, nil)
	putSearchTestSession(t, docs, sessions, transcripts, "other-owner", "bob", root, nil)
	putSearchTestSession(t, docs, sessions, transcripts, "other-workspace", "alice", t.TempDir(), nil)
	putSearchTestSession(t, docs, sessions, transcripts, "missing-owner", "", root, nil)
	if _, err := transcripts.PutDetachedEntry(ctx, state.TranscriptEntryDoc{SessionID: "allowed", EntryID: "removed", Role: "assistant", Unix: 3, Text: "branch-only stale result"}); err != nil {
		t.Fatal(err)
	}
	index := &sessionSearchTestIndex{}
	got, err := newSessionSearchHandler(cfg, docs, sessions, transcripts, index)(ctx, map[string]any{"query": "needle"})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(index.searched)
	if !slices.Equal(index.searched, []string{"allowed", "current"}) {
		t.Fatalf("searched unauthorized keys: %v", index.searched)
	}
	if !strings.Contains(got, "needle from allowed") || !strings.Contains(got, "needle from current") || strings.Contains(got, "unsafe") || strings.Contains(got, "stale result") || !strings.Contains(got, `"entryId":"message"`) || strings.Contains(got, strings.Repeat("x", 240)) {
		t.Fatalf("unexpected results: %s", got)
	}
}

func TestSessionSearchDoesNotTransferPrivateTextIntoSharedTurn(t *testing.T) {
	ctx, docs, sessions, transcripts, cfg := newSessionSearchFixture(t)
	root := t.TempDir()
	putSearchTestSession(t, docs, sessions, transcripts, "current", "alice", root, map[string]any{"visibility": "shared"})
	putSearchTestSession(t, docs, sessions, transcripts, "private", "alice", root, map[string]any{"visibility": "draft"})
	index := &sessionSearchTestIndex{}
	if _, err := newSessionSearchHandler(cfg, docs, sessions, transcripts, index)(ctx, map[string]any{"query": "needle"}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(index.searched, []string{"current"}) {
		t.Fatalf("searched into shared destination: %v", index.searched)
	}
}

func TestSessionSearchHonorsPersistedLocalScope(t *testing.T) {
	ctx, docs, sessions, transcripts, cfg := newSessionSearchFixture(t)
	root := t.TempDir()
	cfg.Set(state.ConfigDoc{Agents: []state.AgentConfig{{ID: "main", WorkspaceDir: root}}})
	putSearchTestSession(t, docs, sessions, transcripts, "current", "alice", "", map[string]any{"visibility": "draft"})
	putSearchTestSession(t, docs, sessions, transcripts, "same-workspace", "alice", root, nil)
	entry, _ := sessions.Get("current")
	entry.MemoryScope = state.AgentMemoryScopeLocal
	if err := sessions.Put("current", entry); err != nil {
		t.Fatal(err)
	}
	index := &sessionSearchTestIndex{}
	if _, err := newSessionSearchHandler(cfg, docs, sessions, transcripts, index)(ctx, map[string]any{"query": "needle"}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(index.searched, []string{"current"}) {
		t.Fatalf("local session crossed scope: %v", index.searched)
	}
}

func TestSessionSearchExcludesIncognitoAndEphemeral(t *testing.T) {
	ctx, docs, sessions, transcripts, cfg := newSessionSearchFixture(t)
	root := t.TempDir()
	putSearchTestSession(t, docs, sessions, transcripts, "current", "alice", root, map[string]any{"visibility": "draft"})
	putSearchTestSession(t, docs, sessions, transcripts, "agent:main:dashboard:incognito-123", "alice", root, nil)
	putSearchTestSession(t, docs, sessions, transcripts, "flagged-private", "alice", root, map[string]any{"incognito": true})
	putSearchTestSession(t, docs, sessions, transcripts, "flagged-ephemeral", "alice", root, map[string]any{"ephemeral": true})
	index := &sessionSearchTestIndex{}
	if _, err := newSessionSearchHandler(cfg, docs, sessions, transcripts, index)(ctx, map[string]any{"query": "needle"}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(index.searched, []string{"current"}) {
		t.Fatalf("private candidates reached index: %v", index.searched)
	}
}
