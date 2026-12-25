package ws

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"metiq/internal/agent"
	"metiq/internal/store/state"
)

// RuntimeChatProjection maps the provider-neutral runtime event stream onto the
// closed protocol-v4 chat union. Provider thinking and tool-call fragments stay
// on their dedicated gateway events rather than being folded into assistant text.
type RuntimeChatProjection struct {
	mu            sync.Mutex
	stream        *ChatStream
	emitter       EventEmitter
	agentID       string
	text          string
	usage         agent.TurnUsage
	started       bool
	ended         bool
	legacyPending []string
	observeDelta  func(string, bool)
}

func NewRuntimeChatProjection(stream *ChatStream, emitter EventEmitter, agentID string) *RuntimeChatProjection {
	return &RuntimeChatProjection{stream: stream, emitter: emitter, agentID: strings.TrimSpace(agentID)}
}

// ObserveDeltas attaches a nonblocking observer to the normalized draft stream.
// Set it before Start; provider lifecycle events are not forwarded.
func (p *RuntimeChatProjection) ObserveDeltas(observe func(string, bool)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.observeDelta = observe
}

func (p *RuntimeChatProjection) projectDelta(text string, replace bool) {
	p.stream.Delta(text, replace)
	if p.observeDelta != nil {
		p.observeDelta(text, replace)
	}
}

// RuntimeEventSink returns the stable callback installed on agent.Turn. The
// projection imports only the agent runtime contract, never provider adapters.
func (p *RuntimeChatProjection) RuntimeEventSink() agent.RuntimeEventSink {
	if p == nil {
		return nil
	}
	return p.HandleRuntimeEvent
}

// Start publishes the status owned by the outer run.
func (p *RuntimeChatProjection) Start() {
	if p == nil || p.stream == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.startLocked()
}

// LegacyDelta bridges the callback-based StreamingRuntime contract into the
// v4 projection. ProviderRuntime emits the same chunk through both contracts;
// legacyPending lets the following structured delta acknowledge that chunk
// without publishing it twice.
func (p *RuntimeChatProjection) LegacyDelta(text string) {
	if p == nil || p.stream == nil || text == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.ended {
		return
	}
	p.startLocked()
	p.legacyPending = append(p.legacyPending, text)
	p.text += text
	p.projectDelta(text, false)
}

func (p *RuntimeChatProjection) startLocked() {
	if p.started || p.ended {
		return
	}
	p.started = true
	p.stream.Status(ChatPhaseStartingModel)
}

func (p *RuntimeChatProjection) HandleRuntimeEvent(evt agent.RuntimeEvent) {
	if p == nil || p.stream == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.ended {
		return
	}

	switch evt.Type {
	case agent.RuntimeEventAssistantDelta:
		if evt.Replace {
			p.startLocked()
			p.legacyPending = nil
			p.text = evt.Delta
			p.projectDelta(evt.Delta, true)
			return
		}
		if evt.Delta == "" {
			return
		}
		p.startLocked()
		if len(p.legacyPending) > 0 && p.legacyPending[0] == evt.Delta {
			p.legacyPending = p.legacyPending[1:]
			return
		}
		p.text += evt.Delta
		p.projectDelta(evt.Delta, false)
	case agent.RuntimeEventAssistantMessage:
		if evt.Message == nil {
			return
		}
		// This snapshot can correct stream normalization, but it is still a
		// draft until the outer run supplies its result.
		p.startLocked()
		p.legacyPending = nil
		p.text = evt.Message.Content
		p.stream.DeltaWithMetadata(p.text, true, ChatAssistantMessage(p.text), chatUsageFromTurnUsage(p.usage))
		if p.observeDelta != nil {
			p.observeDelta(p.text, true)
		}
	case agent.RuntimeEventUsage:
		p.usage = evt.Usage
	case agent.RuntimeEventThinkingDelta:
		if evt.Delta != "" && p.emitter != nil {
			p.startLocked()
			p.emitter.Emit(EventThinkingDelta, ThinkingDeltaPayload{
				TS: timestampOrNow(evt.TS), AgentID: p.agentID,
				SessionID: runtimeSessionID(evt, p.stream), SessionKey: p.stream.base.SessionKey,
				RunID: p.stream.RunID(), TurnID: evt.TurnID, Text: evt.Delta,
			})
		}
	case agent.RuntimeEventAssistantToolCallDelta:
		if p.emitter != nil {
			p.emitter.Emit(EventToolProgress, ToolLifecyclePayload{
				TS: timestampOrNow(evt.TS), AgentID: p.agentID,
				SessionID: runtimeSessionID(evt, p.stream), TurnID: evt.TurnID,
				ToolCallID: evt.ToolCallID, ToolName: evt.ToolName,
				Data: map[string]any{
					"phase": "assistant_tool_call_delta", "content_block_index": evt.ContentBlockIndex,
					"arguments_delta": evt.Delta,
				},
			})
		}
	}
}

// ResetAttempt discards the outgoing draft before a permitted retry begins.
func (p *RuntimeChatProjection) ResetAttempt() { p.resetAttempt(nil) }

// RetryAttempt announces an actual retry, then invalidates the outgoing draft.
func (p *RuntimeChatProjection) RetryAttempt(attempt, maxAttempts int, cause error) {
	var retry *ChatRetryInfo
	switch reason := agent.FailoverReason(cause); reason {
	case "rate_limit", "overloaded", "timeout":
		if attempt > 1 && attempt <= maxAttempts && maxAttempts <= 10 {
			retry = &ChatRetryInfo{Attempt: attempt, MaxAttempts: maxAttempts, Reason: reason, RetryAt: time.Now().UnixMilli()}
		}
	}
	p.resetAttempt(retry)
}

func (p *RuntimeChatProjection) resetAttempt(retry *ChatRetryInfo) {
	if p == nil || p.stream == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.ended {
		return
	}
	p.legacyPending = nil
	p.usage = agent.TurnUsage{}
	if retry != nil {
		p.startLocked()
		p.stream.status(ChatPhaseStartingModel, retry)
	}
	if p.text != "" {
		p.text = ""
		p.stream.Delta("", true)
	}
}

// Finish publishes the outer run's result. Provider stream end/error events
// are attempt-local and never terminate the chat run.
func (p *RuntimeChatProjection) Finish(result agent.TurnResult, err error) {
	if p == nil || p.stream == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.ended {
		return
	}
	p.startLocked()
	p.ended = true
	p.legacyPending = nil
	usage := chatUsageFromTurnUsage(result.Usage)
	stopReason := string(result.StopReason)
	if err == nil {
		if p.text != "" && p.text != result.Text {
			p.stream.Delta(result.Text, true)
		}
		p.stream.Final(ChatAssistantMessage(result.Text), usage, stopReason, result.Yielded)
		return
	}
	if usage == nil {
		usage = chatUsageFromTurnUsage(p.usage)
	}
	aborted, kind, classifiedReason := classifyRuntimeChatError(err)
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, agent.ErrTurnInterrupted):
		aborted, classifiedReason = true, "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		aborted, kind, stopReason = false, ChatErrorTimeout, "timeout"
	}
	message := ChatAssistantMessage(p.text)
	if aborted {
		var partial *agent.TurnExecutionError
		local := result.LocalModelMayStillBeFinishing || (errors.As(err, &partial) && partial.Partial.LocalModelMayStillBeFinishing)
		p.stream.aborted(message, err.Error(), classifiedReason, local)
		return
	}
	if stopReason == "" {
		stopReason = classifiedReason
	}
	p.stream.Error(message, err.Error(), kind, usage, stopReason)
}

func runtimeSessionID(evt agent.RuntimeEvent, stream *ChatStream) string {
	if sessionID := strings.TrimSpace(evt.SessionID); sessionID != "" {
		return sessionID
	}
	if stream == nil {
		return ""
	}
	return stream.base.SessionKey
}

func timestampOrNow(ts int64) int64 {
	if ts > 0 {
		return ts
	}
	return time.Now().UnixMilli()
}

func chatUsageFromTurnUsage(usage agent.TurnUsage) any {
	if usage.InputTokens == 0 && usage.OutputTokens == 0 && usage.CacheReadTokens == 0 && usage.CacheCreationTokens == 0 {
		return nil
	}
	return map[string]any{
		"inputTokens": usage.InputTokens, "outputTokens": usage.OutputTokens,
		"cacheReadTokens": usage.CacheReadTokens, "cacheCreationTokens": usage.CacheCreationTokens,
	}
}

func classifyRuntimeChatError(err error) (aborted bool, kind ChatErrorKind, stopReason string) {
	if errors.Is(err, state.ErrTranscriptRevisionConflict) {
		return false, ChatErrorStateContention, "state_contention"
	}
	normalized := strings.ToLower(strings.TrimSpace(err.Error()))
	// Older runtimes may not wrap cancellation in a typed sentinel.
	switch {
	case strings.Contains(normalized, "canceled"), strings.Contains(normalized, "cancelled"), strings.Contains(normalized, "interrupted"), strings.Contains(normalized, "aborted"):
		return true, ChatErrorUnknown, "canceled"
	}
	switch agent.FailoverReason(err) {
	case "timeout":
		return false, ChatErrorTimeout, "timeout"
	case "rate_limit":
		return false, ChatErrorRateLimit, "rate_limit"
	case "context_overflow":
		return false, ChatErrorContextLength, "context_length"
	}
	switch {
	case strings.Contains(normalized, "refusal"), strings.Contains(normalized, "refused"), strings.Contains(normalized, "safety policy"):
		return false, ChatErrorRefusal, "refusal"
	default:
		return false, ChatErrorUnknown, "provider_error"
	}
}
