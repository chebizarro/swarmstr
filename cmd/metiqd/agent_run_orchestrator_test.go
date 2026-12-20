package main

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"metiq/internal/agent"
	"metiq/internal/gateway/methods"
	gatewayws "metiq/internal/gateway/ws"
	"metiq/internal/store/state"
)

func newTestAgentRunController(t *testing.T) (agentRunController, *state.SessionStore, *agentJobRegistry, *SubagentRegistry) {
	t.Helper()
	sessionStore, err := state.NewSessionStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatalf("new session store: %v", err)
	}
	jobs := newAgentJobRegistry()
	subagents := newSubagentRegistry()
	ctrl := agentRunController{
		sessionStore:   sessionStore,
		defaultRuntime: runtimeFunc(func(context.Context, agent.Turn) (agent.TurnResult, error) { return agent.TurnResult{Text: "ok"}, nil }),
		jobs:           jobs,
		subagents:      subagents,
		emitEvent:      func(string, any) {},
	}
	return ctrl, sessionStore, jobs, subagents
}

func TestAgentRunControllerExecuteAgentRunWithFallbacks_ClearsDraftAndPersistsFallbackState(t *testing.T) {
	ctrl, ss, jobs, _ := newTestAgentRunController(t)
	runID := "run-fallback"
	req := methods.AgentRequest{SessionID: "session-fallback", Message: "hello", TimeoutMS: 1000}
	_ = jobs.Begin(runID, req.SessionID)

	var events []any
	ctrl.emitEvent = func(event string, payload any) {
		if event == gatewayws.EventChat {
			events = append(events, payload)
		}
	}
	primary := runtimeFunc(func(_ context.Context, turn agent.Turn) (agent.TurnResult, error) {
		turn.RuntimeEventSink(agent.RuntimeEvent{Type: agent.RuntimeEventAssistantDelta, Delta: "discarded"})
		turn.RuntimeEventSink(agent.RuntimeEvent{Type: agent.RuntimeEventStreamError, Error: "429 rate limit"})
		return agent.TurnResult{}, fmt.Errorf("429 rate limit")
	})
	fallback := runtimeFunc(func(_ context.Context, turn agent.Turn) (agent.TurnResult, error) {
		if len(events) != 4 {
			t.Fatalf("expected status, draft, retry, and clear before fallback starts: %#v", events)
		}
		if status, ok := events[2].(gatewayws.ChatStatusEvent); !ok || status.Retry == nil || status.Retry.Attempt != 2 || status.Retry.MaxAttempts != 2 || status.Retry.Reason != "rate_limit" || status.Retry.RetryAt <= 0 {
			t.Fatalf("retry=%#v", events[2])
		}
		if clear, ok := events[3].(gatewayws.ChatDeltaEvent); !ok || !clear.Replace || clear.DeltaText != "" || clear.Seq != 3 {
			t.Fatalf("clear=%#v", events[3])
		}
		turn.RuntimeEventSink(agent.RuntimeEvent{Type: agent.RuntimeEventStreamStart})
		turn.RuntimeEventSink(agent.RuntimeEvent{Type: agent.RuntimeEventAssistantDelta, Delta: "ok"})
		turn.RuntimeEventSink(agent.RuntimeEvent{Type: agent.RuntimeEventStreamEnd})
		return agent.TurnResult{Text: "ok"}, nil
	})

	ctrl.executeAgentRunWithFallbacks(context.Background(), runID, req, primary, []agent.Runtime{fallback}, []string{"claude-sonnet", "claude-haiku"}, nil, jobs)
	if len(events) != 6 {
		t.Fatalf("expected one terminal after the fallback draft: %#v", events)
	}
	if final, ok := events[5].(gatewayws.ChatFinalEvent); !ok || final.RunID != runID || final.Seq != 5 {
		t.Fatalf("terminal=%#v", events[5])
	}

	se, ok := ss.Get(req.SessionID)
	if !ok {
		t.Fatal("session not found")
	}
	if se.FallbackFrom != "claude-sonnet" || se.FallbackTo != "claude-haiku" {
		t.Fatalf("fallback fields not persisted: %+v", se)
	}
	if strings.TrimSpace(se.FallbackReason) == "" {
		t.Fatalf("fallback reason should be captured: %+v", se)
	}
	snap, ok := jobs.Get(runID)
	if !ok {
		t.Fatal("job snapshot missing")
	}
	if !snap.FallbackUsed || snap.FallbackTo != "claude-haiku" {
		t.Fatalf("job fallback snapshot mismatch: %+v", snap)
	}
}

func TestManagedRunChatFinishesWithGuardedResult(t *testing.T) {
	ctrl, _, jobs, _ := newTestAgentRunController(t)
	const draft = "I'll remind you about the meeting."
	const runID = "run-guard"
	req := methods.AgentRequest{SessionID: "session-guard", Message: "hello", TimeoutMS: 1000}
	jobs.Begin(runID, req.SessionID)
	var events []any
	ctrl.emitEvent = func(event string, payload any) {
		if event == gatewayws.EventChat {
			events = append(events, payload)
		}
	}
	primary := runtimeFunc(func(_ context.Context, turn agent.Turn) (agent.TurnResult, error) {
		turn.RuntimeEventSink(agent.RuntimeEvent{Type: agent.RuntimeEventAssistantDelta, Delta: draft})
		turn.RuntimeEventSink(agent.RuntimeEvent{Type: agent.RuntimeEventStreamEnd})
		if len(events) != 2 {
			t.Fatalf("provider stream ended the chat run: %#v", events)
		}
		return agent.TurnResult{Text: draft}, nil
	})
	ctrl.executeAgentRunWithFallbacks(context.Background(), runID, req, primary, nil, nil, nil, jobs)

	want, modified := agent.ApplyCommitmentGuard(draft, agent.BuildCommitmentStateFromTraces(nil))
	if !modified || len(events) != 4 {
		t.Fatalf("guard modified=%t, events=%#v", modified, events)
	}
	correction, ok := events[2].(gatewayws.ChatDeltaEvent)
	if !ok || correction.RunID != runID || correction.Seq != 2 || !correction.Replace || correction.DeltaText != want {
		t.Fatalf("correction=%#v", events[2])
	}
	final, ok := events[3].(gatewayws.ChatFinalEvent)
	if !ok || final.RunID != runID || final.Seq != 3 {
		t.Fatalf("terminal=%#v", events[3])
	}
	if got := final.Message.(map[string]any)["content"].([]map[string]any)[0]["text"]; got != want {
		t.Fatalf("terminal text=%q, want %q", got, want)
	}
}

func TestManagedRunDoesNotReplayAfterToolStart(t *testing.T) {
	ctrl, _, jobs, _ := newTestAgentRunController(t)
	const runID = "run-tool-error"
	req := methods.AgentRequest{SessionID: "session-tool-error", Message: "hello", TimeoutMS: 1000}
	jobs.Begin(runID, req.SessionID)
	var events []any
	ctrl.emitEvent = func(event string, payload any) {
		if event == gatewayws.EventChat {
			events = append(events, payload)
		}
	}
	primary := runtimeFunc(func(_ context.Context, turn agent.Turn) (agent.TurnResult, error) {
		turn.ToolEventSink(agent.ToolLifecycleEvent{Type: agent.ToolLifecycleEventStart, ToolName: "send_message"})
		return agent.TurnResult{}, fmt.Errorf("429 rate limit")
	})
	fallback := runtimeFunc(func(context.Context, agent.Turn) (agent.TurnResult, error) {
		t.Fatal("replayed the turn after a tool may have run")
		return agent.TurnResult{}, nil
	})
	ctrl.executeAgentRunWithFallbacks(context.Background(), runID, req, primary, []agent.Runtime{fallback}, nil, nil, jobs)

	if len(events) != 2 {
		t.Fatalf("want status and one terminal, got %#v", events)
	}
	terminal, ok := events[1].(gatewayws.ChatErrorEvent)
	if !ok || terminal.RunID != runID || terminal.Seq != 1 || terminal.ErrorKind != gatewayws.ChatErrorRateLimit {
		t.Fatalf("terminal=%#v", events[1])
	}
}

func TestAgentRunControllerExecuteAgentRunWithFallbacks_ClearsFallbackStateOnPrimarySuccess(t *testing.T) {
	ctrl, ss, jobs, _ := newTestAgentRunController(t)
	req := methods.AgentRequest{SessionID: "session-primary", Message: "hello", TimeoutMS: 1000}
	seed := ss.GetOrNew(req.SessionID)
	seed.FallbackFrom = "x"
	seed.FallbackTo = "y"
	seed.FallbackReason = "z"
	seed.FallbackAt = 123
	if err := ss.Put(req.SessionID, seed); err != nil {
		t.Fatalf("seed session: %v", err)
	}

	runID := "run-primary"
	_ = jobs.Begin(runID, req.SessionID)
	primary := runtimeFunc(func(context.Context, agent.Turn) (agent.TurnResult, error) {
		return agent.TurnResult{Text: "ok"}, nil
	})

	ctrl.executeAgentRunWithFallbacks(context.Background(), runID, req, primary, nil, []string{"claude-sonnet"}, nil, jobs)

	se, ok := ss.Get(req.SessionID)
	if !ok {
		t.Fatal("session not found")
	}
	if se.FallbackFrom != "" || se.FallbackTo != "" || se.FallbackReason != "" || se.FallbackAt != 0 {
		t.Fatalf("fallback fields should be cleared: %+v", se)
	}
}

func TestAgentRunControllerLaunchManagedRun_CancelsWithDaemonContext(t *testing.T) {
	ctrl, _, jobs, _ := newTestAgentRunController(t)
	daemonCtx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	var mu sync.Mutex
	ctrl.daemonCtx = daemonCtx
	ctrl.runWG = &wg
	ctrl.runMu = &mu

	entered := make(chan struct{})
	primary := runtimeFunc(func(ctx context.Context, turn agent.Turn) (agent.TurnResult, error) {
		close(entered)
		<-ctx.Done()
		return agent.TurnResult{}, ctx.Err()
	})
	req := methods.AgentRequest{SessionID: "session-cancel", Message: "hello", TimeoutMS: 60_000}
	runID := "run-cancel"
	_ = jobs.Begin(runID, req.SessionID)

	if err := ctrl.launchManagedRun(runID, req, primary, nil, nil, nil, jobs, nil); err != nil {
		t.Fatalf("launchManagedRun: %v", err)
	}
	<-entered
	cancel()

	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("managed run did not stop after daemon context cancellation")
	}
	snap, ok := jobs.Get(runID)
	if !ok {
		t.Fatal("job snapshot missing")
	}
	if snap.Status != "error" || !strings.Contains(strings.ToLower(snap.Err), "canceled") {
		t.Fatalf("expected cancellation error snapshot, got %+v", snap)
	}
}

func TestAgentRunControllerLaunchManagedRun_FinishesCanceledBeforeLaunch(t *testing.T) {
	ctrl, _, jobs, _ := newTestAgentRunController(t)
	daemonCtx, cancel := context.WithCancel(context.Background())
	cancel()
	var wg sync.WaitGroup
	var mu sync.Mutex
	ctrl.daemonCtx = daemonCtx
	ctrl.runWG = &wg
	ctrl.runMu = &mu

	called := false
	primary := runtimeFunc(func(context.Context, agent.Turn) (agent.TurnResult, error) {
		called = true
		return agent.TurnResult{Text: "unexpected"}, nil
	})
	req := methods.AgentRequest{SessionID: "session-canceled-before-launch", Message: "hello", TimeoutMS: 60_000}
	runID := "run-canceled-before-launch"
	_ = jobs.Begin(runID, req.SessionID)

	if err := ctrl.launchManagedRun(runID, req, primary, nil, nil, nil, jobs, nil); err == nil || !strings.Contains(strings.ToLower(err.Error()), "canceled") {
		t.Fatalf("expected launch cancellation error, got %v", err)
	}
	wg.Wait()
	if called {
		t.Fatal("runtime should not be called when daemon context is canceled before launch")
	}
	snap, ok := jobs.Get(runID)
	if !ok {
		t.Fatal("job snapshot missing")
	}
	if snap.Status != "error" || !strings.Contains(strings.ToLower(snap.Err), "canceled") {
		t.Fatalf("expected pre-launch cancellation error snapshot, got %+v", snap)
	}
}

func TestAgentRunControllerLaunchManagedRun_RejectsAfterRunGroupClosed(t *testing.T) {
	ctrl, _, jobs, subagents := newTestAgentRunController(t)
	daemonCtx := context.Background()
	var wg sync.WaitGroup
	var mu sync.Mutex
	closed := true
	ctrl.daemonCtx = daemonCtx
	ctrl.runWG = &wg
	ctrl.runMu = &mu
	ctrl.runClosed = &closed

	called := false
	primary := runtimeFunc(func(context.Context, agent.Turn) (agent.TurnResult, error) {
		called = true
		return agent.TurnResult{Text: "unexpected"}, nil
	})
	req := methods.AgentRequest{SessionID: "session-closed", Message: "hello", TimeoutMS: 60_000}
	runID := "run-closed"
	subagents.records[runID] = &SubagentRecord{RunID: runID, SessionID: req.SessionID, Status: "running"}
	_ = jobs.Begin(runID, req.SessionID)

	err := ctrl.launchManagedRun(runID, req, primary, nil, nil, nil, jobs, func(final agentJobSnapshot, found bool) {
		if found {
			subagents.Finish(runID, final.Result, final.Err)
		}
	})
	if err == nil || !strings.Contains(strings.ToLower(err.Error()), "canceled") {
		t.Fatalf("expected closed launch cancellation error, got %v", err)
	}
	wg.Wait()
	if called {
		t.Fatal("runtime should not be called after run group is closed")
	}
	rec := subagents.Get(runID)
	if rec == nil || rec.Status != "error" || !strings.Contains(strings.ToLower(rec.Error), "canceled") {
		t.Fatalf("expected subagent cancellation record, got %+v", rec)
	}
}

func TestAgentRunControllerApplySessionsSpawn_InheritsParentTaskLinkage(t *testing.T) {
	ctrl, sessionStore, jobs, _ := newTestAgentRunController(t)
	if err := sessionStore.Put("parent-session", state.SessionEntry{
		SessionID:    "parent-session",
		AgentID:      "planner",
		ActiveTaskID: "task-parent",
		ActiveRunID:  "run-parent",
		CreatedAt:    time.Now().UTC(),
		UpdatedAt:    time.Now().UTC(),
	}); err != nil {
		t.Fatalf("seed parent session: %v", err)
	}

	resp, err := ctrl.applySessionsSpawn(context.Background(), methods.SessionsSpawnRequest{
		ParentSessionID: "parent-session",
		AgentID:         "worker",
		Message:         "do the child task",
		TimeoutMS:       500,
	}, state.ConfigDoc{}, nil, nil)
	if err != nil {
		t.Fatalf("applySessionsSpawn: %v", err)
	}
	if runID, _ := resp["run_id"].(string); runID != "" {
		jobs.Wait(context.Background(), runID, 5*time.Second)
	}
	sessionID, _ := resp["session_id"].(string)
	if strings.TrimSpace(sessionID) == "" {
		t.Fatalf("expected spawned session id, got %#v", resp)
	}
	entry, ok := sessionStore.Get(sessionID)
	if !ok {
		t.Fatalf("expected spawned session entry for %s", sessionID)
	}
	if entry.ParentTaskID != "task-parent" || entry.ParentRunID != "run-parent" {
		t.Fatalf("spawned session linkage = %+v", entry)
	}
	if entry.SpawnedBy != "sessions.spawn" {
		t.Fatalf("spawned session spawned_by = %q, want sessions.spawn", entry.SpawnedBy)
	}
}

func TestAgentRunControllerApplySessionsSpawn_EnforcesLiveSubagentCountCap(t *testing.T) {
	ctrl, _, _, subagents := newTestAgentRunController(t)
	now := time.Now().UnixMilli()
	subagents.records["live-run"] = &SubagentRecord{RunID: "live-run", SessionID: "live-session", Status: "running", StartedAt: now, UpdatedAt: now}

	_, err := ctrl.applySessionsSpawn(context.Background(), methods.SessionsSpawnRequest{
		Message:   "spawn over cap",
		TimeoutMS: 500,
	}, state.ConfigDoc{Extra: map[string]any{"multitasking": map[string]any{"max_live_subagents": float64(1)}}}, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "live count limit 1 exceeded") {
		t.Fatalf("expected live count cap error, got %v", err)
	}
}

func TestAgentRunControllerApplySessionsSpawn_CleansStaleSubagentLinks(t *testing.T) {
	ctrl, _, jobs, subagents := newTestAgentRunController(t)
	now := time.Now()
	subagents.records["stale-parent-run"] = &SubagentRecord{
		RunID:     "stale-parent-run",
		SessionID: "stale-parent-session",
		Depth:     maxSubagentDepth,
		Status:    "running",
		StartedAt: now.Add(-3 * time.Hour).UnixMilli(),
		UpdatedAt: now.Add(-3 * time.Hour).UnixMilli(),
	}

	resp, err := ctrl.applySessionsSpawn(context.Background(), methods.SessionsSpawnRequest{
		ParentSessionID: "stale-parent-session",
		AgentID:         "worker",
		Message:         "spawn after stale parent",
		TimeoutMS:       500,
	}, state.ConfigDoc{}, nil, nil)
	if err != nil {
		t.Fatalf("applySessionsSpawn should ignore cleaned stale parent depth: %v", err)
	}
	if gotDepth, _ := resp["depth"].(int); gotDepth != 1 {
		t.Fatalf("spawn depth = %d, want 1 after stale parent cleanup; resp=%#v", gotDepth, resp)
	}
	if rec := subagents.Get("stale-parent-run"); rec != nil {
		t.Fatalf("stale parent run should be cleaned before spawn: %+v", rec)
	}
	if runID, _ := resp["run_id"].(string); runID != "" {
		jobs.Wait(context.Background(), runID, 5*time.Second)
	}
}

func TestSubagentRegistryCleanupStale_PreservesLiveDescendantAncestry(t *testing.T) {
	subagents := newSubagentRegistry()
	now := time.Now()
	old := now.Add(-3 * time.Hour).UnixMilli()
	recent := now.Add(-10 * time.Minute).UnixMilli()
	subagents.records["stale-parent"] = &SubagentRecord{RunID: "stale-parent", SessionID: "parent-session", Status: "running", StartedAt: old, UpdatedAt: old}
	subagents.records["stale-child"] = &SubagentRecord{RunID: "stale-child", SessionID: "child-session", ParentSessionID: "parent-session", Status: "running", StartedAt: old, UpdatedAt: old}
	subagents.records["live-grandchild"] = &SubagentRecord{RunID: "live-grandchild", SessionID: "grandchild-session", ParentSessionID: "child-session", Status: "running", StartedAt: old, UpdatedAt: recent}
	subagents.records["stale-sibling"] = &SubagentRecord{RunID: "stale-sibling", SessionID: "sibling-session", Status: "running", StartedAt: old, UpdatedAt: old}

	removed := subagents.CleanupStale(now)
	if removed != 1 {
		t.Fatalf("CleanupStale removed %d records, want 1", removed)
	}
	for _, runID := range []string{"stale-parent", "stale-child", "live-grandchild"} {
		if rec := subagents.Get(runID); rec == nil {
			t.Fatalf("%s should be retained to preserve live descendant ancestry", runID)
		}
	}
	if rec := subagents.Get("stale-sibling"); rec != nil {
		t.Fatalf("stale sibling without live descendants should be removed: %+v", rec)
	}
}

func TestAgentRunControllerApplySessionsSpawn_UsesCapturedDependencies(t *testing.T) {
	ctrl, sessionStore, jobs, subagents := newTestAgentRunController(t)
	blocked := make(chan struct{})
	ctrl.defaultRuntime = runtimeFunc(func(context.Context, agent.Turn) (agent.TurnResult, error) {
		<-blocked
		return agent.TurnResult{Text: "ok"}, nil
	})
	if err := sessionStore.Put("parent-session", state.SessionEntry{
		SessionID: "parent-session",
		CreatedAt: time.Now().UTC(),
		UpdatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("seed parent session: %v", err)
	}

	prevJobs := controlAgentJobs
	prevSubagents := controlSubagents
	prevSessionStore := controlSessionStore
	defer func() {
		controlAgentJobs = prevJobs
		controlSubagents = prevSubagents
		controlSessionStore = prevSessionStore
	}()

	altJobs := newAgentJobRegistry()
	altSubagents := newSubagentRegistry()
	altStore, err := state.NewSessionStore(filepath.Join(t.TempDir(), "alt-sessions.json"))
	if err != nil {
		t.Fatalf("new alt session store: %v", err)
	}

	resp, err := ctrl.applySessionsSpawn(context.Background(), methods.SessionsSpawnRequest{
		ParentSessionID: "parent-session",
		AgentID:         "worker",
		Message:         "do the child task",
		TimeoutMS:       500,
	}, state.ConfigDoc{}, nil, nil)
	if err != nil {
		t.Fatalf("applySessionsSpawn: %v", err)
	}

	controlAgentJobs = altJobs
	controlSubagents = altSubagents
	controlSessionStore = altStore
	close(blocked)

	runID, _ := resp["run_id"].(string)
	if strings.TrimSpace(runID) == "" {
		t.Fatalf("expected run id, got %#v", resp)
	}
	if _, ok := jobs.Wait(context.Background(), runID, 5*time.Second); !ok {
		t.Fatalf("spawned job did not finish in original registry")
	}
	if _, ok := altJobs.Get(runID); ok {
		t.Fatalf("job should not be tracked in alternate registry")
	}
	rec := subagents.Get(runID)
	if rec == nil {
		t.Fatalf("expected subagent record in original registry")
	}
	if rec.Status != "done" || rec.Result != "ok" {
		t.Fatalf("unexpected original subagent record: %+v", rec)
	}
	if altSubagents.Get(runID) != nil {
		t.Fatalf("subagent record should not be tracked in alternate registry")
	}
}

func TestManagedOperatorChatHistoryAndAbort(t *testing.T) {
	for _, abort := range []bool{false, true} {
		t.Run(fmt.Sprintf("abort=%t", abort), func(t *testing.T) {
			ctrl, _, jobs, _ := newTestAgentRunController(t)
			ctrl.operatorChat = true
			ctrl.transcriptRepo = state.NewTranscriptRepository(newTestStore(), "terminal-chat")
			ctrl.steering.runs = newChatAbortRegistry()

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			ctrl.daemonCtx = ctx
			started, finish := make(chan struct{}), make(chan struct{})
			primary := runtimeFunc(func(ctx context.Context, _ agent.Turn) (agent.TurnResult, error) {
				close(started)
				select {
				case <-finish:
					return agent.TurnResult{Text: "durable reply"}, nil
				case <-ctx.Done():
					return agent.TurnResult{}, ctx.Err()
				}
			})
			const run, session = "run-chat", "session-chat"
			jobs.Begin(run, session)
			req := methods.AgentRequest{SessionID: session, Message: "hello"}
			done := make(chan agentJobSnapshot, 1)
			if err := ctrl.launchManagedRun(run, req, primary, nil, nil, nil, jobs, func(job agentJobSnapshot, _ bool) { done <- job }); err != nil {
				t.Fatal(err)
			}
			select {
			case <-started:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			if live := ctrl.steering.runs.projectedChatRun(session); live == nil || live.RunID != run {
				t.Fatalf("run cannot be attached: %+v", live)
			}
			if err := ctrl.launchManagedRun("other", req, primary, nil, nil, nil, jobs, nil); err == nil {
				t.Fatal("second operator run admitted to the same session")
			}
			if abort {
				if !ctrl.steering.runs.Abort(session) {
					t.Fatal("session abort did not reach run")
				}
			} else {
				close(finish)
			}
			select {
			case job := <-done:
				if (job.Err != "") != abort {
					t.Fatalf("unexpected run result: %+v", job)
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			entries, err := ctrl.transcriptRepo.ListSessionAll(ctx, session)
			if err != nil || len(entries) != map[bool]int{false: 2, true: 1}[abort] {
				t.Fatalf("history after terminal: %+v; %v", entries, err)
			}
			for _, entry := range entries {
				if entry.Meta["run_id"] != run {
					t.Fatalf("entry lacks run fence: %+v", entry)
				}
			}
		})
	}
}
