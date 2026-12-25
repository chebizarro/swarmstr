package state

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"metiq/internal/nostr/events"
)

type taskMigrationSource struct {
	*fakeStateStore
	events []Event
	err    error
}

func (s *taskMigrationSource) backfillTaskDocuments(_ context.Context, receive func(Event)) error {
	for _, e := range s.events {
		receive(e)
	}
	return s.err
}

func TestTaskAuthorityMigrationAndFailedCommit(t *testing.T) {
	ctx := t.Context()
	const author = "task-author"
	const id = "legacy"
	row := func(eventID, title string) Event {
		t.Helper()
		return Event{ID: eventID, PubKey: author, Kind: events.KindAppData, CreatedAt: 4,
			Tags:    [][]string{{"t", "task"}, {"d", "metiq:task:" + id}},
			Content: `{"task_id":"legacy","title":"` + title + `","instructions":"legacy instructions","status":"ready"}`,
		}
	}
	source := &taskMigrationSource{fakeStateStore: newFakeStateStore(), events: []Event{row("z", "loser"), row("a", "winner")}, err: errors.New("relay CLOSED before EOSE")}
	path := filepath.Join(t.TempDir(), "tasks.sqlite")
	writes := 0
	docs := NewDocsRepository(source, author)
	if err := docs.OpenTaskAuthority(ctx, path, func() { writes++ }); err != nil {
		t.Fatal(err)
	}
	defer docs.CloseTaskAuthority()
	if _, err := docs.GetTask(ctx, id); !errors.Is(err, source.err) {
		t.Fatalf("partial backfill served data: %v", err)
	}
	var count int
	if err := docs.tasks.db.QueryRowContext(ctx, `SELECT count(*) FROM task_docs`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("partial backfill committed %d docs: %v", count, err)
	}
	source.err = nil
	baseline, err := docs.GetTask(ctx, id)
	if err != nil || baseline.Title != "winner" || baseline.Revision != 1 {
		t.Fatalf("import did not use the NIP-01 winner: %+v, %v", baseline, err)
	}

	// Force the final task write to fail after writing the run in the same transaction.
	if _, err := docs.tasks.db.Exec(`CREATE TRIGGER reject_task BEFORE UPDATE ON task_docs WHEN NEW.kind='task' BEGIN SELECT RAISE(ABORT,'injected commit failure'); END`); err != nil {
		t.Fatal(err)
	}
	next := baseline
	next.Title = "must not commit"
	run := TaskRun{RunID: "new-run", TaskID: id, Status: TaskRunStatusQueued, Attempt: 1}
	if _, err := docs.SaveTaskRevision(ctx, next, 1, run); err == nil {
		t.Fatal("write failure invisible")
	}
	if got, err := docs.GetTask(ctx, id); err != nil || got.Title != "winner" || got.Revision != 1 {
		t.Fatalf("failed transaction changed task: %+v, %v", got, err)
	}
	if _, err := docs.GetTaskRun(ctx, run.RunID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("failed transaction left a run: %v", err)
	}
	if writes != 0 {
		t.Fatalf("failed transaction generated %d invalidations", writes)
	}
	if _, err := docs.tasks.db.Exec(`DROP TRIGGER reject_task`); err != nil {
		t.Fatal(err)
	}
	if _, err := docs.SaveTaskRevision(ctx, next, 1, run); err != nil {
		t.Fatal(err)
	}
	if writes != 1 {
		t.Fatalf("successful transaction generated %d invalidations", writes)
	}
}

func TestTaskAuthorityPlanProjectionIsRevisionBound(t *testing.T) {
	ctx := t.Context()
	docs := NewDocsRepository(&taskMigrationSource{fakeStateStore: newFakeStateStore()}, "author")
	path := filepath.Join(t.TempDir(), "tasks.sqlite")
	if err := docs.OpenTaskAuthority(ctx, path, nil); err != nil {
		t.Fatal(err)
	}
	defer docs.CloseTaskAuthority()
	plan := PlanSpec{PlanID: "p", Title: "plan", Status: PlanStatusDraft, Revision: 1, Steps: []PlanStep{{StepID: "1", Title: "step"}}}
	if _, err := docs.PutPlan(ctx, plan); err != nil {
		t.Fatal(err)
	}
	approved := plan
	approved.Status = PlanStatusActive
	decision := PlanApproval{PlanID: "p", Revision: 1, Decision: PlanApprovalApproved, Actor: "operator"}
	if err := docs.CommitPlanDecision(ctx, plan, approved, decision); err != nil {
		t.Fatal(err)
	}
	if err := docs.CommitPlanDecision(ctx, plan, approved, decision); err == nil {
		t.Fatal("accepted decision for stale draft")
	}
	revised := plan
	revised.Revision++
	if _, err := docs.PutPlan(ctx, revised); err != nil {
		t.Fatal(err)
	}
	if out, err := docs.GetPlanProjection(ctx, "p"); err != nil || out.Plan.Revision != 2 || len(out.Approvals) != 0 {
		t.Fatalf("old approval leaked to new plan revision: %+v, %v", out, err)
	}
	// An unrelated author cannot reopen the daemon's authority.
	other := NewDocsRepository(nil, "other")
	if err := other.OpenTaskAuthority(ctx, path, nil); err == nil {
		other.CloseTaskAuthority()
		t.Fatal("another author opened the database")
	}
}

type taskProjectionFixture struct {
	*taskMigrationSource
	send func(context.Context, Event) error
}

func (f *taskProjectionFixture) prepareTaskProjection(_ context.Context, task TaskSpec, payload string, created int64) (Event, error) {
	return Event{ID: "projection-" + task.TaskID, PubKey: "author", Kind: events.KindAppData, CreatedAt: created,
		Tags: [][]string{{"t", "task"}, {"d", "metiq:task:" + task.TaskID}}, Content: payload}, nil
}
func (f *taskProjectionFixture) publishTaskProjection(ctx context.Context, e Event) error {
	return f.send(ctx, e)
}

func TestTaskProjectionSupersededAndFailureDoesNotStarveOtherTasks(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	src := &taskProjectionFixture{taskMigrationSource: &taskMigrationSource{fakeStateStore: newFakeStateStore()}}
	r := NewDocsRepository(src, "author")
	if err := r.OpenTaskAuthority(ctx, filepath.Join(t.TempDir(), "tasks.sqlite"), nil); err != nil {
		t.Fatal(err)
	}
	defer r.CloseTaskAuthority()
	run := TaskRun{TaskID: "a", RunID: "local-run", Attempt: 1, Status: TaskRunStatusQueued}
	for _, id := range []string{"a", "b"} {
		doc := TaskSpec{TaskID: id, Title: "local", Instructions: "local task", Status: TaskStatusReady}
		var runs []TaskRun
		if id == "a" {
			doc.CurrentRunID, doc.LastRunID = run.RunID, run.RunID
			runs = []TaskRun{run}
		}
		if _, err := r.SaveTaskRevision(ctx, doc, 0, runs...); err != nil {
			t.Fatal(err)
		}
	}
	reject := errors.New("relay rejected projection a")
	var sentB bool
	src.send = func(_ context.Context, e Event) error {
		if e.ID == "projection-a" {
			return reject
		}
		sentB = true
		return nil
	}
	if err := r.drainTaskProjection(ctx, src); !errors.Is(err, reject) || !sentB {
		t.Fatalf("rejected projection blocked unrelated task: %v, sentB=%t", err, sentB)
	}

	started := make(chan string, 1)
	drained := make(chan error, 1)
	src.send = func(ctx context.Context, e Event) error {
		started <- e.ID
		<-ctx.Done()
		return ctx.Err()
	}
	go func() { drained <- r.drainTaskProjection(ctx, src) }()
	t.Cleanup(func() { cancel() })
	select {
	case id := <-started:
		if id != "projection-a" {
			t.Errorf("expected signed A retry, got %s", id)
		}
	case <-ctx.Done():
		t.Fatal("signed retry never reserved")
	}
	replacement := Event{ID: "newer", PubKey: "author", Kind: events.KindAppData, CreatedAt: 100,
		Tags:    [][]string{{"d", "metiq:task:a"}, {"t", "task"}},
		Content: `{"task_id":"a","title":"remote","instructions":"remote edit","status":"completed","current_run_id":"nonlocal-run"}`,
	}
	doc, applied, err := r.ApplyTaskReplacement(ctx, replacement)
	if err != nil || !applied || doc.Revision != 2 || doc.Title != "remote" || doc.Status != TaskStatusReady || doc.CurrentRunID != run.RunID || doc.LastRunID != run.RunID {
		t.Errorf("relay import disturbed local execution state: %+v applied=%t err=%v", doc, applied, err)
	}
	select {
	case err := <-drained:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("superseded dispatch was not canceled")
	}
	var pending int
	if err := r.tasks.db.QueryRowContext(ctx, `SELECT count(*) FROM task_projection`).Scan(&pending); err != nil || pending != 0 {
		t.Fatalf("projection queue after replacement: pending=%d err=%v", pending, err)
	}
}

func TestTaskRelaySnapshotWaitsForEOSEAndDiscardsPartialBackfill(t *testing.T) {
	var ids []string
	snapshot := taskRelaySnapshot{apply: func(e Event) { ids = append(ids, e.ID) }}
	snapshot.begin()
	snapshot.accept(Event{ID: "abandoned", CreatedAt: 4})
	snapshot.begin() // Socket closed before EOSE; retry must not flush its EVENTs.
	winner := Event{ID: "a", CreatedAt: 3}
	snapshot.accept(Event{ID: "z", CreatedAt: 3})
	snapshot.accept(winner)
	snapshot.accept(winner)
	if len(ids) != 0 {
		t.Fatalf("before EOSE, applied %v", ids)
	}
	snapshot.finish(t.Context())
	snapshot.accept(Event{ID: "live", CreatedAt: 4})
	if want := []string{"a", "z", "live"}; !slices.Equal(ids, want) {
		t.Fatalf("applied %v, want %v", ids, want)
	}
}
