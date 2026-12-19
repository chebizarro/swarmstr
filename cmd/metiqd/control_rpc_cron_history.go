package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"metiq/internal/gateway/methods"
	"metiq/internal/gateway/protocol"
	gatewayws "metiq/internal/gateway/ws"
	nostruntime "metiq/internal/nostr/runtime"
	cfgTimeouts "metiq/internal/timeouts"
)

func (h controlRPCHandler) handleCronHistory(ctx context.Context, in nostruntime.ControlRPCInbound, method string) (nostruntime.ControlRPCResult, error) {
	var history methods.CronHistoryRequest
	var ack methods.CronAcknowledgeFailureRequest
	var id string
	var err error
	if method == methods.MethodCronHistory {
		history, err = methods.DecodeCronHistoryParams(in.Params)
		id = history.ID
	} else {
		ack, err = methods.DecodeCronAcknowledgeFailureParams(in.Params)
		id = ack.ID
	}
	if err != nil {
		return nostruntime.ControlRPCResult{}, err
	}
	p, err := authenticatedGatewayOperator(ctx)
	if err != nil {
		return nostruntime.ControlRPCResult{}, err
	}
	reg, repo := h.deps.cronJobs, h.deps.docsRepo
	if reg == nil || repo == nil {
		return nostruntime.ControlRPCResult{}, fmt.Errorf("cron run state unavailable")
	}
	unavailable := fmt.Errorf("the chat for this run is unavailable; refresh the run and try again")
	reg.persistMu.Lock()
	defer reg.persistMu.Unlock()
	job, ok := reg.Status(id)
	if !ok {
		return nostruntime.ControlRPCResult{}, unavailable
	}
	runs, err := readCronRunIndex(ctx, repo, job)
	if err != nil {
		return nostruntime.ControlRPCResult{}, unavailable
	}
	actor := sessionCollabActor(ctx)
	withAccess := func(key string, action func() error) error {
		if slices.Contains(p.Scopes, protocol.MethodScopeOperatorAdmin) {
			return action()
		}
		if key == "" || p.Subject == "" {
			return unavailable
		}
		return h.deps.sessionCoordinator.WithSessionWriteAccess(ctx, key, actor, action)
	}
	var out nostruntime.ControlRPCResult
	if method == methods.MethodCronAcknowledgeFailure {
		if h.deps.userProfiles == nil || p.PubKey == "" {
			return out, fmt.Errorf("forbidden: an operator profile is required")
		}
		if _, err := h.deps.userProfiles.Get(p.PubKey); err != nil {
			return out, fmt.Errorf("forbidden: an operator profile is required")
		}
		var last cronRunRecord
		if len(runs) != 0 {
			last = runs[len(runs)-1]
		}
		// For jobs without a session binding, there is no run transcript to
		// authorize. Dismissal only affects the signed-in caller's preference.
		commit := func() error {
			if err := ctx.Err(); err != nil {
				return err
			}
			if ack.FailedAtMS != nil && (last.Status != "error" || last.Started != *ack.FailedAtMS) {
				out.Result = map[string]any{"acknowledgedAtMs": nil}
				return nil
			}
			ms, err := h.deps.userProfiles.AcknowledgeCronFailure(ctx, p.PubKey, id, last.Started, ack.Adopt != nil)
			if err != nil {
				return fmt.Errorf("could not save the automation dismissal")
			}
			out.Result = map[string]any{"acknowledgedAtMs": ms}
			return nil
		}
		if last.SessionKey != "" {
			err = withAccess(last.SessionKey, commit)
		} else {
			err = commit()
		}
		return out, err
	}
	var selected *cronRunRecord
	for i := range runs {
		run := &runs[i]
		if run.JobID != id || (history.RunID != nil && run.RunID != *history.RunID) || (history.RunAtMS != nil && run.Started != *history.RunAtMS) {
			continue
		}
		if selected != nil {
			return out, unavailable
		}
		selected = run
	}
	if selected == nil || selected.TranscriptID == "" || selected.SessionKey == "" || h.deps.transcriptRepo == nil {
		return out, unavailable
	}
	// The current job target must also be visible when it is explicitly named.
	currentKey := sessionMutationKeyFromParams(job.Params)
	if currentKey != "" && currentKey != selected.SessionKey {
		if err := withAccess(currentKey, ctx.Err); err != nil {
			return out, unavailable
		}
	}
	err = withAccess(selected.SessionKey, func() error {
		entries, err := h.deps.transcriptRepo.ListSessionAll(ctx, selected.TranscriptID)
		if err != nil || len(entries) == 0 {
			return unavailable
		}
		binding := historyDigest([]any{cronRunIndexKey(job), selected, entries})
		offset := 0
		if history.Cursor != nil {
			decoded, err := base64.RawURLEncoding.DecodeString(*history.Cursor)
			var parts []json.RawMessage
			var cursorBinding string
			if err != nil || json.Unmarshal(decoded, &parts) != nil || len(parts) != 2 || json.Unmarshal(parts[0], &cursorBinding) != nil || cursorBinding != binding || json.Unmarshal(parts[1], &offset) != nil || offset < 0 || offset >= len(entries) {
				return unavailable
			}
		}
		limit := 100
		if history.Limit != nil {
			limit = *history.Limit
		}
		end := offset
		messages := make([]map[string]any, 0, min(limit, len(entries)-offset))
		var bytes int
		for _, entry := range entries[offset:min(offset+limit, len(entries))] {
			if entry.SessionID != selected.TranscriptID {
				return unavailable
			}
			message := map[string]any{"role": entry.Role, "content": entry.Text, "timestamp": entry.Unix * 1000}
			raw, err := json.Marshal(message)
			if err != nil {
				return unavailable
			}
			if bytes+len(raw) > 4*1024*1024-16*1024 {
				break
			}
			bytes += len(raw) + 1
			messages = append(messages, message)
			end++
		}
		if len(messages) == 0 {
			return unavailable
		}
		result := map[string]any{"messages": messages}
		if end < len(entries) {
			c, _ := json.Marshal([]any{binding, end})
			result["nextCursor"] = base64.RawURLEncoding.EncodeToString(c)
		}
		out.Result = result
		return ctx.Err()
	})
	if err != nil {
		return nostruntime.ControlRPCResult{}, unavailable
	}
	return out, nil
}

// Manual triggers use the same runtime as scheduled executions. Arbitrary
// configured gateway methods execute with daemon authority, not caller scope.
func (h controlRPCHandler) runCronFromGateway(ctx context.Context, req methods.CronRunRequest) (nostruntime.ControlRPCResult, error) {
	p, err := authenticatedGatewayOperator(ctx)
	if err != nil {
		return nostruntime.ControlRPCResult{}, err
	}
	if !slices.Contains(p.Scopes, protocol.MethodScopeOperatorAdmin) {
		return nostruntime.ControlRPCResult{}, fmt.Errorf("forbidden: manual cron execution requires operator.admin")
	}
	if h.deps.cronJobs == nil || h.deps.docsRepo == nil {
		return nostruntime.ControlRPCResult{}, fmt.Errorf("cron runtime unavailable")
	}
	job, ok := h.deps.cronJobs.Status(req.ID)
	if !ok {
		return nostruntime.ControlRPCResult{}, fmt.Errorf("cron job not found")
	}
	controlCronExecutorMu.RLock()
	exec := controlCronExecutor
	controlCronExecutorMu.RUnlock()
	if exec == nil {
		return nostruntime.ControlRPCResult{}, fmt.Errorf("cron executor unavailable")
	}
	started := time.Now()
	emitControlWSEvent(gatewayws.EventCronTick, gatewayws.CronTickPayload{TS: started.UnixMilli(), JobID: job.ID})
	execCtx, cancel := context.WithTimeout(ctx, cfgTimeouts.CronJobExec(h.deps.configState.Get().CronCfg))
	defer cancel()
	run, err := executeRetainedCronRun(ctx, execCtx, h.deps.cronJobs, h.deps.docsRepo, h.deps.transcriptRepo, h.deps.agentJobs, job, exec)
	emitControlWSEvent(gatewayws.EventCronResult, gatewayws.CronResultPayload{TS: time.Now().UnixMilli(), JobID: job.ID, Succeeded: err == nil, DurationMS: time.Since(started).Milliseconds()})
	if err != nil {
		return nostruntime.ControlRPCResult{}, err
	}
	return nostruntime.ControlRPCResult{Result: methods.ApplyCompatResponseAliases(map[string]any{"ok": true, "run": run})}, nil
}
