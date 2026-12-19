package main

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"metiq/internal/agent"
	subagentstore "metiq/internal/agent/subagent"
	"metiq/internal/gateway/methods"
	"metiq/internal/store/state"
)

func TestSpawnUsesDurableAdmission(t *testing.T) {
	c, sessions, _, _ := newTestAgentRunController(t)
	db, err := openDurableSubagentRegistry(filepath.Join(t.TempDir(), "metiq-parity-agent=w2-subagents.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	c.subagents = db
	if err := sessions.Put("parent", state.SessionEntry{SessionID: "parent", ActiveRunID: "parent-run"}); err != nil {
		t.Fatal(err)
	}
	entered := make(chan *subagentstore.SubagentRunRecord, 1)
	release := make(chan struct{})
	defer close(release)
	c.defaultRuntime = runtimeFunc(func(ctx context.Context, turn agent.Turn) (agent.TurnResult, error) {
		entered <- db.durable.GetLatestByChildSessionKey(turn.SessionID)
		select {
		case <-release:
		case <-ctx.Done():
		}
		return agent.TurnResult{Text: "ok"}, nil
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cfg := state.ConfigDoc{Extra: map[string]any{"subagents": map[string]any{"max_live": 1}}}
	req := methods.SessionsSpawnRequest{ParentSessionID: "parent", Message: "child", TimeoutMS: 5000}
	out, err := c.applySessionsSpawn(ctx, req, cfg, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case rec := <-entered:
		if rec == nil || rec.RunID != out["run_id"] || rec.ParentRunID != "parent-run" || rec.RequesterSessionKey != "parent" || rec.Depth != 1 {
			t.Fatalf("admission at worker entry: %+v", rec)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if _, err := c.applySessionsSpawn(ctx, req, cfg, nil, nil); err == nil {
		t.Fatal("over-budget spawn accepted")
	}
	select {
	case release <- struct{}{}:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if rec, err := db.Wait(ctx, out["run_id"].(string)); err != nil || rec.Status != "done" {
		t.Fatalf("outcome: %+v, %v", rec, err)
	}
	closed := true
	c.runClosed = &closed
	if _, err := c.applySessionsSpawn(ctx, req, cfg, nil, nil); err == nil {
		t.Fatal("closed daemon accepted launch")
	}
	if db.LiveCount() != 0 || db.Count() != 2 {
		t.Fatalf("launch refusal not terminal: live=%d total=%d", db.LiveCount(), db.Count())
	}
}

func TestRestartReconcilesChildWithoutReplay(t *testing.T) {
	path := filepath.Join(t.TempDir(), "metiq-parity-agent=w2-subagents.sqlite")
	db, err := openDurableSubagentRegistry(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := db.Spawn("interrupted", "child", "parent", 1, "must not replay", 1); !ok {
		t.Fatal("admission refused")
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := openDurableSubagentRegistry(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	rec := reopened.durable.Get("interrupted")
	if rec == nil || rec.EndedAt == 0 || rec.Outcome == nil || rec.Outcome.Status != "unknown" || reopened.LiveCount() != 0 || reopened.Count() != 1 {
		t.Fatalf("reconciled record: %+v", rec)
	}
}
