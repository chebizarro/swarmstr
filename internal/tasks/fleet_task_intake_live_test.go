package tasks

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"fiatjaf.com/nostr/keyer"
	"metiq/internal/nostr/relaypool"
	nostruntime "metiq/internal/nostr/runtime"
)

// Run only against the isolated rehearse-local board, with DISPATCHER=0.
func TestManifestIntakeLive(t *testing.T) {
	mode := os.Getenv("METIQ_INTAKE_LIVE")
	if mode != "1" && mode != "bare" {
		t.Skip("requires isolated Manifest staging")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	staging := filepath.Join(home, ".local/share/fleet/mq-intake")
	keys := filepath.Join(home, ".config/fleet-staging/keys-mq")
	read := func(path string) string {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(data))
	}
	arbiter, local := read(filepath.Join(keys, "arbiter.pub")), read(filepath.Join(keys, "agent-a.pub"))
	sk, err := nostruntime.ParseSecretKey(read(filepath.Join(keys, "agent-a.sec")))
	if err != nil {
		t.Fatal("invalid staging key")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 75*time.Second)
	defer cancel()
	prefix := fmt.Sprintf("mq-intake-%d-", time.Now().Unix())
	assigned, unassigned, complete, barrier := prefix+"assigned", prefix+"unassigned", prefix+"complete", prefix+"restart"
	cli := func(identity string, args ...string) []byte {
		t.Helper()
		out, err := exec.CommandContext(ctx, filepath.Join(staging, "mcli"), append([]string{identity, "task"}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("mcli %s %v: %v: %s", identity, args, err, out)
		}
		return out
	}
	get := func(id string) (FleetTaskView, []byte) {
		t.Helper()
		out := cli("operator", "get", "--json", "--task-id", id)
		var doc struct {
			Task struct {
				EventID string       `json:"event_id"`
				Task    TaskDocument `json:"task"`
			} `json:"task"`
		}
		if err := json.Unmarshal(out, &doc); err != nil || doc.Task.EventID == "" {
			t.Fatalf("referee %s: %v: %s", id, err, out)
		}
		return FleetTaskView{EffectiveEventID: doc.Task.EventID, Task: doc.Task.Task}, out
	}
	store, err := NewFileStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	pool := relaypool.NewPool()
	defer pool.Close("manifest intake test")
	stateDir := t.TempDir()
	type receipt struct {
		id      string
		claimed bool
		err     error
	}
	turns := make(chan receipt, 8)
	mergeVerified := make(chan struct{})
	attemptVerified := make(chan struct{})
	merge := strings.TrimSpace(os.Getenv("METIQ_INTAKE_MERGE_SHA"))
	if !mergeCommitPattern.MatchString(merge) {
		t.Fatal("set METIQ_INTAKE_MERGE_SHA to an actual fixture merge SHA")
	}
	start := func() func() {
		t.Helper()
		runCtx, stop := context.WithCancel(ctx)
		b, err := NewFleetTaskBridge(runCtx, FleetTaskBridgeOptions{
			Keyer: keyer.NewPlainKeySigner(sk), Pool: pool, Ledger: NewLedger(store),
			ReadRelays: []string{"ws://127.0.0.1:17782"}, WriteRelays: []string{"ws://127.0.0.1:17782"},
			ArbiterPubkey: arbiter, TrustedTaskAuthors: []string{arbiter}, TrustedCollectionAuthors: []string{arbiter},
		})
		if err != nil {
			stop()
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() {
			done <- b.RunIntake(runCtx, FleetIntakeOptions{
				StateDir: stateDir, ClaimUnassigned: true,
				RunTurn: func(ctx context.Context, view FleetTaskView, claimed bool) {
					id := view.Task.ID
					var err error
					if mode == "bare" && id == unassigned {
						turns <- receipt{id, claimed, nil}
						if !claimed || view.Task.Status != "in_progress" || view.Task.Assignee != local || len(view.Task.ExecutionAttempts) != 0 {
							err = fmt.Errorf("expected confirmed bare claim without attempts: %+v", view.Task)
						} else {
							_, err = b.AdvanceFleetTask(ctx, AdvanceFleetTaskInput{Op: FleetTaskOpClose, TaskID: id, BaseEventID: view.EffectiveEventID, Note: "merged", Evidence: []string{"commit:" + merge}})
						}
						turns <- receipt{id + ":finished", claimed, err}
						return
					}
					if id == complete {
						view, err = b.ClaimFleetTask(ctx, id, view.EffectiveEventID, local)
						turns <- receipt{id, claimed, err}
						if err != nil {
							return
						}
						select {
						case <-mergeVerified:
						case <-ctx.Done():
							return
						}
						if err == nil {
							view, err = b.AdvanceFleetTask(ctx, AdvanceFleetTaskInput{Op: FleetTaskOpAttemptComplete, TaskID: id, BaseEventID: view.EffectiveEventID, MergeCommit: merge})
						}
						turns <- receipt{id + ":attempt-complete", claimed, err}
						if err != nil {
							return
						}
						select {
						case <-attemptVerified:
						case <-ctx.Done():
							return
						}
						if err == nil {
							_, err = b.AdvanceFleetTask(ctx, AdvanceFleetTaskInput{Op: FleetTaskOpClose, TaskID: id, BaseEventID: view.EffectiveEventID, Note: "merged", Evidence: []string{"commit:" + merge}})
						}
					}
					if id == complete {
						id += ":finished"
					}
					turns <- receipt{id, claimed, err}
				},
			})
		}()
		cleanup := func() {
			stop()
			b.Stop()
			if err := <-done; err != context.Canceled {
				t.Errorf("intake exit: %v", err)
			}
		}
		if err := b.WaitReady(runCtx); err != nil {
			cleanup()
			t.Fatal(err)
		}
		return cleanup
	}
	wait := func(id string, claimed bool) {
		t.Helper()
		select {
		case got := <-turns:
			if got.id != id || got.claimed != claimed || got.err != nil {
				t.Fatalf("unexpected turn: %s claim=%t err=%v; want %s claim=%t", got.id, got.claimed, got.err, id, claimed)
			}
			if strings.Contains(id, ":") {
				t.Logf("turn milestone: %s", id)
			} else {
				t.Logf("one turn: %s auto-claimed=%t", id, claimed)
			}
		case <-ctx.Done():
			t.Fatalf("waiting for turn %s: %v", id, ctx.Err())
		}
	}
	if mode == "bare" {
		stop := start()
		defer stop()
		cli("operator", "create", "--json", "--task-id", unassigned, "--title", "Bare auto-claim close fixture")
		wait(unassigned, true)
		wait(unassigned+":finished", true)
		view, raw := get(unassigned)
		t.Logf("bare close referee: %s", raw)
		if view.Task.Status != "closed" || view.Task.Assignee != local || len(view.Task.ExecutionAttempts) != 0 || !strings.Contains(string(raw), "commit:"+merge) {
			t.Fatal("expected closed task assigned to agent-a with commit evidence and no attempts")
		}
		return
	}

	func() {
		stop := start()
		defer stop()
		cli("operator", "create", "--json", "--task-id", assigned, "--title", "Assigned intake fixture", "--assignee", local)
		wait(assigned, false)
		_, raw := get(assigned)
		t.Logf("assigned referee: %s", raw)
		cli("operator", "create", "--json", "--task-id", unassigned, "--title", "Unassigned intake fixture")
		wait(unassigned, true)
		v, raw := get(unassigned)
		t.Logf("claimed referee: %s", raw)
		if v.Task.Status != "in_progress" || v.Task.Assignee != local {
			t.Fatal("arbiter did not record claim")
		}
		cli("operator", "create", "--json", "--task-id", complete, "--title", "Completion fixture", "--assignee", read(filepath.Join(keys, "agent-b.pub")))
		v, _ = get(complete)
		// The staging coordinator creates attempts via dispatcher task/assign.
		cli("dispatcher", "assign", "--json", "--task-id", complete, "--assignee", local, "--base-event-id", v.EffectiveEventID, "--execution-attempt-id", complete, "--branch", "task/"+complete)
		wait(complete, false)
		v, raw = get(complete)
		if v.Task.Status != "in_progress" || v.Task.Assignee != local {
			t.Fatalf("completion fixture not claimed: %s", raw)
		}
		// The stub runner receives a merge-complete signal only after a
		// referee read and verification of the local fixture merge object.
		if out, err := exec.CommandContext(ctx, "git", "cat-file", "-p", merge).Output(); err != nil || strings.Count(string(out), "\nparent ") < 2 {
			t.Fatalf("fixture is not a local merge commit: %s", merge)
		}
		// Verify the acceptance gate: the same worker cannot close before
		// its durable attempt is complete, even with commit evidence.
		out, err := exec.CommandContext(ctx, filepath.Join(staging, "mcli"), "agent-a", "task", "close", "--json", "--task-id", complete,
			"--base-event-id", v.EffectiveEventID, "--acceptance-evidence-id", "commit:"+merge, "--reason", "merged").CombinedOutput()
		if err == nil || !strings.Contains(string(out), "still active") {
			t.Fatalf("expected active attempt refusal: %v: %s", err, out)
		}
		v, _ = get(complete)
		if v.Task.Status != "in_progress" {
			t.Fatalf("rejected close changed task: %s", v.Task.Status)
		}
		close(mergeVerified)
		wait(complete+":attempt-complete", false)
		v, raw = get(complete)
		if v.Task.Status != "in_progress" || !strings.Contains(string(raw), `"status":"completed"`) || !strings.Contains(string(raw), merge) {
			t.Fatalf("completed attempt missing before close: %s", raw)
		}
		workerRead := cli("agent-a", "get", "--json", "--task-id", complete)
		if !strings.Contains(string(workerRead), v.EffectiveEventID) {
			t.Fatalf("worker read disagrees with referee: %s", workerRead)
		}
		close(attemptVerified)
		wait(complete+":finished", false)
		v, raw = get(complete)
		t.Logf("closed referee: %s", raw)
		if v.Task.Status != "closed" || !strings.Contains(string(raw), "commit:"+merge) || !strings.Contains(string(raw), `"status":"completed"`) {
			t.Fatal("arbiter did not record closed task, evidence and completed attempt")
		}
	}()
	func() {
		stop := start()
		defer stop()
		// The older assigned task is still open. A fresh lower-priority
		// arrival proves the restarted intake scanned past it.
		cli("operator", "create", "--json", "--task-id", barrier, "--title", "Restart barrier fixture", "--assignee", local, "--priority", "P4")
		wait(barrier, false)
		select {
		case duplicate := <-turns:
			t.Fatalf("duplicate turn: %+v", duplicate)
		default:
		}
		_, raw := get(assigned)
		t.Logf("old assignment remains open after restart: %s", raw)
	}()
}
