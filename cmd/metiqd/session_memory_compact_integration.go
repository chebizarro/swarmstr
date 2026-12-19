package main

import (
	stdctx "context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"

	"metiq/internal/agent"
	ctxengine "metiq/internal/context"
	"metiq/internal/memory"
	"metiq/internal/store/state"
)

// admitConversation measures a full assembly before deciding to compact.
// A positive Assemble limit would clip the very history being measured.
func admitConversation(ctx stdctx.Context, engine ctxengine.Engine, sessionID, currentEntryID string, base agent.Turn, compact func(ctxengine.ContextBudget) error) (agent.Turn, error) {
	project := func(phase string) (agent.Turn, error) {
		turn := base
		assembled, err := assembleContextWithTurnSpan(ctx, engine, sessionID, 0, phase)
		if err != nil {
			return turn, err
		}
		turn.Context = joinPromptSections(turn.Context, assembled.SystemPromptAddition)
		for _, msg := range assembled.Messages {
			if msg.ID != "" && msg.ID == currentEntryID {
				continue
			}
			turn.History = append(turn.History, conversationMessageFromContext(msg))
		}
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

// compactConversation is shared by explicit and pressure-triggered compaction.
func compactConversation(ctx stdctx.Context, engine ctxengine.Engine, cfg state.ConfigDoc, sessions *state.SessionStore, transcripts *state.TranscriptRepository, sessionID string, budget ctxengine.ContextBudget) (ctxengine.CompactResult, error) {
	if _, ok := engine.(ctxengine.SessionMemoryStateCompacter); !ok {
		return ctxengine.CompactResult{OK: true}, nil
	}
	graph, err := transcripts.EnsureGraph(ctx, sessionID, sessionID)
	if err != nil {
		return ctxengine.CompactResult{}, err
	}
	outcome, err := ensureSessionMemoryCurrent(ctx, cfg, sessionID, sessions)
	if err != nil {
		return ctxengine.CompactResult{}, fmt.Errorf("flush session memory: %w", err)
	}
	boundary := sessionMemoryLastEntryID(sessions, sessionID)
	if graph.ActiveLeafID == "" || outcome.Path == "" || boundary == "" {
		return ctxengine.CompactResult{OK: true}, nil
	}
	entries, err := transcripts.ListSessionPath(ctx, sessionID, graph.ActiveLeafID)
	if err != nil {
		return ctxengine.CompactResult{}, err
	}
	config := ctxengine.DefaultSessionMemoryCompactConfig
	config.AdmissionBudget = &budget
	config.PreparePublication = func(summary string, coveredThrough ctxengine.Message, _ ctxengine.CompactionPlan) (func() error, error) {
		return prepareConversationCheckpoint(ctx, sessions, transcripts, sessionID, graph, entries, summary, coveredThrough.ID)
	}
	return compactUsingSessionMemory(ctx, engine, sessionID, outcome.Path, boundary, config)
}

// The compacted prompt is a projection, not a transcript rewrite. Publish its
// covered range and recoverable checkpoint in one graph journal CAS.
func prepareConversationCheckpoint(ctx stdctx.Context, sessions *state.SessionStore, transcripts *state.TranscriptRepository, sessionID string, graph state.TranscriptGraphState, entries []state.TranscriptEntryDoc, summary, coveredThrough string) (func() error, error) {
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
	if strings.TrimSpace(content) == "" {
		return engine.Compact(ctx, sessionID)
	}

	// Check if the session memory is still just the empty template.
	if isSessionMemoryEmpty(content) {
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
