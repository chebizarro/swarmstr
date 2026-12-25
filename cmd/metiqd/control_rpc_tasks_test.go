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
	remote.Close()
	docs, h, _ = open()
	if got := get("a"); got.Revision != 3 {
		t.Fatalf("reopen: %+v", got)
	}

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

// Real subscriptions and accepted OK frames drive this test. The callback
// channel is a processing barrier, not a timer or a relay history query.
func TestTaskLiveRelayReplacement(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	ready := make(chan struct{}, 1)
	relay := newLocalNostrRelayWithTaskStream(t, ready)
	defer relay.Close()
	signer := newMainTestKeyer(t)
	author, err := signer.GetPublicKey(ctx)
	if err != nil {
		t.Fatal(err)
	}
	source, err := state.NewNostrStore(signer, []string{relay.URL()})
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	docs := state.NewDocsRepository(source, author.Hex())
	var invalidations atomic.Int64
	if err := docs.OpenTaskAuthority(ctx, filepath.Join(t.TempDir(), "tasks.sqlite"), func() { invalidations.Add(1) }); err != nil {
		t.Fatal(err)
	}
	defer docs.CloseTaskAuthority()
	svc := tasks.NewService(tasks.NewDocsStore(docs))
	handled := make(chan state.Event, 10)
	done := make(chan struct{})
	go func() {
		defer close(done)
		docs.RunTaskRelay(ctx, func(ctx context.Context, e state.Event) error {
			err := svc.ApplyRelayReplacement(ctx, e)
			select {
			case handled <- e:
			case <-ctx.Done():
			}
			return err
		}, func(err error) { t.Error(err) })
	}()
	defer func() { cancel(); <-done }()
	select {
	case <-ready:
	case <-ctx.Done():
		t.Fatal("live task REQ did not reach EOSE")
	}
	task := state.TaskSpec{TaskID: "echo", Title: "local title", Instructions: "validate replacement", Status: state.TaskStatusReady}
	if _, err := svc.CreateTask(ctx, task, tasks.TaskSourceManual, "", "operator"); err != nil {
		t.Fatal(err)
	}
	next := func() state.Event {
		t.Helper()
		select {
		case e := <-handled:
			return e
		case <-ctx.Done():
			t.Fatal("live relay EVENT was not processed")
			return state.Event{}
		}
	}
	get := func() state.TaskSpec {
		t.Helper()
		doc, _, err := svc.GetTask(ctx, task.TaskID, 20)
		if err != nil {
			t.Fatal(err)
		}
		return doc
	}
	initialEcho := next()
	if got := get(); got.Revision != 1 || got.Title != task.Title || invalidations.Load() != 1 {
		t.Fatalf("own echo advanced or invalidated local state: %+v", got)
	}

	title := "local edit"
	if doc, err := svc.UpdateTask(ctx, task.TaskID, 1, tasks.TaskChanges{Title: &title}, nil); err != nil || doc.Revision != 2 {
		t.Fatalf("local edit: %+v %v", doc, err)
	}
	own := next()
	if got := get(); got.Revision != 2 || got.Title != title || invalidations.Load() != 2 {
		t.Fatalf("edit echo changed local state: %+v", got)
	}

	sign := func(sk nostr.Keyer, title string, created int64) nostr.Event {
		t.Helper()
		doc := task
		doc.Title = title
		doc.Revision = 500 // A remote's revision never controls the local counter.
		raw, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		e := nostr.Event{Kind: nostr.Kind(events.KindAppData), CreatedAt: nostr.Timestamp(created),
			Tags: nostr.Tags{{"t", "task"}, {"d", "metiq:task:" + doc.TaskID}}, Content: string(raw)}
		if err := sk.SignEvent(ctx, &e); err != nil {
			t.Fatal(err)
		}
		return e
	}
	pool := nostruntime.NewPoolNIP42(signer)
	defer pool.Close("test writer finished")
	publish := func(e nostr.Event) {
		t.Helper()
		if ok := pool.PublishRelay(ctx, relay.URL(), e); ok.Error != nil {
			t.Fatalf("publish replacement: %s: %v", ok.Message, ok.Error)
		}
	}
	// The local write and both incoming candidates are from the same second.
	// Only prior external winners, not the local projection's ID, break the tie.
	left := sign(signer, "left", own.CreatedAt)
	right := sign(signer, "right", own.CreatedAt)
	if left.ID.Hex() < right.ID.Hex() {
		left, right = right, left
	}
	foreignKey := nostr.SecretKey{31: 2}
	foreign := mainTestKeyer{KeySigner: keyer.NewPlainKeySigner([32]byte(foreignKey)), sk: foreignKey}
	publish(sign(foreign, "forbidden", own.CreatedAt+1))
	publish(left)
	if e := next(); e.ID != left.ID.Hex() {
		t.Fatalf("unexpected live event (foreign author leaked?): %+v", e)
	}
	if got := get(); got.Revision != 3 || got.Title == "forbidden" {
		t.Fatalf("new same-author event not imported: %+v", got)
	}
	publish(right)
	winning := next()
	if got := get(); winning.ID != right.ID.Hex() || got.Revision != 4 || invalidations.Load() != 4 {
		t.Fatalf("same-second lower ID was not applied exactly once: event=%s task=%+v invalidations=%d", winning.ID, got, invalidations.Load())
	}
	h := newControlRPCHandler(controlRPCDeps{docsRepo: docs, taskService: svc})
	_, handledRPC, err := h.handleTaskRPC(ctx, nostruntime.ControlRPCInbound{FromPubKey: "operator",
		Params: json.RawMessage(`{"task_id":"echo","expected_revision":2,"changes":{"title":"stale"}}`)}, methods.MethodTasksUpdate)
	var conflict *methods.PreconditionConflictError
	if !handledRPC || !errors.As(err, &conflict) || conflict.ExpectedVersion != 2 || conflict.CurrentVersion != 4 {
		t.Fatalf("stale client did not receive a precondition conflict: %v", err)
	}
	// Re-delivery at the authority boundary must be idempotent, including
	// after a reconnect or a duplicate from a different relay.
	for _, event := range []state.Event{initialEcho, own, winning} {
		if err := svc.ApplyRelayReplacement(ctx, event); err != nil {
			t.Fatal(err)
		}
	}
	if got := get(); got.Revision != 4 || invalidations.Load() != 4 {
		t.Fatalf("duplicate event changed authority: %+v", got)
	}

	barrier := relay.disconnectTaskStream(ctx)
	missed := sign(signer, "written while disconnected", own.CreatedAt+2)
	otherMissed := sign(signer, "other disconnected edit", own.CreatedAt+2)
	winnerTitle := "written while disconnected"
	if otherMissed.ID.Hex() < missed.ID.Hex() {
		missed, otherMissed = otherMissed, missed
		winnerTitle = "other disconnected edit"
	}
	publish(otherMissed)
	publish(missed)
	close(barrier.published)
	select {
	case <-barrier.snapshotSent:
	case <-ctx.Done():
		t.Fatal("reconnect did not deliver stored task EVENTs")
	}
	if got := get(); got.Revision != 4 || invalidations.Load() != 4 {
		t.Fatalf("catch-up changed authority before EOSE: %+v", got)
	}
	close(barrier.allowEOSE)
	select {
	case <-ready:
	case <-ctx.Done():
		t.Fatal("reconnect did not send EOSE")
	}
	// The fixture also returns older stored versions. A live stale EVENT
	// behind them is a barrier proving the entire EOSE batch was processed.
	stale := sign(signer, "older live replacement", own.CreatedAt-1)
	publish(stale)
	sawMissed := false
catchup:
	for {
		e := next()
		switch e.ID {
		case missed.ID.Hex():
			sawMissed = true
		case stale.ID.Hex():
			break catchup
		}
	}
	if got := get(); !sawMissed || got.Revision != 5 || got.Title != winnerTitle || invalidations.Load() != 5 {
		t.Fatalf("reconnect did not apply exactly one revision: %+v invalidations=%d sawMissed=%t", got, invalidations.Load(), sawMissed)
	}

}
