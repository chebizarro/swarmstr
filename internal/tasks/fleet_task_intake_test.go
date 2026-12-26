package tasks

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	nostr "fiatjaf.com/nostr"
)

func TestFleetIntakeReady(t *testing.T) {
	for _, tt := range []struct {
		name, status, assignee, depStatus string
		claim, want                       bool
	}{
		{"assigned", "open", "self", "closed", false, true},
		{"unassigned", "open", "", "closed", true, true},
		{"unassigned disabled", "open", "", "closed", false, false},
		{"other agent", "open", "other", "closed", true, false},
		{"already started", "in_progress", "self", "closed", true, false},
		{"dependency open", "open", "self", "open", true, false},
		{"dependency unknown", "open", "self", "", true, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			task := TaskDocument{Status: tt.status, Assignee: tt.assignee, Dependencies: []TaskDependency{{DependsOnID: "dep"}}}
			if got := fleetIntakeReady(task, "self", tt.claim, map[string]string{"dep": tt.depStatus}); got != tt.want {
				t.Fatalf("ready=%t, want %t", got, tt.want)
			}
		})
	}
}

func TestFleetIntakeRaceLossAndReplay(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	b, signer := testArbiterBridge(t, ctx)
	local, _ := b.keyer.GetPublicKey(ctx)
	seed := func(id, assignee string) {
		t.Helper()
		doc := baseTaskDoc(id)
		doc.Assignee = assignee
		event := signedTaskEvent(t, signer, doc, time.Now().Unix())
		if _, _, err := b.merger.IngestTask(event); err != nil {
			t.Fatal(err)
		}
	}
	seed("a-race", "")
	seed("b-assigned", local.Hex())
	var claims int
	b.arbiterCall = func(context.Context, string, map[string]any) (fleetArbiterResult, error) {
		claims++
		return fleetArbiterResult{Status: "in_progress", Assignee: "other", Confirmed: false}, nil
	}
	dir := t.TempDir()
	run := func(want string) {
		t.Helper()
		runCtx, stop := context.WithCancel(ctx)
		defer stop()
		turns := make(chan string, 2)
		done := make(chan error, 1)
		go func() {
			done <- b.RunIntake(runCtx, FleetIntakeOptions{
				StateDir: dir, ClaimUnassigned: true,
				RunTurn: func(_ context.Context, v FleetTaskView, _ bool) { turns <- v.Task.ID; stop() },
			})
		}()
		if err := <-done; err != context.Canceled {
			t.Fatalf("intake returned %v", err)
		}
		select {
		case got := <-turns:
			if got != want {
				t.Fatalf("turn %s, want %s", got, want)
			}
		default:
			t.Fatal("no turn")
		}
		select {
		case dup := <-turns:
			t.Fatalf("unexpected turn %s", dup)
		default:
		}
	}
	run("b-assigned")
	if claims != 1 {
		t.Fatalf("claim calls=%d", claims)
	}
	seed("c-new", local.Hex())
	run("c-new")
}

func TestFleetTaskArbiterRouting(t *testing.T) {
	ctx := context.Background()
	b, signer := testArbiterBridge(t, ctx)
	local, _ := b.keyer.GetPublicKey(ctx)
	doc := baseTaskDoc("routing")
	doc.Assignee = local.Hex()
	doc.ExecutionAttempts = []json.RawMessage{json.RawMessage(`{"id":"attempt","agent":"` + local.Hex() + `"}`)}
	event := signedTaskEvent(t, signer, doc, time.Now().Unix())
	if _, _, err := b.merger.IngestTask(event); err != nil {
		t.Fatal(err)
	}
	merge := strings.Repeat("a", 40)
	for _, tt := range []struct {
		op, method string
		want       map[string]any
	}{
		{"claim", "task/claim", map[string]any{"branch": "task/routing"}},
		{FleetTaskOpCheckpoint, "task/update", map[string]any{"checkpoint_summary": "note", "checkpoint_evidence_ids": []string{"commit:" + merge}}},
		{FleetTaskOpBlock, "task/update", map[string]any{"status": "blocked", "status_reason": "note", "blocker_description": "note", "evidence_ids": []string{"commit:" + merge}}},
		{FleetTaskOpAttemptComplete, "task/update", map[string]any{"execution_attempt_id": "attempt", "attempt_status": "completed", "attempt_commits": []string{merge}}},
		{FleetTaskOpClose, "task/close", map[string]any{"close_reason": "note", "acceptance_evidence_ids": []string{"commit:" + merge}}},
	} {
		t.Run(tt.op, func(t *testing.T) {
			calls := 0
			b.arbiterCall = func(_ context.Context, method string, params map[string]any) (fleetArbiterResult, error) {
				calls++
				if tt.op == FleetTaskOpClose && calls == 1 {
					want := map[string]any{"task_id": doc.ID, "base_event_id": event.ID.Hex(), "execution_attempt_id": "attempt", "attempt_status": "completed", "attempt_commits": []string{merge}}
					if method != "task/update" || !reflect.DeepEqual(params, want) {
						t.Fatalf("expected completion before close; got %s %+v", method, params)
					}
					return fleetArbiterResult{Task: doc, EventID: "completion-ack"}, nil
				}
				tt.want["task_id"] = doc.ID
				tt.want["base_event_id"] = event.ID.Hex()
				if tt.op == FleetTaskOpClose {
					tt.want["base_event_id"] = "completion-ack"
				}
				if method != tt.method || !reflect.DeepEqual(params, tt.want) {
					t.Fatalf("%s %+v, want %s %+v", method, params, tt.method, tt.want)
				}
				return fleetArbiterResult{Task: doc, Assignee: local.Hex(), Status: "in_progress", Confirmed: true, EventID: "ack"}, nil
			}
			var view FleetTaskView
			var err error
			if tt.op == "claim" {
				view, err = b.ClaimFleetTask(ctx, doc.ID, event.ID.Hex(), local.Hex())
			} else {
				view, err = b.AdvanceFleetTask(ctx, AdvanceFleetTaskInput{Op: tt.op, TaskID: doc.ID, BaseEventID: event.ID.Hex(), Note: "note", MergeCommit: merge, Evidence: []string{"commit:" + merge}})
			}
			wantCalls := 1
			if tt.op == FleetTaskOpClose {
				wantCalls = 2
			}
			if err != nil || calls != wantCalls || view.EffectiveEventID != "ack" {
				t.Fatalf("mutation: calls=%d view=%+v err=%v", calls, view, err)
			}
		})
	}
}

func testArbiterBridge(t *testing.T, ctx context.Context) (*FleetTaskBridge, nostr.Keyer) {
	t.Helper()
	signer := testTaskSigner()
	pk, err := signer.GetPublicKey(ctx)
	if err != nil {
		t.Fatal(err)
	}
	b := &FleetTaskBridge{
		arbiter: pk.Hex(), keyer: testTaskSigner(), ctx: ctx, ready: make(chan struct{}),
		intakeWake: make(chan struct{}, 1), publishTimeout: time.Second,
		merger: NewTaskMerger(TaskValidationPolicy{ArbiterPubkey: pk.Hex(), TrustedTaskAuthors: []string{pk.Hex()}}),
		logf:   t.Logf,
	}
	close(b.ready)
	return b, signer
}

func TestOwnActiveAttempt(t *testing.T) {
	task := TaskDocument{ExecutionAttempts: []json.RawMessage{
		json.RawMessage(`{"id":"own","agent":"self","status":"running"}`),
		json.RawMessage(`{"id":"old","agent":"self","status":"completed"}`),
		json.RawMessage(`{"id":"foreign","agent":"other","status":"dispatched"}`),
	}}
	if got := ownActiveAttempt(task, "self"); got != "own" {
		t.Fatalf("got attempt %q", got)
	}
	task.ExecutionAttempts = task.ExecutionAttempts[1:]
	if got := ownActiveAttempt(task, "self"); got != "" {
		t.Fatalf("should not complete %q", got)
	}
}

func TestArbiterMutationRetriesOnlyShadowMismatch(t *testing.T) {
	signer := testTaskSigner()
	doc := baseTaskDoc("retry")
	head := TaskEventHead{Task: doc, Event: signedTaskEvent(t, signer, doc, 100)}
	fresh := TaskEventHead{Task: doc, Event: signedTaskEvent(t, signer, doc, 101)}
	shadow := &fleetArbiterRefusal{"task/close", "V2 shadow mismatch between legacy callback and V3 projection: closed_at"}
	conflict := &fleetArbiterRefusal{"task/close", "revision conflict"}
	for _, tt := range []struct {
		name                string
		first, errorOnRetry error
		calls               int
	}{
		{"success", nil, nil, 1},
		{"shadow mismatch", shadow, nil, 2},
		{"second mismatch", shadow, shadow, 2},
		{"other refusal", conflict, nil, 1},
		{"transport error", errors.New("V2 shadow mismatch"), nil, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			calls, reads := 0, 0
			params := arbiterParams(head)
			call := func(_ context.Context, method string, p map[string]any) (fleetArbiterResult, error) {
				calls++
				want := head.Event.ID.Hex()
				err := tt.first
				if calls == 2 {
					want, err = fresh.Event.ID.Hex(), tt.errorOnRetry
				}
				if method != "task/close" || p["base_event_id"] != want {
					t.Fatalf("unexpected request: %s %v", method, p)
				}
				return fleetArbiterResult{}, err
			}
			refresh := func(_ context.Context, id string) (TaskEventHead, error) {
				reads++
				if id != doc.ID {
					t.Fatalf("refreshed wrong task: %s", id)
				}
				return fresh, nil
			}
			_, err := retryArbiterMutation(context.Background(), call, refresh, 0, head, "task/close", params)
			wantErr := tt.first
			if tt.calls == 2 {
				wantErr = tt.errorOnRetry
			}
			if err != wantErr || calls != tt.calls || reads != tt.calls-1 || params["base_event_id"] != head.Event.ID.Hex() {
				t.Fatalf("err=%v calls=%d reads=%d params=%v", err, calls, reads, params)
			}
		})
	}
}
