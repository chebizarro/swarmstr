package main

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"metiq/internal/memory"
)

func TestRunMemoryCompactJSON(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	dbPath := filepath.Join(home, ".metiq", "memory.sqlite")
	b, err := memory.OpenSQLiteBackend(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	writeCLIMemoryFixture(t, b, memory.MemoryRecord{ID: "dup-a", Type: memory.MemoryRecordTypeFact, Scope: memory.MemoryRecordScopeProject, Text: "duplicate cli memory"})
	writeCLIMemoryFixture(t, b, memory.MemoryRecord{ID: "dup-b", Type: memory.MemoryRecordTypeFact, Scope: memory.MemoryRecordScopeProject, Text: "duplicate cli memory"})
	_ = b.Close()
	out, err := captureStdout(t, func() error { return runMemoryCompact([]string{"--json", "--path", dbPath}) })
	if err != nil {
		t.Fatalf("runMemoryCompact: %v", err)
	}
	if !strings.Contains(out, "\"deduped\"") || !strings.Contains(out, "\"ok\": true") {
		t.Fatalf("expected compact JSON, got: %s", out)
	}
}

func TestRunMemoryHealthReportAndFixAllConfirmation(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	dbPath := filepath.Join(home, ".metiq", "memory.sqlite")
	b, err := memory.OpenSQLiteBackend(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-24 * time.Hour)
	writeCLIMemoryFixture(t, b, memory.MemoryRecord{ID: "expired-cli", Type: memory.MemoryRecordTypeEpisode, Scope: memory.MemoryRecordScopeSession, Text: "old cli episode", ValidUntil: &past})
	_ = b.Close()
	out, err := captureStdout(t, func() error { return runMemoryHealth([]string{"--report", "--path", dbPath}) })
	if err != nil {
		t.Fatalf("runMemoryHealth report: %v", err)
	}
	if !strings.Contains(out, "Health score") || !strings.Contains(out, "metiq memory compact --expire-stale") {
		t.Fatalf("expected actionable health report, got: %s", out)
	}
	if err := runMemoryHealth([]string{"--fix-all", "--path", dbPath}); err == nil || !strings.Contains(err.Error(), "requires confirmation") {
		t.Fatalf("expected fix-all confirmation error, got %v", err)
	}
}

func TestRunMemoryHealthFixSafeJSON(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	dbPath := filepath.Join(home, ".metiq", "memory.sqlite")
	b, err := memory.OpenSQLiteBackend(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-24 * time.Hour)
	writeCLIMemoryFixture(t, b, memory.MemoryRecord{ID: "safe-cli", Type: memory.MemoryRecordTypeEpisode, Scope: memory.MemoryRecordScopeSession, Text: "safe cli episode", ValidUntil: &past})
	_ = b.Close()
	out, err := captureStdout(t, func() error { return runMemoryHealth([]string{"--fix-safe", "--json", "--path", dbPath}) })
	if err != nil {
		t.Fatalf("runMemoryHealth fix-safe: %v", err)
	}
	if !strings.Contains(out, "\"actions\"") || !strings.Contains(out, "health_score") {
		t.Fatalf("expected fix-safe JSON, got: %s", out)
	}
}

func writeCLIMemoryFixture(t *testing.T, b *memory.SQLiteBackend, r memory.MemoryRecord) {
	t.Helper()
	key, err := (memory.PartitionBinding{OwnerPubKey: "79be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798", WorkspaceID: "cli-fixture", SessionID: "cli-fixture"}).Key(r.Scope)
	if err != nil {
		t.Fatal(err)
	}
	if r.ValidUntil != nil {
		r.CreatedAt = r.ValidUntil.Add(-time.Hour)
	}
	ctx := memory.WithMemoryWriteActor(context.Background(), memory.GraphActor{ID: "system:test", PartitionKey: key})
	if err := b.WriteMemoryRecord(ctx, r); err != nil {
		t.Fatal(err)
	}
}
