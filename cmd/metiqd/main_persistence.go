package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/fnv"
	"log"
	"strings"
	"sync"
	"time"

	"metiq/internal/agent"
	"metiq/internal/autoreply"
	ctxengine "metiq/internal/context"
	"metiq/internal/gateway/channels"
	nostruntime "metiq/internal/nostr/runtime"
	"metiq/internal/sandbox"
	"metiq/internal/store/state"
)

// ---------------------------------------------------------------------------
// Inbound / outbound persistence
// ---------------------------------------------------------------------------

func persistInbound(
	ctx context.Context,
	docsRepo *state.DocsRepository,
	transcriptRepo *state.TranscriptRepository,
	sessionID string,
	msg nostruntime.InboundDM,
) error {
	now := time.Now().Unix()
	if err := updateSessionDoc(ctx, docsRepo, sessionID, msg.FromPubKey, func(session *state.SessionDoc) error {
		if msg.CreatedAt > 0 {
			session.LastInboundAt = msg.CreatedAt
		} else {
			session.LastInboundAt = now
		}
		return nil
	}); err != nil {
		return err
	}

	kind := int(msg.Kind)
	if kind == 0 && strings.EqualFold(strings.TrimSpace(msg.Scheme), "nip04") {
		kind = 4
	}
	meta := map[string]any{"relay": msg.RelayURL}
	if strings.TrimSpace(msg.Scheme) != "" {
		meta["nostr_event_id"] = msg.EventID
		meta["nostr_pubkey"] = msg.FromPubKey
		meta["nostr_kind"] = kind
		meta["nostr_transport"] = strings.ToLower(strings.TrimSpace(msg.Scheme))
		meta["nostr_relays"] = []string{msg.RelayURL}
		meta["nostr_recipients"] = append([]string(nil), msg.Recipients...)
	}
	_, err := transcriptRepo.PutEntry(ctx, state.TranscriptEntryDoc{
		Version:   1,
		SessionID: sessionID,
		EntryID:   msg.EventID,
		Role:      "user",
		Text:      msg.Text,
		Unix:      msg.CreatedAt,
		Meta:      meta,
	})
	return err
}

func persistInboundRoom(
	ctx context.Context,
	transcriptRepo *state.TranscriptRepository,
	sessionID string,
	msg channels.InboundMessage,
) {
	if transcriptRepo == nil {
		return
	}
	meta := map[string]any{
		"nostr_event_id":  msg.EventID,
		"nostr_pubkey":    msg.FromPubKey,
		"nostr_transport": string(msg.Protocol),
		"nostr_relays":    []string{msg.Relay},
		"relay":           msg.Relay,
	}
	if _, err := transcriptRepo.PutEntry(ctx, state.TranscriptEntryDoc{
		Version:   1,
		SessionID: sessionID,
		EntryID:   msg.EventID,
		Role:      "user",
		Text:      msg.Text,
		Unix:      msg.CreatedAt,
		Meta:      meta,
	}); err != nil {
		log.Printf("persist inbound room entry failed session=%s event=%s err=%v", sessionID, msg.EventID, err)
	}
}

func persistAssistant(
	ctx context.Context,
	docsRepo *state.DocsRepository,
	transcriptRepo *state.TranscriptRepository,
	sessionID string,
	reply string,
	requestEventID string,
) (string, error) {
	now := time.Now().Unix()
	if err := updateSessionDoc(ctx, docsRepo, sessionID, sessionID, func(session *state.SessionDoc) error {
		session.LastReplyAt = now
		return nil
	}); err != nil {
		return "", err
	}

	entryID := fmt.Sprintf("reply:%d:%s", now, requestEventID)
	_, err := transcriptRepo.PutEntry(ctx, state.TranscriptEntryDoc{
		Version:   1,
		SessionID: sessionID,
		EntryID:   entryID,
		Role:      "assistant",
		Text:      reply,
		Unix:      now,
		Meta: map[string]any{
			"reply_to_event_id": requestEventID,
		},
	})
	return entryID, err
}

type nostrPublication struct {
	EventID    string
	Relays     []string
	Kind       int
	PubKey     string
	Transport  string
	Recipients []string
}

func attachNostrPublication(ctx context.Context, repo *state.TranscriptRepository, sessionID, entryID string, publication nostrPublication) error {
	if repo == nil || strings.TrimSpace(entryID) == "" || strings.TrimSpace(publication.EventID) == "" {
		return nil
	}
	entry, err := repo.GetEntry(ctx, sessionID, entryID)
	if err != nil {
		return err
	}
	meta := make(map[string]any, len(entry.Meta)+6)
	for key, value := range entry.Meta {
		meta[key] = value
	}
	meta["nostr_event_id"] = strings.TrimSpace(publication.EventID)
	meta["nostr_relays"] = append([]string(nil), publication.Relays...)
	meta["nostr_kind"] = publication.Kind
	meta["nostr_pubkey"] = strings.TrimSpace(publication.PubKey)
	meta["nostr_transport"] = strings.ToLower(strings.TrimSpace(publication.Transport))
	meta["nostr_recipients"] = append([]string(nil), publication.Recipients...)
	entry.Meta = meta
	_, err = repo.ReplaceEntry(ctx, entry)
	return err
}

func attachNostrPublicationToLastAssistant(ctx context.Context, repo *state.TranscriptRepository, sessionID string, entryIDs []string, delta []agent.ConversationMessage, publication nostrPublication) error {
	for i := len(delta) - 1; i >= 0; i-- {
		if i < len(entryIDs) && strings.EqualFold(strings.TrimSpace(delta[i].Role), "assistant") && strings.TrimSpace(delta[i].Content) != "" {
			return attachNostrPublication(ctx, repo, sessionID, entryIDs[i], publication)
		}
	}
	return nil
}

func persistAndIngestInlineChannelSteering(
	ctx context.Context,
	docsRepo *state.DocsRepository,
	transcriptRepo *state.TranscriptRepository,
	contextEngine ctxengine.Engine,
	sessionID string,
	fallbackChannelID string,
	fallbackThreadID string,
	fallbackSenderID string,
	items []autoreply.SteeringMessage,
) {
	if len(items) == 0 {
		return
	}
	fallbackChannelID = strings.TrimSpace(fallbackChannelID)
	fallbackThreadID = strings.TrimSpace(fallbackThreadID)
	fallbackSenderID = strings.TrimSpace(fallbackSenderID)
	for i, steered := range items {
		if strings.ToLower(strings.TrimSpace(steered.Source)) != "channel" {
			continue
		}
		createdAt := steered.CreatedAt
		if createdAt <= 0 {
			createdAt = time.Now().Unix()
		}
		senderID := strings.TrimSpace(steered.SenderID)
		if senderID == "" {
			senderID = fallbackSenderID
		}
		channelID := strings.TrimSpace(steered.ChannelID)
		if channelID == "" {
			channelID = fallbackChannelID
		}
		threadID := strings.TrimSpace(steered.ThreadID)
		if threadID == "" {
			threadID = fallbackThreadID
		}
		entryID := strings.TrimSpace(steered.EventID)
		if entryID == "" {
			entryID = synthesizeInlineChannelSteeringEventID(channelID, threadID, senderID, steered.Text, createdAt, steered.EnqueuedAt, i)
		}

		if docsRepo != nil {
			peer := senderID
			if peer == "" {
				peer = sessionID
			}
			if err := updateSessionDoc(ctx, docsRepo, sessionID, peer, func(session *state.SessionDoc) error {
				if createdAt > session.LastInboundAt {
					session.LastInboundAt = createdAt
				}
				return nil
			}); err != nil {
				log.Printf("persist inline channel steering session update failed session=%s event=%s err=%v", sessionID, entryID, err)
			}
		}

		meta := map[string]any{
			"source":          "channel",
			"inline_steering": true,
		}
		if channelID != "" {
			meta["channel_id"] = channelID
		}
		if threadID != "" {
			meta["thread_id"] = threadID
		}
		if senderID != "" {
			meta["sender_id"] = senderID
		}
		if steered.EventID != "" {
			meta["event_id"] = steered.EventID
		}
		if transcriptRepo != nil {
			if _, err := transcriptRepo.PutEntry(ctx, state.TranscriptEntryDoc{
				Version:   1,
				SessionID: sessionID,
				EntryID:   entryID,
				Role:      "user",
				Text:      steered.Text,
				Unix:      createdAt,
				Meta:      meta,
			}); err != nil {
				log.Printf("persist inline channel steering failed session=%s event=%s err=%v", sessionID, entryID, err)
			}
		}
		if contextEngine != nil {
			content := formatInlineChannelSteeringForContext(steered.Text, channelID, threadID, senderID)
			if _, ingErr := contextEngine.Ingest(ctx, sessionID, ctxengine.Message{Role: "user", Content: content, ID: entryID, Unix: createdAt}); ingErr != nil {
				log.Printf("context engine ingest inline channel steering session=%s event=%s err=%v", sessionID, entryID, ingErr)
			}
		}
	}
}

func synthesizeInlineChannelSteeringEventID(channelID, threadID, senderID, text string, createdAt int64, enqueuedAt time.Time, drainIndex int) string {
	seed := fmt.Sprintf("channel-steering\x00%s\x00%s\x00%s\x00%d\x00%d\x00%d\x00%s",
		strings.TrimSpace(channelID),
		strings.TrimSpace(threadID),
		strings.TrimSpace(senderID),
		createdAt,
		enqueuedAt.UnixNano(),
		drainIndex,
		strings.TrimSpace(text),
	)
	sum := sha256.Sum256([]byte(seed))
	return "auto:channel-steering:" + hex.EncodeToString(sum[:])
}

func formatInlineChannelSteeringForContext(text, channelID, threadID, senderID string) string {
	var parts []string
	if senderID = strings.TrimSpace(senderID); senderID != "" {
		parts = append(parts, "from "+senderID)
	}
	if channelID = strings.TrimSpace(channelID); channelID != "" {
		parts = append(parts, "channel "+channelID)
	}
	if threadID = strings.TrimSpace(threadID); threadID != "" {
		parts = append(parts, "thread "+threadID)
	}
	header := "[Additional channel input received while you were working]"
	if len(parts) > 0 {
		header = "[Additional channel input " + strings.Join(parts, ", ") + " while you were working]"
	}
	return header + "\n" + strings.TrimSpace(text)
}

// ---------------------------------------------------------------------------
// Event ID synthesis
// ---------------------------------------------------------------------------

func synthesizeInboundEventID(fromPubKey, text string, createdAt int64) string {
	seed := fmt.Sprintf("%s\x00%d\x00%s", strings.TrimSpace(fromPubKey), createdAt, strings.TrimSpace(text))
	sum := sha256.Sum256([]byte(seed))
	return "auto:" + hex.EncodeToString(sum[:])
}

func nostrWatchDeliveryMeta(name string, event map[string]any) (string, int64) {
	createdAt := time.Now().Unix()
	sourceID := ""
	if rawID, ok := event["id"].(string); ok {
		sourceID = strings.TrimSpace(rawID)
	}
	switch v := event["created_at"].(type) {
	case int64:
		if v > 0 {
			createdAt = v
		}
	case int:
		if v > 0 {
			createdAt = int64(v)
		}
	case float64:
		if v > 0 {
			createdAt = int64(v)
		}
	}
	if sourceID == "" {
		return synthesizeInboundEventID("watch:"+strings.TrimSpace(name), fmt.Sprintf("%v", event), createdAt), createdAt
	}
	return "watch:" + strings.TrimSpace(name) + ":" + sourceID, createdAt
}

// ---------------------------------------------------------------------------
// Turn history persistence + context engine ingestion
// ---------------------------------------------------------------------------

// deferredPostTurnPersistenceEnabled gates WI-3's non-crash-critical
// persistence split. Synchronous journaling remains the default unless config
// sets Extra["durability"]["deferred_post_turn"] = true.
func deferredPostTurnPersistenceEnabled(cfg state.ConfigDoc) bool {
	if extra, ok := cfg.Extra["durability"].(map[string]any); ok {
		if enabled, ok := extra["deferred_post_turn"].(bool); ok {
			return enabled
		}
	}
	return false
}

type deferredTurnSessionPersistence struct {
	TaskState        *state.TaskState
	MemoryRecallTurn string
	MemoryRecall     *state.MemoryRecallSample
	SurfacedMemory   map[string]string
	TurnTelemetry    agent.TurnTelemetry
	HasTelemetry     bool
	Usage            agent.TurnUsage
}

func applyDeferredTurnSessionPersistence(sessionStore *state.SessionStore, sessionID string, batch deferredTurnSessionPersistence) {
	if sessionStore == nil || strings.TrimSpace(sessionID) == "" {
		return
	}
	var turnTelemetry *state.TurnTelemetry
	if batch.HasTelemetry {
		turnTelemetry = &state.TurnTelemetry{
			TurnID:         batch.TurnTelemetry.TurnID,
			TaskID:         batch.TurnTelemetry.Trace.TaskID,
			RunID:          batch.TurnTelemetry.Trace.RunID,
			ParentTaskID:   batch.TurnTelemetry.Trace.ParentTaskID,
			ParentRunID:    batch.TurnTelemetry.Trace.ParentRunID,
			StartedAtMS:    batch.TurnTelemetry.StartedAtMS,
			EndedAtMS:      batch.TurnTelemetry.EndedAtMS,
			DurationMS:     batch.TurnTelemetry.DurationMS,
			Outcome:        string(batch.TurnTelemetry.Outcome),
			StopReason:     string(batch.TurnTelemetry.StopReason),
			LoopBlocked:    batch.TurnTelemetry.LoopBlocked,
			Error:          batch.TurnTelemetry.Error,
			FallbackUsed:   batch.TurnTelemetry.FallbackUsed,
			FallbackFrom:   batch.TurnTelemetry.FallbackFrom,
			FallbackTo:     batch.TurnTelemetry.FallbackTo,
			FallbackReason: batch.TurnTelemetry.FallbackReason,
			InputTokens:    batch.TurnTelemetry.Usage.InputTokens,
			OutputTokens:   batch.TurnTelemetry.Usage.OutputTokens,
		}
	}
	if err := sessionStore.ApplyDeferredTurnPersistence(sessionID, state.DeferredTurnPersistence{
		TaskState:        batch.TaskState,
		MemoryRecallTurn: batch.MemoryRecallTurn,
		MemoryRecall:     batch.MemoryRecall,
		SurfacedMemory:   batch.SurfacedMemory,
		TurnTelemetry:    turnTelemetry,
		InputTokens:      batch.Usage.InputTokens,
		OutputTokens:     batch.Usage.OutputTokens,
		CacheReadTokens:  batch.Usage.CacheReadTokens,
		CacheWriteTokens: batch.Usage.CacheCreationTokens,
	}); err != nil {
		log.Printf("deferred session persistence failed session=%s: %v", sessionID, err)
	}
}

func buildDeferredTaskState(sessionStore *state.SessionStore, sessionID string, traces []agent.ToolTrace, delta []agent.ConversationMessage, turnFailed bool) *state.TaskState {
	if sessionStore == nil || strings.TrimSpace(sessionID) == "" || (len(traces) == 0 && !turnFailed) {
		return nil
	}
	entry := sessionStore.GetOrNew(sessionID)
	ts := entry.TaskState
	if ts == nil {
		ts = &state.TaskState{}
	} else {
		copy := *ts
		copy.Decisions = append([]string(nil), ts.Decisions...)
		copy.Constraints = append([]string(nil), ts.Constraints...)
		copy.OpenQuestions = append([]string(nil), ts.OpenQuestions...)
		copy.ArtifactRefs = append([]string(nil), ts.ArtifactRefs...)
		ts = &copy
	}
	now := time.Now().Unix()
	toolNames := uniqueToolNames(traces)
	if turnFailed {
		ts.CurrentStage = truncateField(fmt.Sprintf("failed turn (tools: %s)", strings.Join(toolNames, ", ")))
	} else if len(toolNames) > 0 {
		ts.CurrentStage = truncateField(fmt.Sprintf("completed turn using %s", strings.Join(toolNames, ", ")))
	}
	for _, t := range traces {
		if t.Error == "" {
			continue
		}
		errText := t.Error
		if len(errText) > 200 {
			errText = errText[:200]
		}
		ts.Constraints = state.AppendCapped(ts.Constraints, fmt.Sprintf("%s: %s", t.Call.Name, errText), state.TaskStateMaxListItems)
	}
	for _, t := range traces {
		if t.Error != "" {
			continue
		}
		if ref := extractArtifactRef(t); ref != "" {
			ts.ArtifactRefs = state.AppendCapped(ts.ArtifactRefs, ref, state.TaskStateMaxListItems)
		}
	}
	if snippet := distillAssistantSnippet(delta, 200); snippet != "" {
		ts.NextAction = truncateField(snippet)
		ts.HandoffNote = truncateField(snippet)
	}
	if ts.Brief == "" {
		if userText := extractFirstUserText(delta); userText != "" {
			ts.Brief = truncateField(userText)
		}
	}
	ts.UpdatedAt = now
	return ts
}

// persistAndIngestTurnHistory writes the ordered HistoryDelta from a completed
// (or partially completed) turn into both the transcript store and context
// engine. This makes tool interactions visible to future turns.
func persistAndIngestTurnHistory(
	ctx context.Context,
	transcriptRepo *state.TranscriptRepository,
	contextEngine ctxengine.Engine,
	sessionID string,
	requestEventID string,
	delta []agent.ConversationMessage,
	turnResultMeta *agent.TurnResultMetadata,
) []string {
	entryIDs, _ := persistCommittedTurnHistory(ctx, transcriptRepo, contextEngine, sessionID, requestEventID, delta, turnResultMeta)
	return entryIDs
}

func persistCommittedTurnHistory(ctx context.Context, transcriptRepo *state.TranscriptRepository, contextEngine ctxengine.Engine, sessionID, requestEventID string, delta []agent.ConversationMessage, turnResultMeta *agent.TurnResultMetadata) ([]string, bool) {
	if len(delta) == 0 {
		return nil, false
	}
	committed := transcriptRepo != nil && contextEngine != nil
	// Guard against empty requestEventID — generate a fallback to prevent
	// colliding entry IDs across turns.
	if requestEventID == "" {
		requestEventID = fmt.Sprintf("anon:%d", time.Now().UnixNano())
	}
	nowUnix := time.Now().Unix()
	persistedTurnResultMeta := transcriptTurnResultMeta(turnResultMeta)
	entryIDs := make([]string, 0, len(delta))
	for i, m := range delta {
		// Build a deterministic entry ID.
		entryID := strings.TrimSpace(m.ID)
		if entryID == "" {
			switch {
			case m.Role == "assistant" && len(m.ToolCalls) > 0:
				entryID = fmt.Sprintf("turn:%s:toolcall:%d", requestEventID, i)
			case m.Role == "tool" && m.ToolCallID != "":
				entryID = fmt.Sprintf("turn:%s:tool:%s", requestEventID, m.ToolCallID)
			case m.Role == "assistant":
				entryID = fmt.Sprintf("turn:%s:assistant:%d", requestEventID, i)
			default:
				entryID = fmt.Sprintf("turn:%s:msg:%d", requestEventID, i)
			}
		}

		entryIDs = append(entryIDs, entryID)

		// Build transcript metadata.
		meta := map[string]any{"request_event_id": requestEventID}
		if persistedTurnResultMeta != nil && i == len(delta)-1 {
			meta["turn_result"] = persistedTurnResultMeta
		}
		if len(m.ToolCalls) > 0 {
			meta["message_kind"] = "tool_call"
			tcRefs := make([]map[string]any, len(m.ToolCalls))
			for j, tc := range m.ToolCalls {
				tcRefs[j] = map[string]any{"id": tc.ID, "name": tc.Name}
				if tc.ArgsJSON != "" {
					tcRefs[j]["args_json"] = tc.ArgsJSON
				}
			}
			meta["tool_calls"] = tcRefs
		}
		if m.ToolCallID != "" {
			meta["message_kind"] = "tool_result"
			meta["tool_call_id"] = m.ToolCallID
		}

		entryUnix := m.Unix
		if entryUnix == 0 {
			entryUnix = nowUnix
		}

		// Persist to transcript store.
		if transcriptRepo != nil {
			// Tool-call messages carry data in ToolCalls, not Content.
			// Synthesize a human-readable text so the guardrail doesn't
			// reject the entry with "text is required".
			entryText := m.Content
			if entryText == "" && len(m.ToolCalls) > 0 {
				names := make([]string, len(m.ToolCalls))
				for j, tc := range m.ToolCalls {
					names[j] = tc.Name
				}
				entryText = fmt.Sprintf("[tool_call: %s]", strings.Join(names, ", "))
			}
			if _, err := transcriptRepo.PutEntry(ctx, state.TranscriptEntryDoc{
				Version:   1,
				SessionID: sessionID,
				EntryID:   entryID,
				Role:      m.Role,
				Text:      entryText,
				Unix:      entryUnix,
				Meta:      meta,
			}); err != nil {
				committed = false
				log.Printf("persist turn history entry=%s err=%v", entryID, err)
			}
		}

		// Ingest into context engine.
		if contextEngine != nil {
			ctxMsg := ctxengine.Message{
				Role:       m.Role,
				Content:    m.Content,
				ToolCallID: m.ToolCallID,
				ID:         entryID,
				Unix:       entryUnix,
			}
			// Convert tool call refs to context engine format.
			for _, tc := range m.ToolCalls {
				ctxMsg.ToolCalls = append(ctxMsg.ToolCalls, ctxengine.ToolCallRef{
					ID:       tc.ID,
					Name:     tc.Name,
					ArgsJSON: tc.ArgsJSON,
				})
			}
			if _, err := contextEngine.Ingest(ctx, sessionID, ctxMsg); err != nil {
				committed = false
				log.Printf("context engine ingest turn history session=%s entry=%s err=%v", sessionID, entryID, err)
			}
		}
	}
	return entryIDs, committed
}

func transcriptTurnResultMeta(meta *agent.TurnResultMetadata) map[string]any {
	if meta == nil {
		return nil
	}
	out := map[string]any{}
	if meta.Outcome != "" {
		out["outcome"] = string(meta.Outcome)
	}
	if meta.StopReason != "" {
		out["stop_reason"] = string(meta.StopReason)
	}
	usage := map[string]any{}
	if meta.Usage.InputTokens > 0 {
		usage["input_tokens"] = meta.Usage.InputTokens
	}
	if meta.Usage.OutputTokens > 0 {
		usage["output_tokens"] = meta.Usage.OutputTokens
	}
	if meta.Usage.CacheReadTokens > 0 {
		usage["cache_read_tokens"] = meta.Usage.CacheReadTokens
	}
	if meta.Usage.CacheCreationTokens > 0 {
		usage["cache_creation_tokens"] = meta.Usage.CacheCreationTokens
	}
	if len(usage) > 0 {
		out["usage"] = usage
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// ---------------------------------------------------------------------------
// Pending turn helpers
// ---------------------------------------------------------------------------

func pendingTurnCreatedAt(pt autoreply.PendingTurn) int64 {
	if pt.CreatedAt > 0 {
		return pt.CreatedAt
	}
	if !pt.EnqueuedAt.IsZero() {
		return pt.EnqueuedAt.Unix()
	}
	return 0
}

func pendingTurnsShareExecutionContext(pending []autoreply.PendingTurn) bool {
	if len(pending) < 2 {
		return true
	}
	first := pending[0]
	for _, pt := range pending[1:] {
		if strings.TrimSpace(pt.SenderID) != strings.TrimSpace(first.SenderID) {
			return false
		}
		if defaultAgentID(pt.AgentID) != defaultAgentID(first.AgentID) {
			return false
		}
		if strings.TrimSpace(strings.ToLower(pt.ToolProfile)) != strings.TrimSpace(strings.ToLower(first.ToolProfile)) {
			return false
		}
		if len(pt.EnabledTools) != len(first.EnabledTools) {
			return false
		}
		for i := range pt.EnabledTools {
			if strings.TrimSpace(pt.EnabledTools[i]) != strings.TrimSpace(first.EnabledTools[i]) {
				return false
			}
		}
	}
	return true
}

// ---------------------------------------------------------------------------
// Session turn handoff / event dedup registries
// ---------------------------------------------------------------------------

const (
	sessionTurnHandoffTTL = 30 * time.Minute
	eventInFlightTTL      = 30 * time.Minute
)

type sessionTurnHandoffToken struct {
	ID         uint64
	ReservedAt time.Time
}

type sessionTurnHandoffRegistry struct {
	mu     sync.Mutex
	nextID uint64
	tokens map[string]sessionTurnHandoffToken
}

func newSessionTurnHandoffRegistry() *sessionTurnHandoffRegistry {
	return &sessionTurnHandoffRegistry{tokens: map[string]sessionTurnHandoffToken{}}
}

func (r *sessionTurnHandoffRegistry) Reserve(sessionID string) uint64 {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cleanupLocked(time.Now())
	r.nextID++
	r.tokens[sessionID] = sessionTurnHandoffToken{ID: r.nextID, ReservedAt: time.Now()}
	return r.nextID
}

func (r *sessionTurnHandoffRegistry) Has(sessionID string) bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cleanupLocked(time.Now())
	_, ok := r.tokens[sessionID]
	return ok
}

func (r *sessionTurnHandoffRegistry) ConsumeIfMatch(sessionID string, token uint64) bool {
	if r == nil || token == 0 {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cleanupLocked(time.Now())
	if current, ok := r.tokens[sessionID]; ok && current.ID == token {
		delete(r.tokens, sessionID)
		return true
	}
	return false
}

func (r *sessionTurnHandoffRegistry) cleanupLocked(now time.Time) int {
	removed := 0
	for sessionID, token := range r.tokens {
		if token.ReservedAt.IsZero() || now.Sub(token.ReservedAt) > sessionTurnHandoffTTL {
			delete(r.tokens, sessionID)
			removed++
		}
	}
	return removed
}

type eventInFlightEntry struct {
	Count     int
	StartedAt time.Time
}

type eventInFlightRegistry struct {
	mu   sync.Mutex
	keys map[string]eventInFlightEntry
}

func newEventInFlightRegistry() *eventInFlightRegistry {
	return &eventInFlightRegistry{keys: map[string]eventInFlightEntry{}}
}

func (r *eventInFlightRegistry) Begin(key string) bool {
	if r == nil || strings.TrimSpace(key) == "" {
		return true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cleanupLocked(time.Now())
	if r.keys[key].Count > 0 {
		return false
	}
	r.keys[key] = eventInFlightEntry{Count: 1, StartedAt: time.Now()}
	return true
}

func (r *eventInFlightRegistry) End(key string) {
	if r == nil || strings.TrimSpace(key) == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	entry := r.keys[key]
	if entry.Count <= 1 {
		delete(r.keys, key)
		return
	}
	entry.Count--
	r.keys[key] = entry
}

func (r *eventInFlightRegistry) cleanupLocked(now time.Time) int {
	removed := 0
	for key, entry := range r.keys {
		if entry.StartedAt.IsZero() || now.Sub(entry.StartedAt) > eventInFlightTTL {
			delete(r.keys, key)
			removed++
		}
	}
	return removed
}

// ---------------------------------------------------------------------------
// Session document mutation helpers
// ---------------------------------------------------------------------------

func setSessionActiveTurn(ctx context.Context, docsRepo *state.DocsRepository, sessionID, peerPubKey string, active bool) {
	if err := updateSessionDoc(ctx, docsRepo, sessionID, peerPubKey, func(session *state.SessionDoc) error {
		session.Meta = mergeSessionMeta(session.Meta, map[string]any{"active_turn": active})
		return nil
	}); err != nil {
		log.Printf("session active_turn persist failed session=%s err=%v", sessionID, err)
	}
}

func updateSessionDoc(
	ctx context.Context,
	docsRepo *state.DocsRepository,
	sessionID string,
	peerPubKey string,
	mutate func(*state.SessionDoc) error,
) error {
	_, err := mutateSessionDoc(ctx, docsRepo, sessionID, peerPubKey, true, mutate)
	return err
}

func updateExistingSessionDoc(
	ctx context.Context,
	docsRepo *state.DocsRepository,
	sessionID string,
	peerPubKey string,
	mutate func(*state.SessionDoc) error,
) (state.SessionDoc, error) {
	return mutateSessionDoc(ctx, docsRepo, sessionID, peerPubKey, false, mutate)
}

func replaceSessionDoc(ctx context.Context, docsRepo *state.DocsRepository, sessionID string, doc state.SessionDoc) error {
	return updateSessionDoc(ctx, docsRepo, sessionID, doc.PeerPubKey, func(session *state.SessionDoc) error {
		replacement := doc
		replacement.Revision = session.Revision
		if replacement.Version == 0 {
			replacement.Version = 1
		}
		if strings.TrimSpace(replacement.SessionID) == "" {
			replacement.SessionID = strings.TrimSpace(sessionID)
		}
		if strings.TrimSpace(replacement.PeerPubKey) == "" {
			replacement.PeerPubKey = session.PeerPubKey
		}
		*session = replacement
		return nil
	})
}

func sessionDocUpdateLockFor(sessionID string) *sync.Mutex {
	// Use a small striped lock set to avoid unbounded growth while still
	// serializing concurrent read/modify/write cycles for a given session.
	h := fnv.New32a()
	_, _ = h.Write([]byte(sessionID))
	idx := h.Sum32() % uint32(len(sessionDocUpdateLocks))
	return &sessionDocUpdateLocks[idx]
}

func mutateSessionDoc(
	ctx context.Context,
	docsRepo *state.DocsRepository,
	sessionID string,
	peerPubKey string,
	createIfMissing bool,
	mutate func(*state.SessionDoc) error,
) (state.SessionDoc, error) {
	if docsRepo == nil {
		return state.SessionDoc{}, fmt.Errorf("docs repository is nil")
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return state.SessionDoc{}, fmt.Errorf("session id is empty")
	}
	if mutate == nil {
		return state.SessionDoc{}, fmt.Errorf("session mutator is nil")
	}
	mu := sessionDocUpdateLockFor(sessionID)
	mu.Lock()
	defer mu.Unlock()

	session, err := docsRepo.GetSession(ctx, sessionID)
	if err != nil {
		if !errors.Is(err, state.ErrNotFound) {
			return state.SessionDoc{}, err
		}
		if !createIfMissing {
			return state.SessionDoc{}, err
		}
		requirement, requirementErr := sandbox.NewSessionRequirement("channel", sandbox.CreatorSandboxInherit, "")
		if requirementErr != nil {
			return state.SessionDoc{}, requirementErr
		}
		session = state.SessionDoc{
			Version:            1,
			SessionID:          sessionID,
			PeerPubKey:         strings.TrimSpace(peerPubKey),
			SandboxRequirement: requirement,
			Meta:               map[string]any{},
		}
	}
	if session.Version == 0 {
		session.Version = 1
	}
	if strings.TrimSpace(session.SessionID) == "" {
		session.SessionID = sessionID
	}
	if strings.TrimSpace(session.PeerPubKey) == "" && strings.TrimSpace(peerPubKey) != "" {
		session.PeerPubKey = strings.TrimSpace(peerPubKey)
	}
	if err := mutate(&session); err != nil {
		return state.SessionDoc{}, err
	}
	event, err := docsRepo.PutSession(ctx, sessionID, session)
	if session.Revision != "" && err == nil {
		session.Revision = event.ID
	}
	return session, err
}
