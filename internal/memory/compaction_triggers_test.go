package memory

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"metiq/internal/memory/lancedb"
	"metiq/internal/store/state"
)

func TestShouldCompactMemoryWriteThreshold(t *testing.T) {
	now := time.Date(2026, 5, 8, 10, 0, 0, 0, time.Local)
	decision := ShouldCompactMemory(context.Background(), MemoryCompactionState{WritesSinceCompact: 1000, Now: now}, MemoryCompactionPolicy{WriteThreshold: 1000, Now: func() time.Time { return now }, Load: func(context.Context) MemoryCompactionLoad { return MemoryCompactionLoad{} }})
	if !decision.Due || decision.Reason != "write_threshold" || decision.Skipped {
		t.Fatalf("unexpected decision: %+v", decision)
	}
}

func TestShouldCompactMemoryDaily3AMAndLoadSkip(t *testing.T) {
	now := time.Date(2026, 5, 8, 3, 5, 0, 0, time.Local)
	decision := ShouldCompactMemory(context.Background(), MemoryCompactionState{WritesSinceCompact: 1, LastWriteAt: now.Add(-time.Hour), Now: now}, MemoryCompactionPolicy{WriteThreshold: 1000, DailyHour: 3, Now: func() time.Time { return now }, Load: func(context.Context) MemoryCompactionLoad { return MemoryCompactionLoad{CPUPercent: 81} }})
	if !decision.Due || decision.Reason != "daily_3am" || !decision.Skipped {
		t.Fatalf("expected daily due but CPU skipped, got: %+v", decision)
	}
}

func TestShouldCompactMemorySchedulesNextSlotAfterLateWrite(t *testing.T) {
	now := time.Date(2026, 5, 8, 12, 0, 0, 0, time.Local)
	decision := ShouldCompactMemory(context.Background(), MemoryCompactionState{WritesSinceCompact: 1, DirtySince: now, Now: now}, DefaultMemoryCompactionPolicy())
	want := time.Date(2026, 5, 9, 3, 0, 0, 0, time.Local)
	if decision.Due || !decision.NextCheck.Equal(want) {
		t.Fatalf("late write scheduled at %+v, want %v", decision, want)
	}
	before := time.Date(2026, 5, 8, 1, 0, 0, 0, time.Local)
	if got := dailyCompactionDate(CompactionConfig{Now: before}); got != "" {
		t.Fatalf("manual compaction consumed daily slot: %s", got)
	}
	midnight := 0
	if got := dailyCompactionDate(CompactionConfig{Now: before, DailyHour: &midnight}); got != "2026-05-08" {
		t.Fatalf("midnight policy not honored: %s", got)
	}
}

func TestShouldCompactMemoryStartupAge(t *testing.T) {
	now := time.Date(2026, 5, 8, 9, 0, 0, 0, time.UTC)
	decision := ShouldCompactMemory(context.Background(), MemoryCompactionState{Startup: true, RecordCount: 1, LastCompactedAt: now.Add(-31 * 24 * time.Hour), Now: now}, MemoryCompactionPolicy{StartupMaxAge: 30 * 24 * time.Hour, Now: func() time.Time { return now }, Load: func(context.Context) MemoryCompactionLoad { return MemoryCompactionLoad{} }})
	if !decision.Due || decision.Reason != "startup_age_threshold" {
		t.Fatalf("unexpected decision: %+v", decision)
	}
}

func TestMemoryMaintenanceCommitAndNoOp(t *testing.T) {
	ctx := context.Background()
	b, err := OpenSQLiteBackend(filepath.Join(t.TempDir(), "memory.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	doc := state.MemoryDoc{MemoryID: "some-id", SessionID: "session", Text: "some stored text", Unix: 100}
	addSQLiteFixtureDoc(t, b, doc)
	select {
	case <-b.MaintenanceWakeups():
	default:
		t.Fatal("committed insert did not wake maintenance")
	}
	addSQLiteFixtureDoc(t, b, doc)
	if err := b.AddWithContext(sqliteFixtureContext(t, MemoryRecordScopeSession, "session"), state.MemoryDoc{MemoryID: "invalid"}); err == nil {
		t.Fatal("invalid write succeeded")
	}
	select {
	case <-b.MaintenanceWakeups():
		t.Fatal("no-op or failed write woke maintenance")
	default:
	}
	s, err := b.MemoryCompactionState(ctx)
	if err != nil || s.WritesSinceCompact != 1 || s.DirtySince.IsZero() {
		t.Fatalf("unexpected state %+v: %v", s, err)
	}
}

func TestJSONVectorMaintenancePersistsDirtyState(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "vectors.json")
	v, err := lancedb.New(lancedb.Options{Path: path})
	if err != nil {
		t.Fatal(err)
	}
	b := &LanceDBBackend{store: v}
	doc := lancedb.VectorDocument{ID: "x", Text: "hello", Vector: []float32{1, 0}, Metadata: map[string]any{"unix": int64(5), "keywords": []string{"hello"}}}
	if err := v.Upsert(ctx, []lancedb.VectorDocument{doc}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-b.MaintenanceWakeups():
	default:
		t.Fatal("JSON commit did not wake maintenance")
	}
	if err := v.Upsert(ctx, []lancedb.VectorDocument{doc}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-b.MaintenanceWakeups():
		t.Fatal("JSON replay signaled a mutation")
	default:
	}
	v, err = lancedb.New(lancedb.Options{Path: path})
	if err != nil {
		t.Fatal(err)
	}
	b.store = v
	if err := v.Upsert(ctx, []lancedb.VectorDocument{doc}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-b.MaintenanceWakeups():
		t.Fatal("JSON replay after reopen signaled a mutation")
	default:
	}
	s, err := b.MemoryCompactionState(ctx)
	if err != nil || s.WritesSinceCompact != 1 || s.RecordCount != 1 {
		t.Fatalf("reopened state %+v: %v", s, err)
	}
	if _, err := b.CompactMemoryRecords(ctx, CompactionConfig{Reason: "daily_3am"}); err != nil {
		t.Fatal(err)
	}
	v, err = lancedb.New(lancedb.Options{Path: path})
	if err != nil {
		t.Fatal(err)
	}
	b.store = v
	s, err = b.MemoryCompactionState(ctx)
	if err != nil || s.WritesSinceCompact != 0 || s.RecordCount != 1 || s.LastCompactedAt.IsZero() {
		t.Fatalf("reopened compacted state %+v: %v", s, err)
	}
}

func TestSQLiteCompactionStateTracksWritesAndReset(t *testing.T) {
	b, err := OpenSQLiteBackend(filepath.Join(t.TempDir(), "memory.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	mustWriteRecord(t, b, MemoryRecord{ID: "state-1", Type: MemoryRecordTypeFact, Scope: MemoryRecordScopeProject, Text: "state tracking"})
	state, err := b.MemoryCompactionState(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if state.WritesSinceCompact == 0 || state.RecordCount != 1 {
		t.Fatalf("expected write count and record count, got %+v", state)
	}
	if _, err := b.CompactMemoryRecords(context.Background(), CompactionConfig{Reason: "test"}); err != nil {
		t.Fatal(err)
	}
	state, err = b.MemoryCompactionState(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if state.WritesSinceCompact != 0 || state.LastCompactedAt.IsZero() {
		t.Fatalf("expected compact reset, got %+v", state)
	}
}
