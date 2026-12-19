package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	"metiq/internal/gateway/methods"
	"metiq/internal/store/state"
)

type cronExecutor func(context.Context, string, json.RawMessage) (any, error)

func cronRunIndexKey(job cronJobRecord) string {
	return historyDigest([]string{job.ID, job.Generation, strconv.FormatInt(job.Created, 10)})
}

func readCronRunIndex(ctx context.Context, repo *state.DocsRepository, job cronJobRecord) ([]cronRunRecord, error) {
	raw, err := repo.GetCronRunIndex(ctx, cronRunIndexKey(job))
	if err != nil || len(raw) == 0 {
		return nil, err
	}
	var runs []cronRunRecord
	err = json.Unmarshal(raw, &runs)
	return runs, err
}

func (r *cronRegistry) retainRun(ctx context.Context, repo *state.DocsRepository, job cronJobRecord, run cronRunRecord) error {
	r.persistMu.Lock()
	defer r.persistMu.Unlock()
	current, ok := r.Status(job.ID)
	if !ok || cronRunIndexKey(current) != cronRunIndexKey(job) {
		return fmt.Errorf("cron job changed during execution")
	}
	runs, err := readCronRunIndex(ctx, repo, job)
	if err != nil {
		return err
	}
	for _, old := range runs {
		if old.RunID == run.RunID {
			return nil
		}
	}
	runs = append(runs, run)
	// Keep Nostr state documents bounded; transcript text lives outside the index.
	const retainedRuns = 50
	runs = runs[max(0, len(runs)-retainedRuns):]
	raw, err := json.Marshal(runs)
	if err != nil {
		return err
	}
	if err = repo.PutCronRunIndex(ctx, cronRunIndexKey(job), raw); err != nil {
		return err
	}
	r.mu.Lock()
	r.runsByID[job.ID] = runs
	r.mu.Unlock()
	return nil
}

// executeRetainedCronRun reports the actual terminal outcome of an agent job,
// not the acceptance of its RPC. Other gateway methods do not produce chat.
func executeRetainedCronRun(ctx, execCtx context.Context, reg *cronRegistry, repo *state.DocsRepository, transcripts *state.TranscriptRepository, jobs *agentJobRegistry, job cronJobRecord, exec cronExecutor) (cronRunRecord, error) {
	if reg == nil || repo == nil || exec == nil {
		return cronRunRecord{}, fmt.Errorf("cron execution dependencies unavailable")
	}
	start := time.Now()
	run := cronRunRecord{RunID: fmt.Sprintf("cron-run-%d", start.UnixNano()), JobID: job.ID, Started: start.UnixMilli(), Status: "ok"}
	// Capture the target even when execution fails before accepting the agent.
	var req methods.AgentRequest
	if job.Method == methods.MethodAgent {
		if parsed, err := methods.DecodeAgentParams(job.Params); err == nil {
			if normalized, err := parsed.Normalize(); err == nil {
				req = normalized
				run.SessionKey = req.SessionID
			}
		}
	}
	result, runErr := exec(execCtx, job.Method, job.Params)
	var agentResult agentJobSnapshot
	if job.Method == methods.MethodAgent && runErr == nil {
		fields, _ := result.(map[string]any)
		id, _ := fields["run_id"].(string)
		var ok bool
		agentResult, ok = jobs.awaitTerminal(execCtx, id)
		if !ok || agentResult.Status == "pending" {
			runErr = fmt.Errorf("cron agent completion unavailable")
		} else {
			run.SessionKey = agentResult.SessionID
			if agentResult.Err != "" || agentResult.Status != "ok" {
				runErr = fmt.Errorf("cron agent run failed")
			}
		}
	}
	if runErr != nil {
		run.Status = "error"
	}
	run.Finished = time.Now().UnixMilli()
	var transcriptErr error
	if agentResult.RunID != "" && agentResult.Status != "pending" && transcripts != nil && req.Message != "" {
		// The artifact has its own storage ID; no other runs sharing the source
		// session can join this history page, even if their timestamps coincide.
		physical := "cron-history:" + run.RunID
		_, transcriptErr = transcripts.PutEntry(ctx, state.TranscriptEntryDoc{SessionID: physical, EntryID: "input", Role: "user", Text: req.Message, Unix: start.Unix()})
		if transcriptErr == nil && agentResult.Result != "" {
			_, transcriptErr = transcripts.PutEntry(ctx, state.TranscriptEntryDoc{SessionID: physical, EntryID: "output", ParentEntryID: "input", Role: "assistant", Text: agentResult.Result, Unix: time.UnixMilli(run.Finished).Unix()})
		}
		if transcriptErr == nil {
			run.TranscriptID = physical
		}
	}
	if err := reg.retainRun(ctx, repo, job, run); err != nil {
		return run, fmt.Errorf("persist cron run: %w", err)
	}
	if transcriptErr != nil {
		return run, fmt.Errorf("persist cron transcript: %w", transcriptErr)
	}
	return run, runErr
}

// awaitTerminal observes the existing one-shot completion publication. The
// context is a failure watchdog, never an indicator of successful completion.
func (r *agentJobRegistry) awaitTerminal(ctx context.Context, id string) (agentJobSnapshot, bool) {
	if r == nil || id == "" {
		return agentJobSnapshot{}, false
	}
	r.mu.Lock()
	job := r.jobs[id]
	r.mu.Unlock()
	if job == nil {
		return agentJobSnapshot{}, false
	}
	select {
	case <-ctx.Done():
		return agentJobSnapshot{}, false
	case <-job.done:
		job.mu.Lock()
		defer job.mu.Unlock()
		return job.snapshot, true
	}
}
