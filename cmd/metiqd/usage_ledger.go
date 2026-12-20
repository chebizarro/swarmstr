package main

import (
	"context"
	"log"
	"time"

	"metiq/internal/agent"
	"metiq/internal/store/state"
)

func recordTerminalUsage(ctx context.Context, repo *state.TranscriptRepository, sessionID, turnID string, at time.Time, result agent.TurnResult, turnErr error, usage *agent.UsageRecorder) {
	attempts := usage.Attempts()
	if len(attempts) == 0 {
		return
	}
	if repo == nil {
		log.Printf("session accounting unavailable session=%s turn=%s: no transcript repository", sessionID, turnID)
		return
	}
	meta, _ := agent.BuildTurnResultMetadata(result, turnErr)
	// Cancellation stops inference, not the recording of usage already incurred.
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := repo.RecordTerminalUsage(writeCtx, state.TerminalUsage{
		SessionID: sessionID, TurnID: turnID, Unix: at.Unix(),
		Outcome: string(meta.Outcome), StopReason: string(meta.StopReason), Attempts: attempts,
	}); err != nil {
		log.Printf("session accounting unavailable session=%s turn=%s: %v", sessionID, turnID, err)
	}
}

func runTurnWithPlanningUsage(ctx context.Context, repo *state.TranscriptRepository, rt agent.Runtime, enabled bool, turn agent.Turn, turnID string) (agent.TurnResult, error) {
	usage := &agent.UsageRecorder{}
	ctx = agent.WithUsageRecorder(ctx, usage)
	result, _, err := runTurnWithPlanningContinuation(enabled, turn, func(t agent.Turn) (agent.TurnResult, error) {
		return processTurnWithChatOutput(ctx, rt, t, nil)
	})
	recordTerminalUsage(ctx, repo, turn.SessionID, turnID, time.Now(), result, err, usage)
	return result, err
}

func projectTerminalUsage(row state.TerminalUsage, record durableTurnUsage) durableTurnUsage {
	record.TurnID, record.Attempts = row.TurnID, row.Attempts
	record.Outcome, record.StopReason = row.Outcome, row.StopReason
	record.InputTokens, record.OutputTokens, record.CacheReadTokens, record.CacheCreationToken = 0, 0, 0, 0
	for _, attempt := range row.Attempts {
		record.InputTokens += usageCount(attempt.InputTokens)
		record.OutputTokens += usageCount(attempt.OutputTokens)
		record.CacheReadTokens += usageCount(attempt.CacheReadTokens)
		record.CacheCreationToken += usageCount(attempt.CacheCreationTokens)
	}
	record.TotalTokens = record.InputTokens + record.OutputTokens + record.CacheReadTokens + record.CacheCreationToken
	return record
}

func usageCount(n *int64) int64 {
	if n == nil {
		return 0
	}
	return *n
}
