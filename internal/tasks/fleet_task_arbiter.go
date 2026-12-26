package tasks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"strings"
	"time"

	nostr "fiatjaf.com/nostr"
	cascadia "git.sharegap.net/cascadia/cascadia-go"
	"metiq/internal/nostr/nostrhex"

	"metiq/internal/contextvm"
)

type fleetArbiterResult struct {
	TaskID    string       `json:"task_id"`
	EventID   string       `json:"event_id"`
	Assignee  string       `json:"assignee"`
	Status    string       `json:"status"`
	Confirmed bool         `json:"confirmed"`
	Task      TaskDocument `json:"task"`
}

type fleetArbiterRefusal struct{ method, message string }

func (e *fleetArbiterRefusal) Error() string {
	return fmt.Sprintf("fleet arbiter %s: %s", e.method, e.message)
}

type fleetArbiterCall func(context.Context, string, map[string]any) (fleetArbiterResult, error)

func (b *FleetTaskBridge) callArbiter(ctx context.Context, method string, params map[string]any) (fleetArbiterResult, error) {
	var result fleetArbiterResult
	ctx, cancel := context.WithTimeout(ctx, b.publishTimeout)
	defer cancel()
	// Correlation uses the signed request event ID in the response e-tag,
	// in addition to the JSON-RPC ID.
	id := fmt.Sprint(b.now().UnixNano())
	raw, err := contextvm.SendRaw(ctx, b.pool, b.keyer, b.writeRelays, b.arbiter,
		map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}, "none")
	if err != nil {
		return result, err
	}
	var response struct {
		ID     string                  `json:"id"`
		Result fleetArbiterResult      `json:"result"`
		Error  *contextvm.JSONRPCError `json:"error"`
	}
	if err := json.Unmarshal(raw, &response); err != nil {
		return result, err
	}
	if response.ID != id {
		return result, fmt.Errorf("fleet arbiter: mismatched response ID")
	}
	if response.Error != nil {
		return result, &fleetArbiterRefusal{method, response.Error.Message}
	}
	result = response.Result
	if result.TaskID != params["task_id"] || result.Task.ID != result.TaskID || result.EventID == "" {
		return fleetArbiterResult{}, fmt.Errorf("fleet arbiter %s: invalid task acknowledgement", method)
	}
	return result, nil
}

func arbiterParams(head TaskEventHead) map[string]any {
	params := map[string]any{"task_id": head.Task.ID, "base_event_id": head.Event.ID.Hex()}
	if head.Task.Repository != "" {
		params["repo_addr"] = head.Task.Repository
	}
	return params
}

func (r fleetArbiterResult) view() FleetTaskView {
	return FleetTaskView{Task: r.Task, EffectiveEventID: r.EventID}
}

func (b *FleetTaskBridge) claimWithArbiter(ctx context.Context, head TaskEventHead, assignee string) (FleetTaskView, error) {
	local, err := b.keyer.GetPublicKey(ctx)
	if err != nil {
		return FleetTaskView{}, err
	}
	if !strings.EqualFold(assignee, local.Hex()) {
		return FleetTaskView{}, fmt.Errorf("arbiter claims must use the local signing identity")
	}
	params := arbiterParams(head)
	params["branch"] = "task/" + head.Task.ID
	result, err := b.mutateArbiter(ctx, head, "task/claim", params)
	if err != nil {
		return FleetTaskView{}, err
	}
	if !result.Confirmed || result.Assignee != local.Hex() || result.Status != "in_progress" {
		return FleetTaskView{}, fmt.Errorf("fleet arbiter did not confirm claim for %s", head.Task.ID)
	}
	return result.view(), nil
}

var mergeCommitPattern = regexp.MustCompile(`^(?:[a-fA-F0-9]{40}|[a-fA-F0-9]{64})$`)

func (b *FleetTaskBridge) advanceWithArbiter(ctx context.Context, head TaskEventHead, in AdvanceFleetTaskInput) (FleetTaskView, error) {
	params := arbiterParams(head)
	params["base_event_id"] = in.BaseEventID
	method := "task/update"
	switch in.Op {
	case FleetTaskOpCheckpoint:
		params["checkpoint_summary"] = in.Note
		if len(in.Evidence) != 0 {
			params["checkpoint_evidence_ids"] = in.Evidence
		}
	case FleetTaskOpBlock:
		// Manifest's task block CLI also maps to task/update.
		params["status"] = "blocked"
		params["status_reason"] = in.Note
		params["blocker_description"] = in.Note
		if len(in.Evidence) != 0 {
			params["evidence_ids"] = in.Evidence
		}
	case FleetTaskOpAttemptComplete:
		if !mergeCommitPattern.MatchString(in.MergeCommit) {
			return FleetTaskView{}, fmt.Errorf("attempt_complete requires a full merge commit hash")
		}
		local, err := b.keyer.GetPublicKey(ctx)
		if err != nil {
			return FleetTaskView{}, err
		}
		attempt := ownActiveAttempt(head.Task, local.Hex())
		if attempt == "" {
			return FleetTaskView{}, fmt.Errorf("no active execution attempt owned by the local identity for task %s", head.Task.ID)
		}
		params["execution_attempt_id"] = attempt
		params["attempt_status"] = "completed"
		params["attempt_commits"] = []string{in.MergeCommit}
	case FleetTaskOpClose:
		// The claim ACK may be ahead of the mirror. Check attempts on
		// the requested revision, not on a stale snapshot.
		if head.Event.ID.Hex() != in.BaseEventID {
			fresh, err := b.fetchArbiterHead(ctx, head.Task.ID)
			if err != nil {
				return FleetTaskView{}, err
			}
			if fresh.Event.ID.Hex() != in.BaseEventID {
				return FleetTaskView{}, &FleetTaskConflictError{TaskID: in.TaskID, Expected: in.BaseEventID, Actual: fresh.Event.ID.Hex()}
			}
			head = fresh
		}
		local, err := b.keyer.GetPublicKey(ctx)
		if err != nil {
			return FleetTaskView{}, err
		}
		if attempt := ownActiveAttempt(head.Task, local.Hex()); attempt != "" {
			merge := ""
			for _, evidence := range in.Evidence {
				if sha, ok := strings.CutPrefix(evidence, "commit:"); ok && mergeCommitPattern.MatchString(sha) {
					merge = sha
					break
				}
			}
			if merge == "" {
				return FleetTaskView{}, fmt.Errorf("close requires commit:<full merge SHA> evidence to complete active attempt %s", attempt)
			}
			completeParams := arbiterParams(head)
			completeParams["execution_attempt_id"] = attempt
			completeParams["attempt_status"] = "completed"
			completeParams["attempt_commits"] = []string{merge}
			completed, err := b.mutateArbiter(ctx, head, "task/update", completeParams)
			if err != nil {
				return FleetTaskView{}, err
			}
			params["base_event_id"] = completed.EventID
		}
		method = "task/close"
		params["close_reason"] = in.Note
		params["acceptance_evidence_ids"] = in.Evidence
	default:
		return FleetTaskView{}, fmt.Errorf("unsupported fleet task arbiter operation %q", in.Op)
	}
	result, err := b.mutateArbiter(ctx, head, method, params)
	if err != nil {
		return FleetTaskView{}, err
	}
	return result.view(), nil
}

func (b *FleetTaskBridge) UsesArbiter() bool { return b.arbiter != "" }

func ownActiveAttempt(task TaskDocument, local string) string {
	for i := len(task.ExecutionAttempts) - 1; i >= 0; i-- {
		var attempt struct {
			ID     string `json:"id"`
			Agent  string `json:"agent"`
			Status string `json:"status"`
		}
		if json.Unmarshal(task.ExecutionAttempts[i], &attempt) != nil || attempt.Agent != local || attempt.ID == "" {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(attempt.Status)) {
		case "completed", "failed", "cancelled", "superseded":
		default:
			return attempt.ID
		}
	}
	return ""
}

func (b *FleetTaskBridge) fetchArbiterHead(ctx context.Context, taskID string) (TaskEventHead, error) {
	ctx, cancel := context.WithTimeout(ctx, b.publishTimeout)
	defer cancel()
	pk, err := nostrhex.PubKey(b.arbiter)
	if err != nil {
		return TaskEventHead{}, err
	}
	var head TaskEventHead
	err = b.pool.Backfill(ctx, b.readRelays, nostr.Filter{
		Kinds: []nostr.Kind{cascadia.CAS_CP_STATE}, Authors: []nostr.PubKey{pk},
		Tags: nostr.TagMap{"d": {"task:" + taskID}, "schema": {TaskStateSchemaV2}},
	}, func(event nostr.RelayEvent) {
		candidate, err := ValidateTaskStateEvent(event.Event, b.merger.policy)
		if err == nil && candidate.Task.ID == taskID && (head.Task.ID == "" || eventWins(candidate.Event, head.Event)) {
			head = candidate
		}
	})
	if err != nil {
		return TaskEventHead{}, err
	}
	if head.Task.ID == "" {
		return head, fmt.Errorf("no fresh arbiter revision for task %s", taskID)
	}
	return head, nil
}

func (b *FleetTaskBridge) mutateArbiter(ctx context.Context, head TaskEventHead, method string, params map[string]any) (fleetArbiterResult, error) {
	return retryArbiterMutation(ctx, b.arbiterCall, b.fetchArbiterHead, 1500*time.Millisecond, head, method, params)
}

func retryArbiterMutation(ctx context.Context, call fleetArbiterCall, refresh func(context.Context, string) (TaskEventHead, error), delay time.Duration, head TaskEventHead, method string, params map[string]any) (fleetArbiterResult, error) {
	result, err := call(ctx, method, params)
	var refusal *fleetArbiterRefusal
	if !errors.As(err, &refusal) || !strings.HasPrefix(refusal.message, "V2 shadow mismatch") {
		return result, err
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return fleetArbiterResult{}, ctx.Err()
	case <-timer.C:
	}
	fresh, err := refresh(ctx, head.Task.ID)
	if err != nil {
		return fleetArbiterResult{}, fmt.Errorf("refresh task after %w: %v", refusal, err)
	}
	if fresh.Task.Assignee != head.Task.Assignee || fresh.Task.Repository != head.Task.Repository || fresh.Task.Status == "closed" || (method == "task/claim" && fresh.Task.Status != "open") {
		return fleetArbiterResult{}, fmt.Errorf("task state changed before retry: %w", refusal)
	}
	retry := maps.Clone(params)
	retry["base_event_id"] = fresh.Event.ID.Hex()
	return call(ctx, method, retry)
}
