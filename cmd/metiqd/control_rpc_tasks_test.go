package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	nostr "fiatjaf.com/nostr"
	"fiatjaf.com/nostr/keyer"

	"metiq/internal/agent"
	"metiq/internal/nostr/events"
	"metiq/internal/planner"
	"metiq/internal/tasks"
	"path/filepath"
	"testing"

	"metiq/internal/gateway/methods"
	nostruntime "metiq/internal/nostr/runtime"
	"metiq/internal/store/state"
)

func TestControlRPCTasksTraceIncludesVerificationAndWorkerTelemetry(t *testing.T) {
	ctx := context.Background()
	docsRepo := state.NewDocsRepository(newTestStore(), "trace-test")
	sessionStore, err := state.NewSessionStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatalf("new session store: %v", err)
	}

	task := state.TaskSpec{
		TaskID:       "task-parent",
		SessionID:    "session-parent",
		Title:        "Parent task",
		Instructions: "coordinate child work",
		Status:       state.TaskStatusInProgress,
		CurrentRunID: "run-parent",
	}
	if _, err := docsRepo.PutTask(ctx, task); err != nil {
		t.Fatalf("put task: %v", err)
	}
	if _, err := docsRepo.PutTaskRun(ctx, state.TaskRun{RunID: "run-parent", TaskID: task.TaskID, SessionID: task.SessionID, Status: state.TaskRunStatusRunning, Attempt: 1, StartedAt: 10}); err != nil {
		t.Fatalf("put task run: %v", err)
	}
	if err := sessionStore.RecordVerificationEvent("verification-session", state.VerificationEventTelemetry{
		Type:      "check_pass",
		TaskID:    task.TaskID,
		RunID:     "run-parent",
		CheckID:   "verify-1",
		CheckType: "evidence",
		Status:    string(state.VerificationStatusPassed),
		CreatedAt: 20,
	}); err != nil {
		t.Fatalf("record verification event: %v", err)
	}
	if err := sessionStore.RecordWorkerEvent("session-parent", state.WorkerEventTelemetry{
		EventID:      "worker-event-1",
		TaskID:       "task-child",
		RunID:        "run-child",
		ParentTaskID: task.TaskID,
		ParentRunID:  "run-parent",
		StepID:       "step-child",
		WorkerID:     "agent-worker",
		State:        "completed",
		Message:      "child complete",
		CreatedAt:    21,
	}); err != nil {
		t.Fatalf("record worker event: %v", err)
	}

	h := newControlRPCHandler(controlRPCDeps{docsRepo: docsRepo, sessionStore: sessionStore})
	params, _ := json.Marshal(methods.TasksTraceRequest{TaskID: task.TaskID, Limit: 20})
	result, handled, err := h.handleTaskRPC(ctx, nostruntime.ControlRPCInbound{FromPubKey: "operator", Params: params}, methods.MethodTasksTrace)
	if err != nil {
		t.Fatalf("tasks.trace: %v", err)
	}
	if !handled {
		t.Fatal("tasks.trace was not handled")
	}
	trace, ok := result.Result.(methods.TasksTraceResponse)
	if !ok {
		t.Fatalf("unexpected result type %T", result.Result)
	}
	var sawVerification, sawDelegation bool
	for _, event := range trace.Events {
		switch event.Kind {
		case methods.TraceKindVerification:
			sawVerification = event.Verification != nil && event.Verification.CheckID == "verify-1"
		case methods.TraceKindDelegation:
			sawDelegation = event.Delegation != nil && event.TaskID == "task-child" && event.Delegation.WorkerID == "agent-worker" && event.Delegation.WorkerState == "completed"
		}
	}
	if !sawVerification || !sawDelegation {
		t.Fatalf("expected verification and delegation events in trace, got %+v", trace.Events)
	}
}

// Uses the production Nostr source and SQLite authority with a loopback relay,
// whose OK and EOSE frames are explicit barriers.
func TestTaskUpdateRevisionAndCycle(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	relay := newLocalNostrRelay(t)
	defer relay.Close()
	signer := newMainTestKeyer(t)
	pk, err := signer.GetPublicKey(ctx)
	if err != nil {
		t.Fatal(err)
	}
	remote, err := state.NewNostrStore(signer, []string{relay.URL()})
	if err != nil {
		t.Fatal(err)
	}
	defer remote.Close()
	legacy := state.NewDocsRepository(remote, pk.Hex())
	seed := func(id, title string) {
		t.Helper()
		raw, err := json.Marshal(state.TaskSpec{TaskID: id, Title: title, Instructions: "do the work", Status: state.TaskStatusReady})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = remote.PutReplaceable(ctx, state.Address{Kind: events.KindAppData, PubKey: pk.Hex(), DTag: "metiq:task:" + id}, string(raw), [][]string{{"t", "task"}}); err != nil {
			t.Fatal(err)
		}
	}
	seed("a", "legacy A")
	seed("b", "legacy B")
	plan := state.PlanSpec{PlanID: "plan", Title: "Test plan", Status: state.PlanStatusDraft, Revision: 1, Steps: []state.PlanStep{{StepID: "s", Title: "Step", TaskID: "a"}}}
	if _, err := legacy.PutPlan(ctx, plan); err != nil {
		t.Fatal(err)
	}

	var notifications atomic.Int64
	path := filepath.Join(t.TempDir(), "tasks.sqlite")
	open := func() (*state.DocsRepository, controlRPCHandler, *tasks.Service) {
		t.Helper()
		docs := state.NewDocsRepository(remote, pk.Hex())
		if err := docs.OpenTaskAuthority(ctx, path, func() { notifications.Add(1) }); err != nil {
			t.Fatal(err)
		}
		svc := tasks.NewService(tasks.NewDocsStore(docs))
		// An unregistered ID must not be considered known even with a default runtime.
		agents := agent.NewAgentRuntimeRegistry(&taskEditTestRuntime{})
		return docs, newControlRPCHandler(controlRPCDeps{docsRepo: docs, taskService: svc, agentRegistry: agents}), svc
	}
	docs, h, svc := open()
	t.Cleanup(func() { _ = docs.CloseTaskAuthority() })
	call := func(method, params string) (any, error) {
		result, handled, err := h.handleTaskRPC(ctx, nostruntime.ControlRPCInbound{FromPubKey: "operator", Params: json.RawMessage(params)}, method)
		if !handled {
			t.Errorf("method not handled: %s", method)
		}
		return result.Result, err
	}
	get := func(id string) state.TaskSpec {
		t.Helper()
		v, err := call(methods.MethodTasksGet, fmt.Sprintf(`{"task_id":%q}`, id))
		if err != nil {
			t.Fatal(err)
		}
		return v.(methods.TasksGetResponse).Task
	}
	if got := get("a"); got.Revision != 1 || got.Title != "legacy A" {
		t.Fatalf("migration: %+v", got)
	}
	if notifications.Load() != 0 {
		t.Fatal("migration emitted a write notification")
	}
	for _, changes := range []string{`{"assigned_agent":"unknown"}`, `{"dependencies":["missing"]}`, `{"status":"completed"}`, `{"title":" "}`} {
		if _, err := call(methods.MethodTasksUpdate, `{"task_id":"a","expected_revision":1,"changes":`+changes+`}`); err == nil {
			t.Fatalf("accepted %s", changes)
		}
	}
	if notifications.Load() != 0 || get("a").Revision != 1 {
		t.Fatal("rejected edits changed state or emitted")
	}
	update := func(id string, rev int, changes string) (any, error) {
		return call(methods.MethodTasksUpdate, fmt.Sprintf(`{"task_id":%q,"expected_revision":%d,"changes":%s}`, id, rev, changes))
	}
	changed, err := update("a", 1, `{"title":"edited A","dependencies":["b"]}`)
	if err != nil || changed.(methods.TasksGetResponse).Task.Revision != 2 {
		t.Fatalf("edit: %v / %v", changed, err)
	}
	if _, err := update("b", 1, `{"dependencies":["a"]}`); err == nil || !strings.Contains(err.Error(), "cycle") {
		t.Fatalf("cycle: %v", err)
	}
	if _, err := update("a", 1, `{"title":"stale"}`); err == nil {
		t.Fatal("stale edit accepted")
	} else {
		var conflict *methods.PreconditionConflictError
		if !errors.As(err, &conflict) || conflict.CurrentVersion != 2 || conflict.ExpectedVersion != 1 {
			t.Fatalf("conflict: %v", err)
		}
	}
	start := make(chan struct{})
	results := make(chan error, 2)
	for _, title := range []string{"first", "second"} {
		go func() { <-start; _, err := update("a", 2, fmt.Sprintf(`{"title":%q}`, title)); results <- err }()
	}
	close(start)
	var commits, conflicts int
	for range 2 {
		err := <-results
		var conflict *methods.PreconditionConflictError
		if err == nil {
			commits++
		} else if errors.As(err, &conflict) && conflict.CurrentVersion == 3 {
			conflicts++
		} else {
			t.Fatalf("concurrent edit: %v", err)
		}
	}
	if commits != 1 || conflicts != 1 || notifications.Load() != 2 {
		t.Fatal("CAS did not commit and invalidate exactly once")
	}
	winner := get("a")
	publishReplacement := func(writer nostr.Keyer, title string, offset time.Duration) {
		t.Helper()
		body, err := json.Marshal(state.TaskSpec{TaskID: "a", Title: title, Instructions: "external edit", Status: state.TaskStatusReady})
		if err != nil {
			t.Fatal(err)
		}
		event := nostr.Event{
			Kind: nostr.Kind(events.KindAppData), Tags: nostr.Tags{{"d", "metiq:task:a"}, {"t", "task"}},
			CreatedAt: nostr.Timestamp(time.Now().Add(offset).Unix()), Content: string(body),
		}
		if err := writer.SignEvent(ctx, &event); err != nil {
			t.Fatal(err)
		}
		pool := nostruntime.NewPoolNIP42(writer)
		defer pool.Close("external task writer done")
		if ok := pool.PublishRelay(ctx, relay.URL(), event); ok.Error != nil {
			t.Fatalf("publish replacement: relay=%s message=%q err=%v", ok.RelayURL, ok.Message, ok.Error)
		}
	}
	publishReplacement(signer, "same-author remote replacement", time.Minute)
	foreignKey := nostr.SecretKey{31: 2}
	publishReplacement(mainTestKeyer{KeySigner: keyer.NewPlainKeySigner([32]byte(foreignKey)), sk: foreignKey}, "foreign-author remote replacement", 2*time.Minute)
	if got, err := legacy.GetTask(ctx, "a"); err != nil || got.Title != "same-author remote replacement" {
		t.Fatalf("relay-backed task read did not see the newer same-author replacement: %+v, %v", got, err)
	}
	if got := get("a"); got.Revision != winner.Revision || got.Title != winner.Title {
		t.Fatalf("relay replacement changed the daemon authority: %+v", got)
	}

	if _, err = call(methods.MethodTasksResume, `{"task_id":"b","decision":"approved"}`); err == nil {
		t.Fatal("approval decision accepted without a pending approval")
	}
	if _, err = call(methods.MethodTasksResume, `{"task_id":"b"}`); err != nil {
		t.Fatal(err)
	}
	running := get("b")
	if running.Revision != 2 || running.CurrentRunID == "" {
		t.Fatalf("resume did not advance revision and reserve run: %+v", running)
	}
	if _, err = update("b", running.Revision, `{"title":"busy"}`); err == nil {
		t.Fatal("edited reserved task")
	}
	if err = svc.CancelTask(ctx, "b", "operator", ""); err != nil {
		t.Fatal(err)
	}
	if got := get("b"); got.Revision != 3 || got.Status != state.TaskStatusCancelled {
		t.Fatalf("cancel: %+v", got)
	}
	if notifications.Load() != 4 {
		t.Fatalf("unexpected task invalidations: %d", notifications.Load())
	}

	controller, err := planner.NewStoredPlanController(nil, docs)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = controller.Approve(planner.ApproveRequest{Plan: plan, Actor: "operator", Now: 20}); err != nil {
		t.Fatal(err)
	}
	if err = docs.CloseTaskAuthority(); err != nil {
		t.Fatal(err)
	}
	// Reopen while the newer relay events are reachable: the cutover marker
	// must prevent another import even without an in-memory task cache.
	docs, h, _ = open()
	if got := get("a"); got.Revision != winner.Revision || got.Title != winner.Title {
		t.Fatalf("reopen imported a relay replacement: %+v", got)
	}
	remote.Close()
	if got := get("b"); got.Revision != 3 || got.Status != state.TaskStatusCancelled {
		t.Fatalf("reopen cancel: %+v", got)
	}
	result, err := call(methods.MethodPlansGet, `{"plan_id":"plan"}`)
	if err != nil {
		t.Fatal(err)
	}
	projection := result.(state.PlanProjection)
	if projection.Plan.Status != state.PlanStatusActive || len(projection.Approvals) != 1 || projection.Approvals[0].Decision != state.PlanApprovalApproved || projection.Approvals[0].Revision != projection.Plan.Revision {
		t.Fatalf("plan approval did not survive restart: %+v", projection)
	}
}

// The edit path only enumerates registered agent IDs.
type taskEditTestRuntime struct{ agent.Runtime }
