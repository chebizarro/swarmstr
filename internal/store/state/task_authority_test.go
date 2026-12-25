package state

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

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
