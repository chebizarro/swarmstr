package main

import (
	stdctx "context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"

	"metiq/internal/agent"
	ctxengine "metiq/internal/context"
	"metiq/internal/memory"
	pluginhooks "metiq/internal/plugins/hooks"
	"metiq/internal/plugins/registry"
	"metiq/internal/store/state"
)

// admitConversation measures a full assembly before deciding to compact.
// A positive Assemble limit would clip the very history being measured.
func admitConversation(ctx stdctx.Context, engine ctxengine.Engine, sessionID, currentEntryID string, base agent.Turn, prepare func(*agent.Turn) error, compact func(ctxengine.ContextBudget) error) (agent.Turn, error) {
	if engine == nil {
		if prepare != nil {
			err := prepare(&base)
			return base, err
		}
		return base, nil
	}
	project := func(phase string) (agent.Turn, error) {
		turn := base
		assembled, err := assembleContextWithTurnSpan(ctx, engine, sessionID, 0, phase)
		if err != nil {
			return turn, err
		}
		for _, msg := range assembled.Messages {
			if msg.ID != "" && msg.ID == currentEntryID {
				continue
			}
			turn.History = append(turn.History, conversationMessageFromContext(msg))
		}
		if phase == "initial" && prepare != nil {
			if err := prepare(&turn); err != nil {
				return turn, err
			}
			base.Context = turn.Context
		}
		turn.Context = joinPromptSections(turn.Context, assembled.SystemPromptAddition)
		return turn, nil
	}
	turn, err := project("initial")
	if err != nil {
		return turn, err
	}
	budget, tokens := agent.TurnContextBudget(turn)
	if !budget.NeedsCompaction(tokens) {
		return turn, nil
	}
	if budget.FixedInputTokens > budget.InputLimit() {
		return turn, fmt.Errorf("fixed request exceeds context budget")
	}
	if err := compact(budget); err != nil {
		return turn, err
	}
	turn, err = project("after_compact")
	if err == nil && !agent.MustFitContext(turn) {
		err = fmt.Errorf("request exceeds context budget after compaction")
	}
	return turn, err
}

// compactCommittedConversation is best-effort work from one successful turn
// commit. Leave headroom for the next turn, but never compact a newer revision.
func compactCommittedConversation(ctx stdctx.Context, engine ctxengine.Engine, sessions *state.SessionStore, transcripts *state.TranscriptRepository, turn agent.Turn, revision int64, invoker *pluginhooks.HookInvoker, flush func() (sessionMemoryLifecycleOutcome, error)) (ctxengine.CompactResult, error) {
	if ctx.Err() != nil {
		return ctxengine.CompactResult{}, ctx.Err()
	}
	graph, _, _ := sessions.TranscriptGraph(turn.SessionID)
	if graph.Revision != revision {
		return ctxengine.CompactResult{}, state.ErrTranscriptRevisionConflict
	}
	projection, err := assembleContextWithTurnSpan(ctx, engine, turn.SessionID, 0, "off_turn")
	if err != nil {
		return ctxengine.CompactResult{}, err
	}
	turn.History = make([]agent.ConversationMessage, 0, len(projection.Messages))
	for _, message := range projection.Messages {
		turn.History = append(turn.History, conversationMessageFromContext(message))
	}
	budget, tokens := agent.TurnContextBudget(turn)
	if budget.WindowTokens <= 0 || budget.FixedInputTokens >= budget.InputLimit() ||
		tokens <= budget.ConversationLimit()*4/5 {
		return ctxengine.CompactResult{OK: true}, nil
	}
	return compactConversationAt(ctx, engine, sessions, transcripts, turn.SessionID, budget, invoker, false, &revision, flush)
}

// compactConversation is shared by explicit and pressure-triggered compaction.
func compactConversation(ctx stdctx.Context, engine ctxengine.Engine, cfg state.ConfigDoc, sessions *state.SessionStore, transcripts *state.TranscriptRepository, sessionID string, budget ctxengine.ContextBudget, invoker *pluginhooks.HookInvoker, forced bool) (ctxengine.CompactResult, error) {
	return compactConversationAt(ctx, engine, sessions, transcripts, sessionID, budget, invoker, forced, nil, func() (sessionMemoryLifecycleOutcome, error) {
		return ensureSessionMemoryCurrent(ctx, cfg, sessionID, sessions)
	})
}

func compactConversationAt(ctx stdctx.Context, engine ctxengine.Engine, sessions *state.SessionStore, transcripts *state.TranscriptRepository, sessionID string, budget ctxengine.ContextBudget, invoker *pluginhooks.HookInvoker, forced bool, revision *int64, flush func() (sessionMemoryLifecycleOutcome, error)) (ctxengine.CompactResult, error) {
	if _, ok := engine.(ctxengine.SessionMemoryStateCompacter); !ok || transcripts == nil || sessions == nil || strings.TrimSpace(sessionID) == "" {
		return ctxengine.CompactResult{OK: true}, nil
	}
	graph, err := transcripts.EnsureGraph(ctx, sessionID, sessionID)
	if err != nil {
		return ctxengine.CompactResult{}, err
	}
	if revision != nil && graph.Revision != *revision {
		return ctxengine.CompactResult{}, state.ErrTranscriptRevisionConflict
	}
	if graph.ActiveLeafID == "" {
		return ctxengine.CompactResult{OK: true}, nil
	}
	entries, err := transcripts.ListSessionPath(ctx, sessionID, graph.ActiveLeafID)
	if err != nil {
		return ctxengine.CompactResult{}, err
	}
	event := pluginhooks.BeforeCompactionEvent{
		BaseEvent: pluginhooks.BaseEvent{SessionID: sessionID},
		Trigger:   "manual", Reason: "context-projection", Forced: forced,
		MessageCount: len(entries), MaxTokens: budget.InputLimit(),
	}
	if forced {
		event.Trigger = "auto"
	} else if revision != nil {
		event.Trigger = "off-turn"
	}
	return runCompactionHooks(ctx, invoker, event, func(annotation string, observed *pluginhooks.AfterCompactionEvent) (ctxengine.CompactResult, error) {
		current, _, _ := sessions.TranscriptGraph(sessionID)
		if current.Revision != graph.Revision {
			return ctxengine.CompactResult{}, state.ErrTranscriptRevisionConflict
		}
		outcome, err := flush()
		if err != nil {
			return ctxengine.CompactResult{}, fmt.Errorf("flush session memory: %w", err)
		}
		boundary := sessionMemoryLastEntryID(sessions, sessionID)
		if graph.ActiveLeafID == "" || outcome.Path == "" || boundary == "" {
			return ctxengine.CompactResult{OK: true}, nil
		}
		config := ctxengine.DefaultSessionMemoryCompactConfig
		config.AdmissionBudget = &budget
		config.PreparePublication = func(summary string, coveredThrough ctxengine.Message, _ ctxengine.CompactionPlan) (func() error, error) {
			observed.CompactSummary = summary
			return prepareConversationCheckpoint(ctx, sessions, transcripts, sessionID, graph, entries, summary, coveredThrough.ID, annotation)
		}
		return compactUsingSessionMemory(ctx, engine, sessionID, outcome.Path, boundary, config)
	})
}

func preCompact(ctx stdctx.Context, invoker *pluginhooks.HookInvoker, event pluginhooks.BeforeCompactionEvent) (pluginhooks.BeforeCompactionResult, error) {
	if invoker == nil || !invoker.HasHandlers(registry.HookBeforeCompaction) {
		return pluginhooks.BeforeCompactionResult{}, ctx.Err()
	}
	result, err := invoker.EmitBeforeCompaction(ctx, event)
	if err != nil {
		log.Printf("PreCompact hook session=%s: %v", event.SessionID, err)
	}
	if result.Reject && event.Forced {
		log.Printf("PreCompact veto ignored for forced compaction session=%s", event.SessionID)
		result.Reject = false
	}
	return result, ctx.Err()
}

const compactionBlockedByHook = "compaction blocked by plugin hook"

func postCompact(ctx stdctx.Context, invoker *pluginhooks.HookInvoker, observed pluginhooks.AfterCompactionEvent) {
	if invoker != nil {
		if err := invoker.EmitAfterCompaction(ctx, observed); err != nil {
			log.Printf("PostCompact hook session=%s: %v", observed.SessionID, err)
		}
	}
}

func runCompactionHooks(ctx stdctx.Context, invoker *pluginhooks.HookInvoker, event pluginhooks.BeforeCompactionEvent, compact func(string, *pluginhooks.AfterCompactionEvent) (ctxengine.CompactResult, error)) (ctxengine.CompactResult, error) {
	decision, err := preCompact(ctx, invoker, event)
	if err != nil {
		return ctxengine.CompactResult{}, err
	}
	if decision.Reject {
		return ctxengine.CompactResult{OK: true, Reason: compactionBlockedByHook}, nil
	}
	observed := pluginhooks.AfterCompactionEvent{BaseEvent: event.BaseEvent, Trigger: event.Trigger, Reason: event.Reason}
	result, err := compact(decision.Annotation, &observed)
	if err == nil && result.OK && result.Compacted {
		observed.Compacted = true
		observed.MessageCount, observed.CompactedCount = result.KeptMessages, result.DroppedMessages
		observed.TokensBefore, observed.TokensAfter = result.TokensBefore, result.TokensAfter
		observed.Summary = result.Summary
		postCompact(ctx, invoker, observed)
	}
	return result, err
}

// The compacted prompt is a projection, not a transcript rewrite. Publish its
// covered range and recoverable checkpoint in one graph journal CAS.
func prepareConversationCheckpoint(ctx stdctx.Context, sessions *state.SessionStore, transcripts *state.TranscriptRepository, sessionID string, graph state.TranscriptGraphState, entries []state.TranscriptEntryDoc, summary, coveredThrough, annotation string) (func() error, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	current, _, _ := sessions.TranscriptGraph(sessionID)
	if current.Revision != graph.Revision {
		return nil, state.ErrTranscriptRevisionConflict
	}
	dropped := 0
	for i, entry := range entries {
		if coveredThrough != "" && entry.EntryID == coveredThrough {
			dropped = i + 1
			break
		}
	}
	if dropped == 0 {
		return nil, fmt.Errorf("compaction boundary is not on the active transcript")
	}
	checkpointID := uuid.NewString()
	snapshotID := "snapshot-" + checkpointID
	if err := transcripts.WriteSnapshot(ctx, snapshotID, sessionID, entries); err != nil {
		return nil, fmt.Errorf("write compaction snapshot: %w", err)
	}
	payload, err := json.Marshal(entries)
	if err != nil {
		return nil, err
	}
	firstKept := ""
	if dropped < len(entries) {
		firstKept = entries[dropped].EntryID
	}
	checkpoint := state.CompactionCheckpointRef{
		CheckpointID: checkpointID, SessionKey: sessionID, SessionID: sessionID,
		CreatedAt: time.Now().UnixMilli(), Reason: "context-projection", Summary: summary,
		FirstKeptEntry: firstKept, DroppedEntries: dropped, KeptEntries: len(entries) - dropped,
		SnapshotID: snapshotID, TokensVersion: 1, SnapshotBytes: int64(len(payload)),
		PreCompaction:  map[string]any{"session_id": sessionID, "leaf_id": graph.ActiveLeafID},
		PostCompaction: map[string]any{"session_id": sessionID, "leaf_id": graph.ActiveLeafID, "covered_through_entry_id": coveredThrough},
	}
	if annotation != "" {
		checkpoint.PostCompaction["annotation"] = annotation
	}
	return func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		_, err := sessions.CommitTranscriptGraph(sessionID, graph.Revision, state.TranscriptGraphMutation{ActiveLeafID: graph.ActiveLeafID, BranchHeads: graph.BranchHeads, Checkpoint: &checkpoint, CompactionDelta: 1, MemoryFlushedAt: checkpoint.CreatedAt / 1000})
		return err
	}, nil
}

func compactUsingSessionMemory(
	ctx stdctx.Context,
	engine ctxengine.Engine,
	sessionID string,
	sessionMemoryPath string,
	lastSummarizedMessageID string,
	config ctxengine.SessionMemoryCompactConfig,
) (ctxengine.CompactResult, error) {
	if engine == nil {
		return ctxengine.CompactResult{}, fmt.Errorf("no context engine active")
	}
	if strings.TrimSpace(sessionMemoryPath) == "" {
		return engine.Compact(ctx, sessionID)
	}

	// Check if the engine supports session memory compaction.
	smCompacter, ok := engine.(ctxengine.SessionMemoryCompacter)
	if !ok {
		return engine.Compact(ctx, sessionID)
	}

	// Read the session memory file.
	content, err := readSessionMemoryContent(sessionMemoryPath)
	if err != nil {
		return ctxengine.CompactResult{}, err
	}
	if isSessionMemoryEmpty(content) {
		if config.PreparePublication != nil {
			return ctxengine.CompactResult{OK: true}, nil
		}
		return engine.Compact(ctx, sessionID)
	}

	// Perform LLM-free compaction. When the session-memory runtime exposes the
	// last transcript entry included in the maintained summary, pass that as the
	// context-engine boundary so unsummarized in-memory messages are preserved.
	var cr ctxengine.CompactResult
	var compactErr error
	if stateCompacter, ok := engine.(ctxengine.SessionMemoryStateCompacter); ok && strings.TrimSpace(lastSummarizedMessageID) != "" {
		compactState := ctxengine.NewSessionMemoryCompactState()
		compactState.SetLastSummarized(sessionID, lastSummarizedMessageID)
		cr, compactErr = stateCompacter.CompactWithSessionMemoryState(ctx, sessionID, content, config, compactState)
	} else {
		cr, compactErr = smCompacter.CompactWithSessionMemory(ctx, sessionID, content, config)
	}
	return cr, compactErr
}

// readSessionMemoryContent reads and validates the session memory file at the
// given path. Returns the validated content or an error.
func readSessionMemoryContent(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	content, err := memory.ValidateSessionMemoryDocument(string(raw), memory.MaxSessionMemoryBytes)
	if err != nil {
		// Fall back to raw content if validation fails — the file may have
		// been written by an older version or manually edited.
		return strings.TrimSpace(string(raw)), nil
	}
	return content, nil
}

// isSessionMemoryEmpty checks if the session memory content is still the
// default empty template (no actual session data has been extracted yet).
func isSessionMemoryEmpty(content string) bool {
	content = strings.TrimSpace(content)
	if content == "" {
		return true
	}
	template := strings.TrimSpace(memory.DefaultSessionMemoryTemplate)
	return content == template
}

func sessionMemoryLastEntryID(sessionStore *state.SessionStore, sessionID string) string {
	if sessionStore == nil || strings.TrimSpace(sessionID) == "" {
		return ""
	}
	entry, ok := sessionStore.Get(sessionID)
	if !ok {
		return ""
	}
	return strings.TrimSpace(entry.SessionMemoryLastEntryID)
}
