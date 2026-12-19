package main

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"metiq/internal/agent"
	"metiq/internal/gateway/methods"
	"metiq/internal/store/state"
)

func TestUsageLedgerDeduplicatesTerminalWrite(t *testing.T) {
	ctx := context.Background()
	backing := &usageWriteCounter{NostrStateStore: newTestStore()}
	repo := state.NewTranscriptRepository(backing, "usage-test")
	docs := state.NewDocsRepository(backing, "usage-test")
	if _, err := docs.PutSession(ctx, "s1", state.SessionDoc{Version: 1, SessionID: "s1"}); err != nil {
		t.Fatal(err)
	}
	ctrl, _, jobs, _ := newTestAgentRunController(t)
	ctrl.transcriptRepo = repo
	zero, cost, input := int64(0), int64(125), int64(20)
	failed := runtimeFunc(func(_ context.Context, turn agent.Turn) (agent.TurnResult, error) {
		turn.RuntimeEventSink(agent.RuntimeEvent{Type: agent.RuntimeEventUsage, Usage: agent.TurnUsage{InputTokens: 1000}})
		turn.RuntimeEventSink(agent.RuntimeEvent{Type: agent.RuntimeEventUsage, Usage: agent.TurnUsage{InputTokens: 2000}})
		return agent.TurnResult{}, &agent.TurnExecutionError{Cause: errors.New("429 rate limit"), Partial: agent.TurnResult{Usage: agent.TurnUsage{CacheReadTokens: 3}}}
	})
	good := runtimeFunc(func(_ context.Context, _ agent.Turn) (agent.TurnResult, error) {
		return agent.TurnResult{Text: "ok", Accounting: &state.UsageAttempt{Model: "actual-model", ProfileID: "profile", PricingRevision: "r1", Currency: "USD", CostMicros: &cost, InputTokens: &input, OutputTokens: &zero}}, nil
	})
	req := methods.AgentRequest{SessionID: "s1", Message: "hello", TimeoutMS: 1000}
	_ = jobs.Begin("run", req.SessionID)
	ctrl.executeAgentRunWithFallbacks(ctx, "run", req, failed, []agent.Runtime{good}, nil, nil, jobs)
	if got := backing.writes.Load(); got != 1 {
		t.Fatalf("terminal writes = %d", got)
	}
	first, err := repo.ListTerminalUsage(ctx, "s1")
	if err != nil || len(first) != 1 || len(first[0].Attempts) != 2 {
		t.Fatalf("terminal rows = %#v: %v", first, err)
	}
	duplicate := first[0]
	duplicate.Attempts = duplicate.Attempts[1:]
	// Concurrent replay, followed by a replay through a fresh repository, must
	// leave the original terminal record intact without another durable write.
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			if err := repo.RecordTerminalUsage(ctx, duplicate); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	repo = state.NewTranscriptRepository(backing, "usage-test")
	if err := repo.RecordTerminalUsage(ctx, duplicate); err != nil {
		t.Fatal(err)
	}
	if got := backing.writes.Load(); got != 1 {
		t.Fatalf("terminal writes after replay = %d", got)
	}
	// A historical projection of the same turn is enriched, not double billed.
	persistAndIngestTurnHistory(ctx, repo, nil, "s1", "run", []agent.ConversationMessage{{ID: "legacy-entry", Role: "assistant", Content: "ok"}}, &agent.TurnResultMetadata{Usage: agent.TurnUsage{InputTokens: 20}})
	h := newControlRPCHandler(controlRPCDeps{docsRepo: docs, transcriptRepo: repo})
	summary := callSessionUsageRPCForTest(t, h, methods.MethodSessionsUsage, map[string]any{"key": "s1"})
	if totals := summary["totals"].(usageTotals); totals.Turns != 1 || totals.TotalTokens != 23 {
		t.Fatalf("totals = %+v", totals)
	}
	logs := callSessionUsageRPCForTest(t, h, methods.MethodSessionsUsageLogs, map[string]any{"key": "s1"})["logs"].([]durableTurnUsage)
	if len(logs) != 1 || logs[0].EntryID != "legacy-entry" || logs[0].TurnID != "run" || len(logs[0].Attempts) != 2 {
		t.Fatalf("logs = %#v", logs)
	}
	a, b := logs[0].Attempts[0], logs[0].Attempts[1]
	if a.Ordinal != 0 || !a.Failed || a.CostMicros != nil || a.InputTokens != nil || a.CacheReadTokens == nil || *a.CacheReadTokens != 3 {
		t.Fatalf("failed attempt = %#v", a)
	}
	if b.Ordinal != 1 || b.Failed || b.Model != "actual-model" || b.ProfileID != "profile" || b.PricingRevision != "r1" || b.Currency != "USD" || b.CostMicros == nil || *b.CostMicros != cost || b.OutputTokens == nil || *b.OutputTokens != 0 {
		t.Fatalf("final attempt = %#v", b)
	}
}

type usageWriteCounter struct {
	state.NostrStateStore
	writes atomic.Int64
}

func (s *usageWriteCounter) PutReplaceable(ctx context.Context, addr state.Address, content string, tags [][]string) (state.Event, error) {
	if strings.HasPrefix(addr.DTag, "metiq:txusage:") {
		s.writes.Add(1)
	}
	return s.NostrStateStore.PutReplaceable(ctx, addr, content, tags)
}
