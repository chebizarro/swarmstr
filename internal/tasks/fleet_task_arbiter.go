package tasks

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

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
		return result, fmt.Errorf("fleet arbiter %s: %s", method, response.Error.Message)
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
	result, err := b.arbiterCall(ctx, "task/claim", params)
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
		// Identify the attempt explicitly: the dual-write arbiter must
		// update the same attempt in both projections.
		for i := len(head.Task.ExecutionAttempts) - 1; i >= 0; i-- {
			var attempt struct {
				ID    string `json:"id"`
				Agent string `json:"agent"`
			}
			if json.Unmarshal(head.Task.ExecutionAttempts[i], &attempt) == nil && attempt.Agent == local.Hex() && attempt.ID != "" {
				params["execution_attempt_id"] = attempt.ID
				break
			}
		}
		if params["execution_attempt_id"] == nil {
			return FleetTaskView{}, fmt.Errorf("no execution attempt owned by the local identity for task %s", head.Task.ID)
		}
		params["attempt_status"] = "completed"
		params["attempt_commits"] = []string{in.MergeCommit}
	case FleetTaskOpClose:
		method = "task/close"
		params["close_reason"] = in.Note
		params["acceptance_evidence_ids"] = in.Evidence
	default:
		return FleetTaskView{}, fmt.Errorf("unsupported fleet task arbiter operation %q", in.Op)
	}
	result, err := b.arbiterCall(ctx, method, params)
	if err != nil {
		return FleetTaskView{}, err
	}
	return result.view(), nil
}

func (b *FleetTaskBridge) UsesArbiter() bool { return b.arbiter != "" }
