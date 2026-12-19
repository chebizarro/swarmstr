package tasks

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"testing"
	"time"

	"metiq/internal/nostr/events"
	"metiq/internal/store/state"
)

type memoryWorkflowStore struct {
	definitions []*WorkflowDefinition
	runs        []*WorkflowRun
	savedDefs   []*WorkflowDefinition
	savedRuns   []*WorkflowRun
}

func (s *memoryWorkflowStore) LoadDefinitions(context.Context) ([]*WorkflowDefinition, error) {
	return s.definitions, nil
}

func (s *memoryWorkflowStore) LoadRuns(context.Context) ([]*WorkflowRun, error) {
	return s.runs, nil
}

func (s *memoryWorkflowStore) SaveDefinition(_ context.Context, def *WorkflowDefinition) error {
	s.savedDefs = append(s.savedDefs, def)
	return nil
}

func (s *memoryWorkflowStore) SaveRun(_ context.Context, run *WorkflowRun) error {
	s.savedRuns = append(s.savedRuns, run)
	return nil
}

func TestWorkflowOrchestratorUsesConfiguredStore(t *testing.T) {
	store := &memoryWorkflowStore{
		definitions: []*WorkflowDefinition{{
			Version: 1,
			ID:      "wf-loaded",
			Name:    "Loaded",
			Steps:   []StepDefinition{{ID: "approve", Name: "Approve", Type: StepTypeApproval}},
		}},
		runs: []*WorkflowRun{{
			Version:      1,
			RunID:        "run-loaded",
			WorkflowID:   "wf-loaded",
			WorkflowName: "Loaded",
			Status:       WorkflowStatusRunning,
			Steps:        []StepRun{{StepID: "approve", StepName: "Approve", Type: StepTypeApproval, Status: StepStatusBlocked}},
		}},
	}

	o, err := NewWorkflowOrchestrator(OrchestratorConfig{Store: store})
	if err != nil {
		t.Fatalf("NewWorkflowOrchestrator: %v", err)
	}
	if _, err := o.GetDefinition(context.Background(), "wf-loaded"); err != nil {
		t.Fatalf("GetDefinition loaded from store: %v", err)
	}
	if _, err := o.GetRun(context.Background(), "run-loaded"); err != nil {
		t.Fatalf("GetRun loaded from store: %v", err)
	}

	if err := o.RegisterDefinition(context.Background(), WorkflowDefinition{
		ID:    "wf-new",
		Name:  "New",
		Steps: []StepDefinition{{ID: "s1", Name: "S1", Type: StepTypeApproval}},
	}); err != nil {
		t.Fatalf("RegisterDefinition: %v", err)
	}
	if len(store.savedDefs) != 1 || store.savedDefs[0].ID != "wf-new" {
		t.Fatalf("definition not saved through configured store: %+v", store.savedDefs)
	}
}

func TestFSWorkflowStoreRoundTrip(t *testing.T) {
	ctx := context.Background()
	store, err := NewFSWorkflowStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewFSWorkflowStore: %v", err)
	}
	def := &WorkflowDefinition{
		Version: 1,
		ID:      "wf-fs",
		Name:    "Filesystem",
		Steps:   []StepDefinition{{ID: "s1", Name: "S1", Type: StepTypeApproval}},
	}
	run := &WorkflowRun{
		Version:      1,
		RunID:        "run-fs",
		WorkflowID:   def.ID,
		WorkflowName: def.Name,
		Status:       WorkflowStatusRunning,
		Steps:        []StepRun{{StepID: "s1", StepName: "S1", Type: StepTypeApproval, Status: StepStatusBlocked}},
		UpdatedAt:    123,
	}
	if err := store.SaveDefinition(ctx, def); err != nil {
		t.Fatalf("SaveDefinition: %v", err)
	}
	if err := store.SaveRun(ctx, run); err != nil {
		t.Fatalf("SaveRun: %v", err)
	}

	defs, err := store.LoadDefinitions(ctx)
	if err != nil {
		t.Fatalf("LoadDefinitions: %v", err)
	}
	if len(defs) != 1 || defs[0].ID != def.ID || defs[0].Steps[0].ID != "s1" {
		t.Fatalf("unexpected definitions: %+v", defs)
	}
	runs, err := store.LoadRuns(ctx)
	if err != nil {
		t.Fatalf("LoadRuns: %v", err)
	}
	if len(runs) != 1 || runs[0].RunID != run.RunID || runs[0].Steps[0].Status != StepStatusBlocked {
		t.Fatalf("unexpected runs: %+v", runs)
	}
}

func TestDocsWorkflowStoreRoundTrip(t *testing.T) {
	ctx := context.Background()
	repo := state.NewDocsRepository(newWorkflowStateStore(), "author-pub")
	store := NewDocsWorkflowStore(repo)

	def := &WorkflowDefinition{
		Version: 1,
		ID:      "wf-docs",
		Name:    "Docs",
		Steps:   []StepDefinition{{ID: "s1", Name: "S1", Type: StepTypeApproval}},
	}
	run := &WorkflowRun{
		Version:      1,
		RunID:        "run-docs",
		WorkflowID:   def.ID,
		WorkflowName: def.Name,
		Status:       WorkflowStatusRunning,
		Steps:        []StepRun{{StepID: "s1", StepName: "S1", Type: StepTypeApproval, Status: StepStatusBlocked}},
		UpdatedAt:    456,
	}
	if err := store.SaveDefinition(ctx, def); err != nil {
		t.Fatalf("SaveDefinition: %v", err)
	}
	if err := store.SaveRun(ctx, run); err != nil {
		t.Fatalf("SaveRun: %v", err)
	}

	defs, err := store.LoadDefinitions(ctx)
	if err != nil {
		t.Fatalf("LoadDefinitions: %v", err)
	}
	if len(defs) != 1 || defs[0].ID != def.ID || defs[0].Name != def.Name {
		t.Fatalf("unexpected docs definitions: %+v", defs)
	}
	runs, err := store.LoadRuns(ctx)
	if err != nil {
		t.Fatalf("LoadRuns: %v", err)
	}
	if len(runs) != 1 || runs[0].RunID != run.RunID || runs[0].WorkflowID != def.ID {
		t.Fatalf("unexpected docs runs: %+v", runs)
	}
}

func TestWorkflowRecoveryReconcilesCompletedChildRunWithoutRerun(t *testing.T) {
	ctx := context.Background()
	repo := state.NewDocsRepository(newWorkflowStateStore(), "author-pub")
	service := NewService(NewDocsStore(repo))
	workflowStore := NewDocsWorkflowStore(repo)

	childTask, childRun, err := service.StartWorkerRun(ctx, state.TaskSpec{
		TaskID:       "child-completed-task",
		Title:        "Completed child",
		Instructions: "already done",
	}, TaskSourceWorkflow, "run-recover-completed:child", "child-completed-run", "workflow step", "test", "started", "")
	if err != nil {
		t.Fatalf("StartWorkerRun: %v", err)
	}
	_, childRun, err = service.FinishWorkerRun(ctx, childTask.TaskID, childRun.RunID, state.TaskResultRef{Kind: "test", ID: "done"}, state.TaskUsage{TotalTokens: 7}, "test", nil, nil)
	if err != nil {
		t.Fatalf("FinishWorkerRun: %v", err)
	}

	def := &WorkflowDefinition{
		Version: 1,
		ID:      "wf-recover-completed",
		Name:    "Recover completed",
		Steps:   []StepDefinition{{ID: "child", Name: "Child", Type: StepTypeAgentTurn}},
	}
	run := &WorkflowRun{
		Version:      1,
		RunID:        "run-recover-completed",
		WorkflowID:   def.ID,
		WorkflowName: def.Name,
		Status:       WorkflowStatusRunning,
		Steps: []StepRun{{
			StepID:   "child",
			StepName: "Child",
			Type:     StepTypeAgentTurn,
			Status:   StepStatusRunning,
			TaskID:   childTask.TaskID,
			RunID:    childRun.RunID,
		}},
	}
	if err := workflowStore.SaveDefinition(ctx, def); err != nil {
		t.Fatalf("SaveDefinition: %v", err)
	}
	if err := workflowStore.SaveRun(ctx, run); err != nil {
		t.Fatalf("SaveRun: %v", err)
	}
	exec := &workflowTestExecutor{}
	o, err := NewWorkflowOrchestrator(OrchestratorConfig{Store: workflowStore, Ledger: service.Ledger(), Executor: exec})
	if err != nil {
		t.Fatalf("NewWorkflowOrchestrator: %v", err)
	}
	if err := o.RecoverNonTerminalRuns(ctx); err != nil {
		t.Fatalf("RecoverNonTerminalRuns: %v", err)
	}
	recovered, err := o.GetRun(ctx, run.RunID)
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	if recovered.Status != WorkflowStatusCompleted || recovered.Steps[0].Status != StepStatusCompleted {
		t.Fatalf("recovered status = workflow %s step %s, want completed/completed", recovered.Status, recovered.Steps[0].Status)
	}
	if got := recovered.Steps[0].Output["run_id"]; got != childRun.RunID {
		t.Fatalf("reconciled output run_id = %v, want %s", got, childRun.RunID)
	}
	exec.mu.Lock()
	defer exec.mu.Unlock()
	if len(exec.calls) != 0 {
		t.Fatalf("completed child step was rerun: calls=%v", exec.calls)
	}
}

func TestWorkflowRecoveryResumesPendingStepFromDocsStore(t *testing.T) {
	ctx := context.Background()
	repo := state.NewDocsRepository(newWorkflowStateStore(), "author-pub")
	workflowStore := NewDocsWorkflowStore(repo)
	exec := &workflowTestExecutor{}
	def := &WorkflowDefinition{
		Version: 1,
		ID:      "wf-recover-pending",
		Name:    "Recover pending",
		Steps:   []StepDefinition{{ID: "work", Name: "Work", Type: StepTypeAgentTurn}},
	}
	run := &WorkflowRun{
		Version:      1,
		RunID:        "run-recover-pending",
		WorkflowID:   def.ID,
		WorkflowName: def.Name,
		Status:       WorkflowStatusRunning,
		Steps:        []StepRun{{StepID: "work", StepName: "Work", Type: StepTypeAgentTurn, Status: StepStatusPending}},
	}
	if err := workflowStore.SaveDefinition(ctx, def); err != nil {
		t.Fatalf("SaveDefinition: %v", err)
	}
	if err := workflowStore.SaveRun(ctx, run); err != nil {
		t.Fatalf("SaveRun: %v", err)
	}
	completed := make(chan struct{})
	o, err := NewWorkflowOrchestrator(OrchestratorConfig{
		Store: workflowStore, Executor: exec,
		OnRunTransition: func(id string, status WorkflowStatus) {
			if id == run.RunID && status == WorkflowStatusCompleted {
				close(completed)
			}
		},
	})
	if err != nil {
		t.Fatalf("NewWorkflowOrchestrator: %v", err)
	}
	if err := o.RecoverNonTerminalRuns(ctx); err != nil {
		t.Fatalf("RecoverNonTerminalRuns: %v", err)
	}
	select {
	case <-completed:
	case <-time.After(time.Second):
		t.Fatal("workflow did not complete")
	}
	recovered, err := o.GetRun(ctx, run.RunID)
	if err != nil || recovered.Status != WorkflowStatusCompleted || recovered.Steps[0].Status != StepStatusCompleted {
		t.Fatalf("recovered run = %+v, err = %v", recovered, err)
	}
	exec.mu.Lock()
	defer exec.mu.Unlock()
	if len(exec.calls) != 1 || exec.calls[0] != "work" {
		t.Fatalf("recovery calls = %v, want [work]", exec.calls)
	}
}

func TestWorkflowRunSnapshotsDuringExecution(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	checkpointed := make(chan error, 1)
	release := make(chan struct{}, 1)
	completed := make(chan struct{})
	store := &memoryWorkflowStore{}
	o, err := NewWorkflowOrchestrator(OrchestratorConfig{
		Store: store,
		Executor: workflowExecutorFunc(func(ctx context.Context, run *WorkflowRun, step *StepRun, _ *StepDefinition) error {
			step.TaskID = "child"
			step.Meta = map[string]any{"nested": []map[string]string{{"task": "child"}}}
			handled, err := CheckpointWorkflowStep(ctx, step)
			if !handled && err == nil {
				err = fmt.Errorf("checkpoint not handled")
			}
			checkpointed <- err
			select {
			case <-release:
			case <-ctx.Done():
				return ctx.Err()
			}
			step.Output = map[string]any{"nested": []string{"done"}}
			return nil
		}),
		OnRunTransition: func(_ string, status WorkflowStatus) {
			if status == WorkflowStatusCompleted {
				close(completed)
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := o.RegisterDefinition(ctx, WorkflowDefinition{
		ID: "wf", Name: "workflow", Steps: []StepDefinition{{ID: "work", Type: StepTypeAgentTurn}},
	}); err != nil {
		t.Fatal(err)
	}
	inputs := map[string]any{"nested": []map[string]string{{"key": "original"}}}
	started, err := o.StartRun(ctx, "wf", inputs)
	if err != nil {
		t.Fatal(err)
	}
	defer close(release)
	inputs["nested"].([]map[string]string)[0]["key"] = "caller"
	started.Steps[0].StepID = "caller"
	started.Inputs["nested"].([]map[string]string)[0]["key"] = "start snapshot"
	select {
	case err := <-checkpointed:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("step did not checkpoint")
	}
	running, err := o.GetRun(ctx, started.RunID)
	if err != nil {
		t.Fatal(err)
	}
	listed := o.ListRuns(ctx, "wf", WorkflowStatusRunning)
	if len(listed) != 1 || running.Steps[0].TaskID != "child" || running.Steps[0].Status != StepStatusRunning {
		t.Fatalf("unexpected running state: %+v, listed %d", running.Steps, len(listed))
	}
	running.Steps[0].Meta["nested"].([]map[string]string)[0]["task"] = "get snapshot"
	listed[0].Steps[0].Meta["nested"].([]map[string]string)[0]["task"] = "list snapshot"
	release <- struct{}{}
	select {
	case <-completed:
	case <-ctx.Done():
		t.Fatal("workflow did not complete")
	}
	finished, err := o.GetRun(ctx, started.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if finished.Status != WorkflowStatusCompleted || running.Status != WorkflowStatusRunning ||
		finished.Steps[0].StepID != "work" ||
		finished.Inputs["nested"].([]map[string]string)[0]["key"] != "original" ||
		finished.Steps[0].Meta["nested"].([]map[string]string)[0]["task"] != "child" {
		t.Fatalf("snapshots were not isolated: %+v", finished)
	}
	finished.Steps[0].Output["nested"].([]string)[0] = "caller"
	if got := store.savedRuns[1].Steps[0]; got.Status != StepStatusRunning || got.TaskID != "child" {
		t.Fatalf("persisted checkpoint = %+v", got)
	}
	if got := store.savedRuns[len(store.savedRuns)-1].Steps[0].Output["nested"].([]string)[0]; got != "done" {
		t.Fatalf("persisted output = %q, want done", got)
	}
}

type workflowExecutorFunc func(context.Context, *WorkflowRun, *StepRun, *StepDefinition) error

func (f workflowExecutorFunc) ExecuteStep(ctx context.Context, run *WorkflowRun, step *StepRun, def *StepDefinition) error {
	return f(ctx, run, step, def)
}

type workflowStateStore struct {
	mu      sync.Mutex
	nowUnix int64
	repl    map[state.Address]state.Event
}

func newWorkflowStateStore() *workflowStateStore {
	return &workflowStateStore{nowUnix: time.Now().Unix(), repl: map[state.Address]state.Event{}}
}

func (s *workflowStateStore) GetLatestReplaceable(_ context.Context, addr state.Address) (state.Event, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	evt, ok := s.repl[addr]
	if !ok {
		return state.Event{}, state.ErrNotFound
	}
	return evt, nil
}

func (s *workflowStateStore) PutReplaceable(_ context.Context, addr state.Address, content string, extraTags [][]string) (state.Event, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nowUnix++
	tags := append([][]string{{"d", addr.DTag}}, extraTags...)
	evt := state.Event{
		ID:        fmt.Sprintf("evt-%d", s.nowUnix),
		PubKey:    addr.PubKey,
		Kind:      addr.Kind,
		CreatedAt: s.nowUnix,
		Tags:      tags,
		Content:   content,
	}
	s.repl[addr] = evt
	return evt, nil
}

func (s *workflowStateStore) PutAppend(_ context.Context, addr state.Address, content string, extraTags [][]string) (state.Event, error) {
	return s.PutReplaceable(context.Background(), addr, content, extraTags)
}

func (s *workflowStateStore) ListByTag(ctx context.Context, kind events.Kind, tagName, tagValue string, limit int) ([]state.Event, error) {
	page, err := s.ListByTagPage(ctx, kind, tagName, tagValue, limit, nil)
	return page.Events, err
}

func (s *workflowStateStore) ListByTagForAuthor(ctx context.Context, kind events.Kind, authorPubKey, tagName, tagValue string, limit int) ([]state.Event, error) {
	page, err := s.ListByTagForAuthorPage(ctx, kind, authorPubKey, tagName, tagValue, limit, nil)
	return page.Events, err
}

func (s *workflowStateStore) ListByTagPage(_ context.Context, kind events.Kind, tagName, tagValue string, limit int, _ *state.EventPageCursor) (state.EventPage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return state.EventPage{Events: s.matchingEvents(kind, "", tagName, tagValue, limit)}, nil
}

func (s *workflowStateStore) ListByTagForAuthorPage(_ context.Context, kind events.Kind, authorPubKey, tagName, tagValue string, limit int, _ *state.EventPageCursor) (state.EventPage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return state.EventPage{Events: s.matchingEvents(kind, authorPubKey, tagName, tagValue, limit)}, nil
}

func (s *workflowStateStore) matchingEvents(kind events.Kind, authorPubKey, tagName, tagValue string, limit int) []state.Event {
	if limit <= 0 {
		limit = 100
	}
	out := make([]state.Event, 0, len(s.repl))
	for _, evt := range s.repl {
		if evt.Kind != kind {
			continue
		}
		if authorPubKey != "" && evt.PubKey != authorPubKey {
			continue
		}
		if !workflowHasTagValue(evt.Tags, tagName, tagValue) {
			continue
		}
		out = append(out, evt)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt == out[j].CreatedAt {
			return out[i].ID > out[j].ID
		}
		return out[i].CreatedAt > out[j].CreatedAt
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

func workflowHasTagValue(tags [][]string, key, value string) bool {
	for _, tag := range tags {
		if len(tag) >= 2 && tag[0] == key && tag[1] == value {
			return true
		}
	}
	return false
}
