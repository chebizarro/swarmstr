package main

import (
	"context"
	"sync"
	"testing"
	"time"

	suspendpkg "metiq/internal/gateway/suspend"
	"metiq/internal/memory"
)

type maintenanceTestStore struct {
	memoryStoreStub
	mu      sync.Mutex
	state   memory.MemoryCompactionState
	wake    memory.MaintenanceWakeup
	started chan memory.CompactionConfig
	release chan struct{}
}

func (s *maintenanceTestStore) MaintenanceWakeups() <-chan struct{} { return s.wake.Events() }
func (s *maintenanceTestStore) MemoryCompactionState(context.Context) (memory.MemoryCompactionState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state, nil
}
func (s *maintenanceTestStore) write() {
	s.mu.Lock()
	s.state.WritesSinceCompact++
	s.state.LastWriteAt = s.state.Now
	s.mu.Unlock()
	s.wake.Notify()
}
func (s *maintenanceTestStore) CompactMemoryRecords(ctx context.Context, cfg memory.CompactionConfig) (memory.CompactionResult, error) {
	s.mu.Lock()
	covered := s.state.WritesSinceCompact
	s.mu.Unlock()
	select {
	case s.started <- cfg:
	case <-ctx.Done():
		return memory.CompactionResult{}, ctx.Err()
	}
	select {
	case <-s.release:
	case <-ctx.Done():
		return memory.CompactionResult{}, ctx.Err()
	}
	s.mu.Lock()
	s.state.WritesSinceCompact -= covered
	s.state.LastCompactedAt = cfg.Now
	s.mu.Unlock()
	return memory.CompactionResult{}, nil
}

func startMaintenanceTest(t *testing.T, store *maintenanceTestStore, changes <-chan struct{}, acceptWork func() bool, beginWork func() (*suspendpkg.Lease, error), policy memory.MemoryCompactionPolicy) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	done := make(chan struct{})
	go func() {
		defer close(done)
		runMemoryMaintenance(ctx, store, changes, acceptWork, beginWork, func() memory.MemoryCompactionPolicy { return policy }, nil)
	}()
	t.Cleanup(func() { cancel(); <-done })
	return ctx
}

func waitMaintenance(t *testing.T, ctx context.Context, s *maintenanceTestStore) memory.CompactionConfig {
	t.Helper()
	select {
	case cfg := <-s.started:
		return cfg
	case <-ctx.Done():
		t.Fatal("expected compaction from wakeup")
		return memory.CompactionConfig{}
	}
}

func TestMemoryWakeupDuringCompaction(t *testing.T) {
	now := time.Date(2026, 12, 18, 1, 0, 0, 0, time.Local)
	s := &maintenanceTestStore{started: make(chan memory.CompactionConfig), release: make(chan struct{}, 1), state: memory.MemoryCompactionState{Now: now}}
	policy := memory.DefaultMemoryCompactionPolicy()
	policy.Now = func() time.Time { return now }
	policy.WriteThreshold = 1
	ctx := startMaintenanceTest(t, s, nil, nil, nil, policy)
	s.write()
	if cfg := waitMaintenance(t, ctx, s); cfg.Reason != "write_threshold" {
		t.Fatalf("first compaction reason: %s", cfg.Reason)
	}
	s.write()
	s.release <- struct{}{}
	if cfg := waitMaintenance(t, ctx, s); cfg.Reason != "write_threshold" {
		t.Fatalf("second compaction reason: %s", cfg.Reason)
	}
	s.release <- struct{}{}
}

func TestMemoryMaintenanceLeaseDrainsBeforeSuspension(t *testing.T) {
	now := time.Date(2026, 12, 18, 1, 0, 0, 0, time.Local)
	s := &maintenanceTestStore{started: make(chan memory.CompactionConfig), release: make(chan struct{}, 1), state: memory.MemoryCompactionState{Now: now}}
	policy := memory.DefaultMemoryCompactionPolicy()
	policy.WriteThreshold = 1
	gate := suspendpkg.NewCoordinator()
	ctx := startMaintenanceTest(t, s, nil, gate.AcceptingWork, gate.BeginWork, policy)
	s.write()
	waitMaintenance(t, ctx, s)
	if gate.ActiveWork() != 1 {
		t.Fatal("maintenance did not acquire a work lease")
	}
	record, err := gate.Prepare("drain memory compaction")
	if err != nil || record.State != suspendpkg.StatePreparing || gate.AcceptingWork() {
		t.Fatalf("work was not included in drain: %+v, %v", record, err)
	}
	s.release <- struct{}{}
}

func TestMemoryResumeSchedulesMissedDaily(t *testing.T) {
	now := time.Date(2026, 12, 18, 1, 0, 0, 0, time.Local)
	s := &maintenanceTestStore{started: make(chan memory.CompactionConfig), release: make(chan struct{}, 1), state: memory.MemoryCompactionState{
		Now: now, RecordCount: 1, LastCompactedAt: now.AddDate(0, 0, -2),
		LastWriteAt: now.AddDate(0, 0, -1), WritesSinceCompact: 1,
	}}
	gate := suspendpkg.NewCoordinator()
	suspended, err := gate.Prepare("test")
	if err != nil {
		t.Fatal(err)
	}
	var changes memory.MaintenanceWakeup
	gate.SetOnResume(changes.Notify)
	checked := make(chan struct{})
	var once sync.Once
	policy := memory.DefaultMemoryCompactionPolicy()
	policy.Now = func() time.Time { return now }
	ctx := startMaintenanceTest(t, s, changes.Events(), func() bool {
		accept := gate.AcceptingWork()
		once.Do(func() { close(checked) })
		return accept
	}, gate.BeginWork, policy)
	select {
	case <-checked:
	case <-ctx.Done():
		t.Fatal("worker did not check suspend gate")
	}
	if _, err := gate.Resume(suspended.SuspensionID); err != nil {
		t.Fatal(err)
	}
	if cfg := waitMaintenance(t, ctx, s); cfg.Reason != "daily_3am" {
		t.Fatalf("resume did not run missed daily work: %s", cfg.Reason)
	}
	s.release <- struct{}{}
}
