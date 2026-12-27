package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"metiq/internal/agent/toolloop"
	"metiq/internal/agent/toolrepair"
	"metiq/internal/agent/turnhooks"
	policy "metiq/internal/policy/toolpolicy"
	sessioncheckpoint "metiq/internal/session/checkpoint"
)

// ─── Shared agentic tool loop ─────────────────────────────────────────────────
//
// RunAgenticLoop drives the tool→LLM→tool cycle for any ChatProvider.
// It replaces the duplicated loops that were previously embedded in each
// provider's Generate() method.

// AgenticLoopConfig configures the shared agentic tool loop.
type AgenticLoopConfig struct {
	budgetTurn Turn
	// Provider makes single LLM calls.
	Provider ChatProvider
	// InitialMessages is the starting message list (system + history + user).
	InitialMessages []LLMMessage
	// Tools is the list of tool definitions for native function calling.
	Tools []ToolDefinition
	// Executor runs tool calls. If nil, the loop is skipped.
	Executor ToolExecutor
	// LoopDetectionConfig configures assistant response-text loop detection
	// sensitivity for this turn. Nil uses toolloop defaults.
	LoopDetectionConfig *toolloop.Config
	// Options configures each LLM call (max_tokens, thinking, caching).
	Options ChatOptions
	// MaxIterations caps the number of tool→LLM round-trips.
	// Default: tier-appropriate (Micro=5, Small=10, Standard=30).
	// Falls back to 30 when ModelID is empty or unrecognized.
	MaxIterations int
	// ModelID is used to resolve tier-appropriate defaults when MaxIterations
	// is zero. Set from the provider's model string.
	ModelID string
	// ForceText if true, makes a final LLM call with Tools=nil when the loop
	// exhausts MaxIterations without producing text. This forces the model to
	// summarise its findings instead of returning an error.
	ForceText bool
	// LogPrefix is prepended to log messages (e.g. "anthropic", "openai").
	LogPrefix string
	// OnTextDelta, when non-nil, streams incremental assistant text from each
	// LLM round. Providers implementing StreamingChatProvider deliver real
	// tokens; others fall back to delivering the full round text once.
	OnTextDelta func(text string)
	// SessionID and TurnID correlate runtime tool lifecycle events back to the
	// enclosing metiq turn when ToolEventSink is set.
	SessionID string
	TurnID    string
	// ToolEventSink receives canonical start/progress/result/error tool signals.
	ToolEventSink ToolLifecycleSink
	// ContextWindowTokens bounds tool-result context guards between LLM calls.
	ContextWindowTokens int
	// Trace carries task/run/step correlation IDs for observability.
	Trace TraceContext
	// LastAssistantTime is the timestamp of the last assistant message in
	// the conversation. Used by the time-based microcompact trigger: when
	// the gap since this time exceeds the threshold, an aggressive
	// micro-compaction pass runs before the first LLM call.
	// Zero value means "unknown" — the time-based trigger is skipped.
	LastAssistantTime time.Time
	// TimeBasedMCConfig configures the time-gap microcompact trigger.
	// Nil or zero-value config uses DefaultTimeBasedMCConfig.
	TimeBasedMCConfig *TimeBasedMCConfig
	// HookInvoker emits OpenClaw before_tool_call/after_tool_call hooks.
	HookInvoker turnhooks.Invoker
	// ToolPolicy gates every tool call before execution. Nil preserves the
	// profile/default behavior.
	ToolPolicy *policy.ToolPolicy
	// ToolPolicyAgentID scopes per-agent policy rules when set.
	ToolPolicyAgentID string

	// SteeringDrain non-blockingly returns additional user input to inject at
	// safe model boundaries. The drain must not wait for future input.
	SteeringDrain   func(context.Context) []InjectedUserInput
	SteeringControl *RunSteeringControl

	// DeferredTools holds tool definitions that are NOT sent inline with every
	// API request. When non-nil, the loop automatically registers a tool_search
	// built-in tool and dynamically adds discovered tools to subsequent LLM
	// calls. Callers should populate this via PartitionTools.
	DeferredTools *DeferredToolSet
	// MaxOverflowRetries caps context-overflow recovery attempts. Zero defaults
	// to one retry; negative disables automatic recovery.
	MaxOverflowRetries int
	// CheckpointStore records overflow retry checkpoints when provided.
	CheckpointStore *sessioncheckpoint.Store
	// Turn checkpoint hooks support mid-turn resume across runtime restarts.
	// Resume is disabled unless ResumeCheckpointSafe is true; callers must only
	// set it for explicit resume-safe turns because pending tools may mutate state.
	TurnCheckpointSink   func(context.Context, sessioncheckpoint.TurnCheckpoint) error
	ResumeCheckpoint     *sessioncheckpoint.TurnCheckpoint
	ResumeCheckpointSafe bool
}

// InjectedUserInput is additional user-visible input drained into an active
// agentic loop at a safe model boundary.
type InjectedUserInput struct {
	Content string
}

// ToolExecResult holds the outcome of a single tool execution.
type ToolExecResult struct {
	FinalText   *string // non-nil when a successful tool ends the turn
	FileReceipt *ToolFileReceipt
	ToolCallID  string
	Content     string
	LoopBlocked bool // true if loop detection returned CRITICAL
}

type toolTraitResolver interface {
	EffectiveTraits(ToolCall) (ToolTraits, bool)
}

type toolLoopResolver interface {
	PrepareLoopExecution(context.Context, ToolCall) (toolloop.Result, bool)
	RecordLoopOutcome(context.Context, ToolCall, string, string)
}

type toolSchemaNormalizerProvider interface {
	NormalizeToolSchema([]ToolDefinition) []ToolDefinition
}

type toolCallBatch struct {
	isConcurrencySafe bool
	calls             []ToolCall
}

// RunAgenticLoop executes the agentic tool loop:
//  1. Call the LLM
//  2. If the response requests tool use, execute tools in parallel
//  3. Append tool results and call the LLM again
//  4. Repeat until the model produces text or MaxIterations is reached
//  5. Optionally force a text response when the loop is exhausted
func RunAgenticLoop(ctx context.Context, cfg AgenticLoopConfig) (out *LLMResponse, runErr error) {
	rounds := &toolRoundState{}
	ctx = context.WithValue(ctx, toolRoundKey{}, rounds)
	defer func() {
		if out != nil {
			out.continuation = nil
		}
	}()
	ctx = ensureMutationTrackingContext(ctx)
	if cfg.MaxIterations <= 0 {
		profile := ResolveModelContext(cfg.ModelID)
		cfg.MaxIterations = profile.MaxAgenticIterations
		if cfg.MaxIterations <= 0 {
			cfg.MaxIterations = 30
		}
	}
	if cfg.LogPrefix == "" {
		cfg.LogPrefix = "agentic"
	}
	var collectedToolTraces []ToolTrace
	// Attach every tool the loop executes to whichever response is returned so
	// callers can build TurnResult.ToolTraces without re-executing the calls.
	defer func() {
		if out != nil {
			out.ToolTraces = collectedToolTraces
		}
	}()
	loopDetectionConfig := cfg.LoopDetectionConfig
	if loopDetectionConfig == nil {
		defaultLoopConfig := toolloop.DefaultConfig()
		loopDetectionConfig = &defaultLoopConfig
	}
	textThrashState := toolloop.NewTextThrashState()
	overflowRetriesRemaining := cfg.MaxOverflowRetries
	if overflowRetriesRemaining == 0 {
		overflowRetriesRemaining = 1
	}

	messages := cfg.InitialMessages

	// Time-based micro-compaction: when the gap since the last assistant
	// message exceeds the threshold, the prompt cache has expired and the
	// full prefix will be rewritten. Clear old tool results before the
	// first call to shrink what gets rewritten — the clearing is free.
	{
		tbConfig := DefaultTimeBasedMCConfig
		if cfg.TimeBasedMCConfig != nil {
			tbConfig = *cfg.TimeBasedMCConfig
		}
		if !cfg.LastAssistantTime.IsZero() {
			mcResult := TimeBasedMicrocompact(messages, tbConfig, cfg.LastAssistantTime)
			if mcResult.Cleared > 0 {
				messages = mcResult.Messages
				log.Printf("%s: time-based micro-compact cleared %d tool results (%d chars freed, gap=%s)",
					cfg.LogPrefix, mcResult.Cleared, mcResult.CharsBefore-mcResult.CharsAfter,
					time.Since(cfg.LastAssistantTime).Truncate(time.Minute))
			}
		}
	}

	// ── Deferred tool loading integration ──────────────────────────────────
	// When deferred tools are present, wrap the executor so the model can
	// discover them via tool_search. Discovered tools are dynamically added
	// to the tools list for subsequent LLM calls.
	activeTools := cfg.Tools
	if cfg.DeferredTools != nil && cfg.DeferredTools.Count() > 0 {
		// Add tool_search definition to the inline tools.
		toolSearchDef := ToolSearchDefinition(cfg.DeferredTools)
		activeTools = append([]ToolDefinition{toolSearchDef}, activeTools...)

		// Wrap the executor to handle tool_search calls locally.
		searchFunc := ToolSearchFunc(cfg.DeferredTools, func(discovered []ToolDefinition) {
			// Append newly-discovered tool definitions. Dedup by name.
			seen := make(map[string]bool, len(activeTools))
			for _, t := range activeTools {
				seen[t.Name] = true
			}
			for _, d := range discovered {
				if !seen[d.Name] {
					activeTools = append(activeTools, d)
					seen[d.Name] = true
					log.Printf("%s: deferred tool discovered: %s", cfg.LogPrefix, d.Name)
				}
			}
		})
		cfg.Executor = &deferredToolExecutorWrapper{
			base:       cfg.Executor,
			searchFunc: searchFunc,
		}
		log.Printf("%s: deferred tool loading active (%d deferred, %d inline)",
			cfg.LogPrefix, cfg.DeferredTools.Count(), len(activeTools))
	}

	// historyDelta accumulates the ordered assistant/tool messages produced
	// during this turn so callers can persist them for future context.
	var historyDelta []ConversationMessage
	var resp *LLMResponse
	var calls []ToolCall
	var totalUsage ProviderUsage
	var err error
	toolPreamble := ""
	resumeFirstIteration := false
	lastTurnCheckpointHash := ""

	if resume, ok := restoreTurnCheckpoint(cfg.ResumeCheckpoint, cfg.ResumeCheckpointSafe); ok {
		messages = resume.Messages
		historyDelta = resume.HistoryDelta
		calls = resume.PendingToolCalls
		totalUsage = resume.Usage
		toolPreamble = resume.PartialText
		resumeFirstIteration = true
		resp = &LLMResponse{}
		log.Printf("%s: resuming turn checkpoint session=%s turn=%s iter=%d pending_tools=%d", cfg.LogPrefix, resume.SessionID, resume.TurnID, resume.Iteration, len(calls))
	} else {
		// Initial LLM call — prune old tool context, drain steering, then apply
		// pre-flight gate to catch total overflow in the actual sent request.
		{
			messages = pruneContextBeforeLLM(messages, cfg.LogPrefix, cfg.ContextWindowTokens)
			messages, _ = appendDrainedSteeringInput(ctx, messages, cfg.SessionID, cfg.SteeringDrain)
			pf := preflightTurnRequest(cfg.withBudgetWindow(),
				GuardToolResultMessages(messages, cfg.ContextWindowTokens), activeTools)
			messages = pf.Messages
			activeTools = pf.Tools
		}
		resp, err = chatWithTurnSpan(ctx, cfg, "initial", 0, messages, activeTools, cfg.Options)
		if err != nil {
			var recovered bool
			resp, messages, activeTools, overflowRetriesRemaining, recovered, err = retryAfterContextOverflow(ctx, cfg, messages, activeTools, err, overflowRetriesRemaining)
			if !recovered {
				return nil, turnCancellationCause(ctx, err)
			}
		}

		totalUsage = resp.Usage
		promoteLeakedToolCalls(resp, activeTools)

		// If no tool calls or no executor, return immediately.
		// For plain text responses, run the same loop-breaking intervention before
		// accepting the assistant output.
		if !resp.NeedsToolResults || len(resp.ToolCalls) == 0 || cfg.Executor == nil {
			if handled := interveneTextOnlyThrash(ctx, cfg, textThrashState, resp, totalUsage, historyDelta, loopDetectionConfig); handled != nil {
				return handled, nil
			}
			if resp.Content != "" {
				resp.HistoryDelta = []ConversationMessage{{Role: "assistant", Content: resp.Content}}
			}
			resp.Outcome = TurnOutcomeCompleted
			resp.StopReason = TurnStopReasonModelText
			return resp, nil
		}

		// Save the preamble text for history (e.g. "Let me check...") before
		// clearing it from the user-visible reply.  The preamble is preserved in
		// HistoryDelta so future turns can see what the model said alongside its
		// tool calls, but it is NOT returned as the final reply text.
		toolPreamble = resp.Content
		resp.Content = ""
		calls = resp.ToolCalls
	}

	if len(calls) == 0 || cfg.Executor == nil {
		return &LLMResponse{Content: toolPreamble, Usage: totalUsage, HistoryDelta: historyDelta, Outcome: TurnOutcomeCompleted, StopReason: TurnStopReasonModelText}, nil
	}

	loopBlocked := false

	for iter := 0; iter < cfg.MaxIterations; iter++ {
		if resp != nil && resp.continuation != nil {
			rounds.batches = append(rounds.batches, opaqueToolBatch{resp.continuation, append([]ToolCall(nil), calls...)})
			resp.continuation = nil
		}
		// Log which tools are being called.
		toolNames := make([]string, len(calls))
		for i, c := range calls {
			toolNames[i] = c.Name
		}
		log.Printf("%s: agentic loop iter=%d/%d tools=%v", cfg.LogPrefix, iter+1, cfg.MaxIterations, toolNames)

		if !(resumeFirstIteration && iter == 0) {
			assistantText := resp.Content
			if iter == 0 && toolPreamble != "" {
				assistantText = toolPreamble
			}
			thrashResult := toolloop.ObserveTextThrash(textThrashState, assistantText, toolPlanKeyFromToolCalls(calls), loopDetectionConfig)
			if thrashResult.Stuck {
				blocked := thrashResult.Level == toolloop.Critical
				log.Printf("%s: assistant text thrash %s detector=%s count=%d tools=%v", cfg.LogPrefix, thrashResult.Level, thrashResult.Detector, thrashResult.Count, toolNames)
				emitAssistantTextThrashEvents(ctx, cfg, calls, thrashResult, blocked)
				if blocked {
					deltaContent := resp.Content
					if iter == 0 && toolPreamble != "" {
						deltaContent = toolPreamble
					}
					messages, historyDelta = appendAssistantToolCallMessages(messages, historyDelta, cfg.Executor, calls, resp.Content, deltaContent)
					messages, historyDelta = appendBlockedToolResults(messages, historyDelta, calls, thrashResult)
					loopBlocked = true
					calls = nil
					resp.Content = ""
					break
				}
			}

			// Build and append the assistant tool-call messages. On the first
			// iteration, include the saved preamble text in persisted history while
			// preserving the existing provider-facing assistant content semantics.
			deltaContent := resp.Content
			if iter == 0 && toolPreamble != "" {
				deltaContent = toolPreamble
			}
			messages, historyDelta = appendAssistantToolCallMessages(messages, historyDelta, cfg.Executor, calls, resp.Content, deltaContent)

			// Persist a resumable checkpoint before tool execution so a restarted
			// runtime can resume from this model boundary without re-sampling.
			lastTurnCheckpointHash = persistTurnCheckpoint(ctx, cfg, iter+1, messages, historyDelta, calls, resp.Content, totalUsage, lastTurnCheckpointHash)
		}

		// Execute tool calls using src-shaped batch partitioning: consecutive
		// concurrency-safe calls run together, others run serially.
		toolCtx := ContextWithToolPolicy(ctx, cfg.ToolPolicy, cfg.ToolPolicyAgentID)
		rounds.afterTools = true
		toolCtx, finishTools := cfg.SteeringControl.beginTools(toolCtx, cfg.Executor, calls)
		results := executeToolBatches(toolCtx, cfg.Executor, calls, cfg.SessionID, cfg.TurnID, cfg.ToolEventSink, cfg.Trace, cfg.HookInvoker)
		finishTools()

		// Append tool results and check for loop blocking.
		for i, r := range results {
			modelContent := r.Content
			if i < len(calls) {
				modelContent = WrapExternalToolResultPromptData(calls[i].Name, r.Content)
				collectedToolTraces = append(collectedToolTraces, toolTraceFromExecResult(cfg.Executor, calls[i], r))
			}
			messages = append(messages, LLMMessage{
				Role:       "tool",
				Content:    modelContent,
				ToolCallID: r.ToolCallID,
			})
			historyDelta = append(historyDelta, ConversationMessage{
				Role:       "tool",
				Content:    r.Content,
				ToolCallID: r.ToolCallID,
			})
			if r.FinalText != nil {
				historyDelta = appendUnexecutedToolResults(historyDelta, calls[i+1:])
				historyDelta = append(historyDelta, ConversationMessage{Role: "assistant", Content: *r.FinalText})
				return &LLMResponse{Content: *r.FinalText, Usage: totalUsage, Accounting: resp.Accounting,
					HistoryDelta: historyDelta, Outcome: TurnOutcomeCompletedWithTools, StopReason: TurnStopReasonToolCompletion}, nil
			}
			if r.LoopBlocked {
				log.Printf("%s: loop detector blocked tool, breaking agentic loop", cfg.LogPrefix)
				loopBlocked = true
			}
		}

		if loopBlocked {
			calls = nil
			resp.Content = ""
			break
		}

		// Apply the unified context pruning pipeline before historical compression
		// so hard-clear eligibility sees the original size of large prunable tool
		// results. This single pass owns soft trim thresholds, hard-clear behavior,
		// prunable tool policy, and recent-message protection.
		messages = pruneContextBeforeLLM(messages, cfg.LogPrefix, cfg.ContextWindowTokens)

		// Compress historical non-cleared tool results: replace older tool output
		// with compact one-line summaries (preserving tool name + dimensions)
		// before the next LLM call. This frees context while keeping the tool
		// execution timeline visible to the model.
		{
			budget := ComputeContextBudget(ProfileFromContextWindowTokens(
				max(cfg.ContextWindowTokens, 1)))
			compResult := CompressHistoricalToolResults(messages, budget.MicroCompactKeepRecent+2)
			if compResult.Compressed > 0 {
				messages = compResult.Messages
				log.Printf("%s: compressed %d historical tool results (%d chars freed)",
					cfg.LogPrefix, compResult.Compressed, compResult.CharsBefore-compResult.CharsAfter)
			}
		}

		// Next LLM call — drain steering, apply pre-flight gate to the augmented
		// request, then send.
		{
			augmentedMessages, steered := appendDrainedSteeringInput(ctx, messages, cfg.SessionID, cfg.SteeringDrain)
			guardedMsgs := GuardToolResultMessages(augmentedMessages, cfg.ContextWindowTokens)
			pf := preflightTurnRequest(cfg.withBudgetWindow(), guardedMsgs, activeTools)
			// Preserve existing state semantics for pre-flight-only guard changes:
			// the provider sees pf.Messages, but loop state is only replaced when
			// history/context/tools were trimmed or when steering was actually injected.
			if pf.HistoryTrimmed > 0 || pf.ContextTruncated || pf.ToolsDropped > 0 || steered {
				messages = pf.Messages
				activeTools = pf.Tools
			}
			providerMessages := promotePreemptiveCompactionToHardClear(pf.Messages)
			resp, err = chatWithTurnSpan(ctx, cfg, "tool_iteration", iter+1, providerMessages, pf.Tools, cfg.Options)
		}
		if err != nil {
			var recovered bool
			if len(rounds.batches) == 0 {
				resp, messages, activeTools, overflowRetriesRemaining, recovered, err = retryAfterContextOverflow(ctx, cfg, messages, activeTools, err, overflowRetriesRemaining)
			}
			if recovered {
				// Continue with the recovered response as if the provider call succeeded.
			} else {
				classifiedErr := turnCancellationCause(ctx, err)
				log.Printf("%s: agentic loop LLM error iter=%d: %v", cfg.LogPrefix, iter+1, classifiedErr)
				// Return partial history so callers can persist completed tool work.
				outcome := TurnOutcomeFailed
				stopReason := TurnStopReasonProviderError
				if errors.Is(classifiedErr, context.Canceled) || errors.Is(classifiedErr, context.DeadlineExceeded) || errors.Is(classifiedErr, ErrTurnInterrupted) {
					outcome = TurnOutcomeAborted
					stopReason = TurnStopReasonCancelled
				}
				return nil, &TurnExecutionError{
					Cause: classifiedErr,
					Partial: TurnResult{
						HistoryDelta: historyDelta,
						Outcome:      outcome,
						StopReason:   stopReason,
						Usage: TurnUsage{
							InputTokens:         totalUsage.InputTokens,
							OutputTokens:        totalUsage.OutputTokens,
							CacheReadTokens:     totalUsage.CacheReadTokens,
							CacheCreationTokens: totalUsage.CacheCreationTokens,
						},
					},
				}
			}
		}

		totalUsage.InputTokens += resp.Usage.InputTokens
		totalUsage.OutputTokens += resp.Usage.OutputTokens
		totalUsage.CacheReadTokens += resp.Usage.CacheReadTokens
		totalUsage.CacheCreationTokens += resp.Usage.CacheCreationTokens
		promoteLeakedToolCalls(resp, activeTools)
		calls = resp.ToolCalls

		// If the model produced text (no more tool calls), we're done after applying
		// the text-only loop-breaking intervention.
		if !resp.NeedsToolResults || len(calls) == 0 {
			if handled := interveneTextOnlyThrash(ctx, cfg, textThrashState, resp, totalUsage, historyDelta, loopDetectionConfig); handled != nil {
				return handled, nil
			}
			if resp.Content != "" {
				historyDelta = append(historyDelta, ConversationMessage{
					Role:    "assistant",
					Content: resp.Content,
				})
			}
			resp.Usage = totalUsage
			resp.HistoryDelta = historyDelta
			resp.Outcome = TurnOutcomeCompletedWithTools
			resp.StopReason = TurnStopReasonModelText
			return resp, nil
		}

		// If the next response still requests tools but we have no remaining
		// iterations to execute them, clear its preamble so the exhausted-loop
		// path does not mistake tool-call text for a completed answer.
		if iter+1 >= cfg.MaxIterations {
			resp.Content = ""
		}
	}

	// Loop exhausted or blocked — attempt force-summary.
	if cfg.ForceText && (resp == nil || resp.Content == "") {
		if resp != nil && resp.continuation != nil && len(calls) != 0 && cfg.Executor != nil {
			rounds.batches = append(rounds.batches, opaqueToolBatch{resp.continuation, append([]ToolCall(nil), calls...)})
			resp.continuation = nil
		}
		summaryResp, summaryDelta, summaryErr := forceSummary(ctx, cfg, messages, calls, totalUsage)
		if summaryErr != nil {
			// The forced-summary provider call failed (auth error, timeout,
			// empty response). Propagate the failure to the caller instead of
			// masking it as a successful generic reply. Preserve the partial
			// history (executed pending tool calls) alongside the error.
			historyDelta = append(historyDelta, summaryDelta...)
			historyDelta = compressLargeToolResults(historyDelta)
			return &LLMResponse{
				Usage:        totalUsage,
				HistoryDelta: historyDelta,
				Outcome:      blockedOutcome(loopBlocked),
				StopReason:   blockedStopReason(loopBlocked),
			}, summaryErr
		}
		if summaryResp != nil {
			summaryResp.HistoryDelta = append(historyDelta, summaryDelta...)
			if summaryResp.Content != "" {
				summaryResp.HistoryDelta = append(summaryResp.HistoryDelta, ConversationMessage{
					Role:    "assistant",
					Content: summaryResp.Content,
				})
			}
			if summaryResp.StopReason != TurnStopReasonToolCompletion {
				summaryResp.Outcome = TurnOutcomeForcedSummary
				summaryResp.StopReason = TurnStopReasonForcedSummary
			}
			return summaryResp, nil
		}
	}

	// If still no text, return a failure message.
	if resp == nil || resp.Content == "" {
		failContent := "I wasn't able to complete this — the tool calls kept looping without producing a result. Please try rephrasing or check that the external service is responding."
		historyDelta = append(historyDelta, ConversationMessage{
			Role:    "assistant",
			Content: failContent,
		})
		return &LLMResponse{
			Content:      failContent,
			Usage:        totalUsage,
			HistoryDelta: historyDelta,
			Outcome:      blockedOutcome(loopBlocked),
			StopReason:   blockedStopReason(loopBlocked),
		}, nil
	}

	if resp.Content != "" {
		historyDelta = append(historyDelta, ConversationMessage{
			Role:    "assistant",
			Content: resp.Content,
		})
	}

	// Compress oversized tool results in historyDelta to prevent unbounded growth
	// in turns with many iterations and large tool outputs.
	historyDelta = compressLargeToolResults(historyDelta)

	resp.Usage = totalUsage
	resp.HistoryDelta = historyDelta
	resp.Outcome = TurnOutcomeCompletedWithTools
	resp.StopReason = TurnStopReasonModelText
	return resp, nil
}

func promoteLeakedToolCalls(resp *LLMResponse, defs []ToolDefinition) {
	if resp == nil || resp.Content == "" || len(resp.ToolCalls) > 0 {
		return
	}
	repairDefs := make([]toolrepair.ToolDefinition, 0, len(defs))
	for _, def := range defs {
		repairDefs = append(repairDefs, toolrepair.ToolDefinition{Name: def.Name})
	}
	cleaned, repairedCalls, repaired := toolrepair.Promote(resp.Content, repairDefs)
	if !repaired || len(repairedCalls) == 0 {
		return
	}
	calls := make([]ToolCall, 0, len(repairedCalls))
	for _, call := range repairedCalls {
		calls = append(calls, ToolCall{ID: call.ID, Name: call.Name, Args: call.Args})
	}
	resp.Content = cleaned
	resp.ToolCalls = calls
	resp.NeedsToolResults = true
}

func appendDrainedSteeringInput(ctx context.Context, messages []LLMMessage, sessionID string, drain func(context.Context) []InjectedUserInput) ([]LLMMessage, bool) {
	if drain == nil {
		return messages, false
	}
	inputs := drain(ctx)
	if len(inputs) == 0 {
		return messages, false
	}
	out := append([]LLMMessage(nil), messages...)
	added := false
	for _, input := range inputs {
		content := strings.TrimSpace(input.Content)
		if content == "" {
			continue
		}
		out = append(out, LLMMessage{Role: "user", Content: WrapExternalSessionPromptData(sessionID, content)})
		added = true
	}
	if !added {
		return messages, false
	}
	return out, true
}

func persistTurnCheckpoint(ctx context.Context, cfg AgenticLoopConfig, iter int, messages []LLMMessage, history []ConversationMessage, pending []ToolCall, partialText string, usage ProviderUsage, previousHash string) string {
	if cfg.TurnCheckpointSink == nil || strings.TrimSpace(cfg.SessionID) == "" {
		return previousHash
	}
	if !pendingToolCallsResumeSafe(cfg.Executor, pending) {
		return previousHash
	}
	messagesJSON, _ := json.Marshal(messages)
	historyJSON, _ := json.Marshal(history)
	pendingJSON, _ := json.Marshal(pending)
	usageJSON, _ := json.Marshal(usage)
	stateHash := turnCheckpointStateHash(iter, messagesJSON, historyJSON, pendingJSON, usageJSON, partialText)
	if stateHash == previousHash {
		return previousHash
	}
	cp := sessioncheckpoint.TurnCheckpoint{
		SessionID:            cfg.SessionID,
		TurnID:               cfg.TurnID,
		CreatedAt:            time.Now().UnixMilli(),
		Status:               "before_tool_execution",
		Iteration:            iter,
		MessagesJSON:         messagesJSON,
		HistoryDeltaJSON:     historyJSON,
		PendingToolCallsJSON: pendingJSON,
		UsageJSON:            usageJSON,
		PartialText:          partialText,
	}
	if err := cfg.TurnCheckpointSink(ctx, cp); err != nil {
		log.Printf("%s: turn checkpoint persist failed: %v", cfg.LogPrefix, err)
		return previousHash
	}
	return stateHash
}

func pendingToolCallsResumeSafe(executor ToolExecutor, pending []ToolCall) bool {
	if len(pending) == 0 {
		return false
	}
	resolver, _ := executor.(toolTraitResolver)
	if resolver == nil {
		return false
	}
	for _, call := range pending {
		traits, ok := resolver.EffectiveTraits(call)
		if !ok || !traits.ReadOnly || traits.Destructive {
			return false
		}
	}
	return true
}

func turnCheckpointStateHash(iter int, messagesJSON, historyJSON, pendingJSON, usageJSON []byte, partialText string) string {
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "%d\x00", iter)
	_, _ = h.Write(messagesJSON)
	_, _ = h.Write([]byte{0})
	_, _ = h.Write(historyJSON)
	_, _ = h.Write([]byte{0})
	_, _ = h.Write(pendingJSON)
	_, _ = h.Write([]byte{0})
	_, _ = h.Write(usageJSON)
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(partialText))
	return hex.EncodeToString(h.Sum(nil))
}

type restoredTurnCheckpoint struct {
	SessionID        string
	TurnID           string
	Iteration        int
	Messages         []LLMMessage
	HistoryDelta     []ConversationMessage
	PendingToolCalls []ToolCall
	Usage            ProviderUsage
	PartialText      string
}

func (cfg AgenticLoopConfig) withBudgetWindow() Turn {
	turn := cfg.budgetTurn
	turn.ContextWindowTokens = cfg.ContextWindowTokens
	return turn
}

func chatWithTurnSpan(ctx context.Context, cfg AgenticLoopConfig, phase string, iter int, messages []LLMMessage, tools []ToolDefinition, opts ChatOptions) (*LLMResponse, error) {
	startedAt := time.Now()
	provider := cfg.Provider
	normalizedTools := normalizeToolsForProvider(provider, tools)
	var resp *LLMResponse
	var err error
	if streamer, ok := provider.(StreamingChatProvider); ok && cfg.OnTextDelta != nil {
		resp, err = streamer.ChatStream(ctx, messages, normalizedTools, opts, cfg.OnTextDelta)
	} else {
		resp, err = provider.Chat(ctx, messages, normalizedTools, opts)
	}
	// FallbackChain observes its own individual candidate calls.
	if _, ownsAttempts := provider.(*FallbackChain); !ownsAttempts {
		recordChatUsage(ctx, resp, err)
		if err == nil && resp != nil && (phase == "initial" || phase == "single_call") {
			input := resp.Usage.InputTokens
			if _, anthropic := provider.(*AnthropicChatProvider); anthropic {
				// Anthropic reports cached input in separate, disjoint lanes.
				input += resp.Usage.CacheReadTokens + resp.Usage.CacheCreationTokens
			}
			cfg.budgetTurn.contextCalibration.observe(comparableInputEstimate(messages, normalizedTools), input, resp.Usage.OutputTokens)
		}
	}
	fields := map[string]any{
		"phase":          phase,
		"iteration":      iter,
		"messages_count": len(messages),
		"tools_count":    len(tools),
	}
	if err != nil {
		fields["error"] = err.Error()
	}
	EmitTurnSpan(ctx, "provider_call", time.Since(startedAt), fields)
	return resp, err
}

// toolTraceFromExecResult builds a redacted ToolTrace from one executed tool
// call. It mirrors the trace construction in buildResult so loop-driven and
// buildResult-driven turns agree.
func toolTraceFromExecResult(executor ToolExecutor, call ToolCall, res ToolExecResult) ToolTrace {
	descriptor, _ := ToolDescriptorForExecutor(executor, call.Name)
	trace := ToolTrace{
		FileReceipt: res.FileReceipt,
		Call:        NewToolRedactor().RedactToolCall(call, descriptor),
		Descriptor:  descriptor,
	}
	if res.FinalText == nil && strings.HasPrefix(res.Content, "error: ") {
		trace.Error = strings.TrimPrefix(res.Content, "error: ")
	} else {
		trace.Result = res.Content
	}
	return trace
}

// Complete the transcript without dispatching calls that followed a terminal tool.
func appendUnexecutedToolResults(history []ConversationMessage, calls []ToolCall) []ConversationMessage {
	for _, call := range calls {
		history = append(history, ConversationMessage{Role: "tool", ToolCallID: call.ID, Content: "Not executed: the turn has ended."})
	}
	return history
}

func restoreTurnCheckpoint(cp *sessioncheckpoint.TurnCheckpoint, resumeSafe bool) (restoredTurnCheckpoint, bool) {
	if !resumeSafe || cp == nil || strings.TrimSpace(cp.SessionID) == "" || strings.TrimSpace(cp.Status) != "before_tool_execution" || len(cp.PendingToolCallsJSON) == 0 || len(cp.MessagesJSON) == 0 {
		return restoredTurnCheckpoint{}, false
	}
	var out restoredTurnCheckpoint
	out.SessionID = cp.SessionID
	out.TurnID = cp.TurnID
	out.Iteration = cp.Iteration
	out.PartialText = cp.PartialText
	if err := json.Unmarshal(cp.MessagesJSON, &out.Messages); err != nil || len(out.Messages) == 0 {
		return restoredTurnCheckpoint{}, false
	}
	if len(cp.HistoryDeltaJSON) > 0 {
		if err := json.Unmarshal(cp.HistoryDeltaJSON, &out.HistoryDelta); err != nil {
			return restoredTurnCheckpoint{}, false
		}
	}
	if err := json.Unmarshal(cp.PendingToolCallsJSON, &out.PendingToolCalls); err != nil || len(out.PendingToolCalls) == 0 {
		return restoredTurnCheckpoint{}, false
	}
	if len(cp.UsageJSON) > 0 {
		if err := json.Unmarshal(cp.UsageJSON, &out.Usage); err != nil {
			return restoredTurnCheckpoint{}, false
		}
	}
	return out, true
}

func retryAfterContextOverflow(ctx context.Context, cfg AgenticLoopConfig, messages []LLMMessage, tools []ToolDefinition, cause error, remaining int) (*LLMResponse, []LLMMessage, []ToolDefinition, int, bool, error) {
	classified := turnCancellationCause(ctx, cause)
	if remaining <= 0 || !isContextOverflowError(classified) {
		return nil, messages, tools, remaining, false, classified
	}
	compacted, compactResult := compactMessagesForOverflow(messages, cfg.ContextWindowTokens)
	pf := EnforceTotalContextBudget(GuardToolResultMessages(compacted, cfg.ContextWindowTokens), tools, cfg.ContextWindowTokens, DefaultCriticalToolNames())
	checkpointOverflowRetry(cfg, compactResult, pf)
	log.Printf("%s: context overflow detected; compacted prompt (cleared=%d chars=%d→%d), retrying LLM call", cfg.LogPrefix, compactResult.Cleared, compactResult.CharsBefore, compactResult.CharsAfter)
	resp, err := chatWithTurnSpan(ctx, cfg, "overflow_retry", 0, pf.Messages, pf.Tools, cfg.Options)
	if err != nil {
		return nil, pf.Messages, pf.Tools, remaining - 1, false, turnCancellationCause(ctx, err)
	}
	return resp, pf.Messages, pf.Tools, remaining - 1, true, nil
}

func promotePreemptiveCompactionToHardClear(messages []LLMMessage) []LLMMessage {
	placeholder := DefaultContextPruningConfig().HardClear.Placeholder
	var out []LLMMessage
	for i, msg := range messages {
		if msg.Content != preemptiveToolResultCompactionPlaceholder {
			continue
		}
		if out == nil {
			out = append([]LLMMessage(nil), messages...)
		}
		out[i].Content = placeholder
	}
	if out == nil {
		return messages
	}
	return out
}

func compactMessagesForOverflow(messages []LLMMessage, contextWindowTokens int) ([]LLMMessage, MicroCompactResult) {
	budget := ComputeContextBudget(ProfileFromContextWindowTokens(max(contextWindowTokens, 1)))
	targetChars := budget.EffectiveChars * 60 / 100
	if targetChars <= 0 {
		targetChars = estimateMessageChars(messages) / 2
	}
	result := MicroCompactMessages(messages, MicroCompactOptions{KeepRecent: budget.MicroCompactKeepRecent, TargetChars: targetChars})
	if result.Cleared == 0 {
		pruned := pruneContextBeforeLLM(messages, "overflow-retry", contextWindowTokens)
		charsBefore := estimateMessageChars(messages)
		charsAfter := estimateMessageChars(pruned)
		result = MicroCompactResult{Messages: pruned, CharsBefore: charsBefore, CharsAfter: charsAfter}
	}
	return result.Messages, result
}

func checkpointOverflowRetry(cfg AgenticLoopConfig, comp MicroCompactResult, pf PreflightResult) {
	if cfg.CheckpointStore == nil || cfg.SessionID == "" {
		return
	}
	summary := fmt.Sprintf("context overflow retry: cleared=%d estimated_tokens=%d budget=%d", comp.Cleared, pf.EstimatedTokens, pf.BudgetTokens)
	cfg.CheckpointStore.Persist(sessioncheckpoint.PersistParams{
		SessionKey:     cfg.SessionID,
		SessionID:      cfg.SessionID,
		Reason:         sessioncheckpoint.ReasonOverflowRetry,
		Summary:        summary,
		TokensBefore:   comp.CharsBefore / 4,
		TokensAfter:    comp.CharsAfter / 4,
		PostEntryCount: len(pf.Messages),
	})
}

func normalizeToolsForProvider(provider ChatProvider, tools []ToolDefinition) []ToolDefinition {
	if len(tools) == 0 || provider == nil {
		return tools
	}
	if normalizer, ok := provider.(toolSchemaNormalizerProvider); ok {
		return normalizer.NormalizeToolSchema(tools)
	}
	return tools
}

func turnCancellationCause(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		if cause := context.Cause(ctx); cause != nil && !errors.Is(cause, context.Canceled) {
			return cause
		}
	}
	return err
}

func toolPlanKeyFromToolCalls(calls []ToolCall) string {
	if len(calls) == 0 {
		return ""
	}
	var b strings.Builder
	for i, call := range calls {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(toolloop.HashToolCall(call.Name, call.Args))
	}
	return b.String()
}

func appendAssistantToolCallMessages(messages []LLMMessage, historyDelta []ConversationMessage, executor ToolExecutor, calls []ToolCall, messageContent, deltaContent string) ([]LLMMessage, []ConversationMessage) {
	refs := make([]ToolCallRef, len(calls))
	for i, c := range calls {
		refs[i] = ToolCallRefForPersistence(executor, c)
	}
	historyDelta = append(historyDelta, ConversationMessage{
		Role:      "assistant",
		Content:   deltaContent,
		ToolCalls: refs,
	})
	messages = append(messages, LLMMessage{
		Role:      "assistant",
		Content:   messageContent,
		ToolCalls: calls,
	})
	return messages, historyDelta
}

func appendBlockedToolResults(messages []LLMMessage, historyDelta []ConversationMessage, calls []ToolCall, loopResult toolloop.Result) ([]LLMMessage, []ConversationMessage) {
	content := "error: " + loopResult.Message
	for _, call := range calls {
		messages = append(messages, LLMMessage{
			Role:       "tool",
			Content:    content,
			ToolCallID: call.ID,
		})
		historyDelta = append(historyDelta, ConversationMessage{
			Role:       "tool",
			Content:    content,
			ToolCallID: call.ID,
		})
	}
	return messages, historyDelta
}

func interveneTextOnlyThrash(ctx context.Context, cfg AgenticLoopConfig, state *toolloop.TextThrashState, resp *LLMResponse, usage ProviderUsage, history []ConversationMessage, loopCfg *toolloop.Config) *LLMResponse {
	if resp == nil {
		return nil
	}
	result := toolloop.ObserveTextThrash(state, resp.Content, "", loopCfg)
	if !result.Stuck {
		return nil
	}
	blocked := result.Level == toolloop.Critical
	log.Printf("%s: assistant text-only thrash %s detector=%s count=%d", cfg.LogPrefix, result.Level, result.Detector, result.Count)
	emitAssistantTextThrashEvents(ctx, cfg, nil, result, blocked)
	if blocked {
		resp.Content = "I stopped this response because it was repeatedly cycling between decisions without making progress. Please rephrase the request or provide a single concrete next step."
		resp.Outcome = blockedOutcome(true)
		resp.StopReason = blockedStopReason(true)
	} else {
		resp.Content = "[LOOP DETECTION] " + result.Message + "\n\n" + resp.Content
		resp.Outcome = TurnOutcomeCompleted
		resp.StopReason = TurnStopReasonModelText
	}
	resp.Usage = usage
	resp.HistoryDelta = append(history, ConversationMessage{Role: "assistant", Content: resp.Content})
	return resp
}

func assistantTextThrashDecision(loopResult toolloop.Result, blocked bool) ToolLoopDecision {
	return ToolLoopDecision{
		Kind:       ToolDecisionKindLoopDetection,
		Scope:      "assistant_text",
		Pattern:    "self_correction",
		Blocked:    blocked,
		Level:      string(loopResult.Level),
		Detector:   string(loopResult.Detector),
		Count:      loopResult.Count,
		WarningKey: loopResult.WarningKey,
		Message:    loopResult.Message,
	}
}

func emitAssistantTextThrashEvents(ctx context.Context, cfg AgenticLoopConfig, calls []ToolCall, loopResult toolloop.Result, blocked bool) {
	sessionID := cfg.SessionID
	if sessionID == "" {
		sessionID = SessionIDFromContext(ctx)
	}
	decision := assistantTextThrashDecision(loopResult, blocked)
	for _, call := range calls {
		emitToolLifecycleEvent(cfg.ToolEventSink, ToolLifecycleEvent{
			Type:       ToolLifecycleEventProgress,
			TS:         time.Now().UnixMilli(),
			SessionID:  sessionID,
			TurnID:     cfg.TurnID,
			ToolCallID: call.ID,
			ToolName:   call.Name,
			Trace:      cfg.Trace,
			Data:       decision,
		})
		if blocked {
			emitToolLifecycleEvent(cfg.ToolEventSink, ToolLifecycleEvent{
				Type:       ToolLifecycleEventError,
				TS:         time.Now().UnixMilli(),
				SessionID:  sessionID,
				TurnID:     cfg.TurnID,
				ToolCallID: call.ID,
				ToolName:   call.Name,
				Trace:      cfg.Trace,
				Error:      loopResult.Message,
				Data:       decision,
			})
		}
	}
}

func pruneContextBeforeLLM(messages []LLMMessage, logPrefix string, contextWindowTokens int) []LLMMessage {
	windowTokens := contextWindowTokens
	if windowTokens <= 0 {
		windowTokens = 200_000 // safe default when provider/model did not report a window
	}

	pruneCfg := DefaultContextPruningConfig()
	assistantCount := 0
	for _, msg := range messages {
		if msg.Role == "assistant" {
			assistantCount++
		}
	}
	// The pruning core intentionally no-ops when asked to protect more assistant
	// messages than exist. For runtime use, cap the protected recent region so
	// short-but-large histories can still prune older tool results while keeping
	// at least the latest assistant turn protected.
	if assistantCount > 1 && pruneCfg.KeepLastAssistants >= assistantCount {
		pruneCfg.KeepLastAssistants = assistantCount - 1
	}

	result := PruneLLMContextMessages(messages, windowTokens, pruneCfg)
	if result.SoftTrimCount > 0 || result.HardClearCount > 0 {
		log.Printf("%s: context pruning soft-trimmed %d and hard-cleared %d tool results (%d chars freed)",
			logPrefix, result.SoftTrimCount, result.HardClearCount, result.OriginalChars-result.PrunedChars)
		return result.Messages
	}
	return messages
}

// executeToolBatches partitions calls using canonical src-style scheduling:
// consecutive concurrency-safe calls are grouped into parallel batches, while
// all other calls run serially. Returned results preserve the original call order.
func executeToolBatches(ctx context.Context, executor ToolExecutor, calls []ToolCall, sessionID, turnID string, sink ToolLifecycleSink, trace TraceContext, hooksOpt ...turnhooks.Invoker) []ToolExecResult {
	hooks := hookInvokerFromOptions(hooksOpt)
	if sessionID == "" {
		sessionID = SessionIDFromContext(ctx)
	}
	batches := partitionToolCalls(executor, calls)
	results := make([]ToolExecResult, 0, len(calls))
	concurrencyLimit := getMaxToolUseConcurrency()
	for batchIndex, batch := range batches {
		emitSchedulerEvents(batch, batchIndex, len(batches), concurrencyLimit, sessionID, turnID, sink, trace)
		batchStartedAt := time.Now()
		mode := "serial"
		if batch.isConcurrencySafe {
			mode = "parallel"
			batchResults := executeToolBatchParallel(ctx, executor, batch.calls, concurrencyLimit, sessionID, turnID, sink, trace, hooks)
			EmitTurnSpan(ctx, "tool_execution_batch", time.Since(batchStartedAt), map[string]any{
				"batch_index":       batchIndex,
				"batch_count":       len(batches),
				"batch_size":        len(batch.calls),
				"mode":              mode,
				"concurrency_limit": concurrencyLimit,
			})
			results = append(results, batchResults...)
			continue
		}
		batchResults := executeToolBatchSerial(ctx, executor, batch.calls, sessionID, turnID, sink, trace, hooks)
		EmitTurnSpan(ctx, "tool_execution_batch", time.Since(batchStartedAt), map[string]any{
			"batch_index":       batchIndex,
			"batch_count":       len(batches),
			"batch_size":        len(batch.calls),
			"mode":              mode,
			"concurrency_limit": 0,
		})
		results = append(results, batchResults...)
		if len(batchResults) > 0 && batchResults[len(batchResults)-1].FinalText != nil {
			break
		}
	}
	return results
}

func emitSchedulerEvents(batch toolCallBatch, batchIndex, batchCount, concurrencyLimit int, sessionID, turnID string, sink ToolLifecycleSink, trace TraceContext) {
	mode := "serial"
	limit := 0
	if batch.isConcurrencySafe {
		mode = "parallel"
		limit = concurrencyLimit
	}
	for i, call := range batch.calls {
		emitToolLifecycleEvent(sink, ToolLifecycleEvent{
			Type:       ToolLifecycleEventProgress,
			TS:         time.Now().UnixMilli(),
			SessionID:  sessionID,
			TurnID:     turnID,
			ToolCallID: call.ID,
			ToolName:   call.Name,
			Trace:      trace,
			Data: ToolSchedulerDecision{
				Kind:             ToolDecisionKindScheduler,
				Mode:             mode,
				BatchIndex:       batchIndex,
				BatchCount:       batchCount,
				BatchSize:        len(batch.calls),
				BatchPosition:    i,
				ConcurrencySafe:  batch.isConcurrencySafe,
				ConcurrencyLimit: limit,
			},
		})
	}
}

func hookInvokerFromOptions(hooks []turnhooks.Invoker) turnhooks.Invoker {
	if len(hooks) == 0 {
		return nil
	}
	return hooks[0]
}

func partitionToolCalls(executor ToolExecutor, calls []ToolCall) []toolCallBatch {
	if len(calls) == 0 {
		return nil
	}
	resolver, _ := executor.(toolTraitResolver)
	batches := make([]toolCallBatch, 0, len(calls))
	for _, call := range calls {
		isConcurrencySafe := false
		if resolver != nil {
			if traits, ok := resolver.EffectiveTraits(call); ok {
				isConcurrencySafe = traits.ConcurrencySafe && !traits.EndsTurn
			}
		}
		if isConcurrencySafe && len(batches) > 0 && batches[len(batches)-1].isConcurrencySafe {
			batches[len(batches)-1].calls = append(batches[len(batches)-1].calls, call)
			continue
		}
		batches = append(batches, toolCallBatch{isConcurrencySafe: isConcurrencySafe, calls: []ToolCall{call}})
	}
	return batches
}

func executeToolBatchParallel(ctx context.Context, executor ToolExecutor, calls []ToolCall, concurrencyLimit int, sessionID, turnID string, sink ToolLifecycleSink, trace TraceContext, hooksOpt ...turnhooks.Invoker) []ToolExecResult {
	hooks := hookInvokerFromOptions(hooksOpt)
	results := make([]ToolExecResult, len(calls))
	var wg sync.WaitGroup
	sem := make(chan struct{}, concurrencyLimit)
	for i, call := range calls {
		results[i].ToolCallID = call.ID
		wg.Add(1)
		go func(idx int, c ToolCall) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			results[idx] = executeSingleToolCall(ctx, executor, c, sessionID, turnID, sink, trace, hooks)
		}(i, call)
	}
	wg.Wait()
	return results
}

func executeToolBatchSerial(ctx context.Context, executor ToolExecutor, calls []ToolCall, sessionID, turnID string, sink ToolLifecycleSink, trace TraceContext, hooksOpt ...turnhooks.Invoker) []ToolExecResult {
	hooks := hookInvokerFromOptions(hooksOpt)
	results := make([]ToolExecResult, len(calls))
	for i, call := range calls {
		results[i] = executeSingleToolCall(ctx, executor, call, sessionID, turnID, sink, trace, hooks)
		if results[i].FinalText != nil {
			return results[:i+1]
		}
	}
	return results
}

func executeSingleToolCall(ctx context.Context, executor ToolExecutor, call ToolCall, sessionID, turnID string, sink ToolLifecycleSink, trace TraceContext, hooksOpt ...turnhooks.Invoker) ToolExecResult {
	hooks := hookInvokerFromOptions(hooksOpt)
	result := ToolExecResult{ToolCallID: call.ID}
	if err := ctx.Err(); err != nil {
		result.Content = "error: " + err.Error()
		return result
	}
	if sessionID == "" {
		sessionID = SessionIDFromContext(ctx)
	}
	loopAware, _ := executor.(toolLoopResolver)

	if _, duplicateErr := TrackToolMutationCall(ctx, call); duplicateErr != nil {
		decision := toolMutationDecisionFromError(duplicateErr)
		errMsg := duplicateErr.Error()
		result.Content = "error: " + errMsg
		emitToolLifecycleEvent(sink, ToolLifecycleEvent{
			Type:       ToolLifecycleEventProgress,
			TS:         time.Now().UnixMilli(),
			SessionID:  sessionID,
			TurnID:     turnID,
			ToolCallID: call.ID,
			ToolName:   call.Name,
			Trace:      trace,
			Data:       decision,
		})
		emitToolLifecycleEvent(sink, ToolLifecycleEvent{
			Type:       ToolLifecycleEventError,
			TS:         time.Now().UnixMilli(),
			SessionID:  sessionID,
			TurnID:     turnID,
			ToolCallID: call.ID,
			ToolName:   call.Name,
			Trace:      trace,
			Error:      errMsg,
			Data:       decision,
		})
		return result
	}

	if hooks != nil {
		originalArgs := call.Args
		safeCall := RedactToolCallForPersistence(executor, call)
		beforeResult, hookErr := hooks.EmitBeforeToolCall(ctx, turnhooks.BeforeToolCallEvent{
			BaseEvent:  turnhooks.BaseEvent{SessionID: sessionID, TurnID: turnID},
			ToolName:   call.Name,
			ToolCallID: call.ID,
			Args:       safeCall.Args,
		})
		if hookErr != nil {
			log.Printf("before_tool_call hook error tool=%s session=%s err=%v", call.Name, sessionID, hookErr)
		}
		if beforeResult != nil && !beforeResult.Approved {
			reason := beforeResult.RejectionReason
			if reason == "" {
				reason = "rejected by hook"
			}
			result.Content = "error: Tool call rejected: " + reason
			emitToolLifecycleEvent(sink, ToolLifecycleEvent{Type: ToolLifecycleEventError, TS: time.Now().UnixMilli(), SessionID: sessionID, TurnID: turnID, ToolCallID: call.ID, ToolName: call.Name, Trace: trace, Error: reason})
			return result
		}
		if beforeResult != nil && beforeResult.MutatedArgs != nil {
			call.Args = RestoreRedactedToolArgs(originalArgs, beforeResult.MutatedArgs)
		}
	}
	var loopResult toolloop.Result
	var loopEnabled bool
	if loopAware != nil {
		loopResult, loopEnabled = loopAware.PrepareLoopExecution(ctx, call)
		if loopEnabled && loopResult.Stuck {
			decision := ToolLoopDecision{
				Kind:           ToolDecisionKindLoopDetection,
				Scope:          "tool_call",
				Blocked:        loopResult.Level == toolloop.Critical,
				Level:          string(loopResult.Level),
				Detector:       string(loopResult.Detector),
				Count:          loopResult.Count,
				WarningKey:     loopResult.WarningKey,
				PairedToolName: loopResult.PairedToolName,
				Message:        loopResult.Message,
			}
			emitToolLifecycleEvent(sink, ToolLifecycleEvent{
				Type:       ToolLifecycleEventProgress,
				TS:         time.Now().UnixMilli(),
				SessionID:  sessionID,
				TurnID:     turnID,
				ToolCallID: call.ID,
				ToolName:   call.Name,
				Trace:      trace,
				Data:       decision,
			})
			if loopResult.Level == toolloop.Critical {
				log.Printf("toolloop: BLOCKED tool=%s session=%s detector=%s count=%d", call.Name, sessionID, loopResult.Detector, loopResult.Count)
				result.Content = "error: " + loopResult.Message
				result.LoopBlocked = true
				emitToolLifecycleEvent(sink, ToolLifecycleEvent{
					Type:       ToolLifecycleEventError,
					TS:         time.Now().UnixMilli(),
					SessionID:  sessionID,
					TurnID:     turnID,
					ToolCallID: call.ID,
					ToolName:   call.Name,
					Trace:      trace,
					Error:      loopResult.Message,
					Data:       decision,
				})
				return result
			}
			log.Printf("toolloop: WARNING tool=%s session=%s detector=%s count=%d", call.Name, sessionID, loopResult.Detector, loopResult.Count)
		}
	}
	startedAt := time.Now()
	interruptBehavior := ToolInterruptBehaviorBlock
	endsTurn := false
	if resolver, ok := executor.(toolTraitResolver); ok {
		if traits, traitsOK := resolver.EffectiveTraits(call); traitsOK {
			if traits.InterruptBehavior != "" {
				interruptBehavior = traits.InterruptBehavior
			}
			endsTurn = traits.EndsTurn
		}
	}
	emitToolLifecycleEvent(sink, ToolLifecycleEvent{
		Type:       ToolLifecycleEventStart,
		TS:         time.Now().UnixMilli(),
		SessionID:  sessionID,
		TurnID:     turnID,
		ToolCallID: call.ID,
		ToolName:   call.Name,
		Trace:      trace,
		Data: ToolInterruptPolicyDecision{
			Kind:              ToolDecisionKindInterruptPolicy,
			InterruptBehavior: interruptBehavior,
		},
	})
	if policyPtr, agentID := ToolPolicyFromContext(ctx); policyPtr != nil {
		decision := policyPtr.Evaluate(policy.ToolPolicyRequest{ToolName: call.Name, AgentID: agentID, Args: call.Args})
		if decision.Action == policy.ToolPolicyDeny || decision.Action == policy.ToolPolicyAsk {
			reason := decision.Reason
			if reason == "" {
				reason = fmt.Sprintf("tool policy returned %s", decision.Action)
			}
			prefix := "Tool call rejected by policy: "
			if decision.Action == policy.ToolPolicyAsk {
				prefix = "Tool call requires approval by policy: "
			}
			result.Content = "error: " + prefix + reason
			emitToolLifecycleEvent(sink, ToolLifecycleEvent{Type: ToolLifecycleEventError, TS: time.Now().UnixMilli(), SessionID: sessionID, TurnID: turnID, ToolCallID: call.ID, ToolName: call.Name, Trace: trace, Error: reason, Data: decision})
			return result
		}
	}

	execCtx := contextWithMutationTrackingSuppressed(ctx)
	execCtx = ContextWithToolLifecycle(execCtx, ToolLifecycleContext{Sink: sink, SessionID: sessionID, TurnID: turnID, ToolCallID: call.ID, ToolName: call.Name, Trace: trace})
	capture := &toolFileCapture{}
	value, execErr := executor.Execute(context.WithValue(execCtx, toolFileReceiptKey{}, capture), call)
	if execErr == nil {
		capture.mu.Lock()
		result.FileReceipt = capture.receipt
		capture.mu.Unlock()
	}
	if execErr != nil {
		errMsg := execErr.Error()
		var duplicateErr *DuplicateToolMutationError
		if errors.As(execErr, &duplicateErr) {
			decision := toolMutationDecisionFromError(duplicateErr)
			emitToolLifecycleEvent(sink, ToolLifecycleEvent{
				Type:       ToolLifecycleEventProgress,
				TS:         time.Now().UnixMilli(),
				SessionID:  sessionID,
				TurnID:     turnID,
				ToolCallID: call.ID,
				ToolName:   call.Name,
				Trace:      trace,
				Data:       decision,
			})
		}

		if hooks != nil {
			redactor := NewToolRedactor()
			safeCall := RedactToolCallForPersistence(executor, call)
			if hookErr := hooks.AfterToolCall(ctx, turnhooks.AfterToolCallEvent{BaseEvent: turnhooks.BaseEvent{SessionID: sessionID, TurnID: turnID}, ToolName: call.Name, ToolCallID: call.ID, Args: safeCall.Args, Result: redactor.RedactString(value), Error: redactor.RedactString(errMsg), DurationMS: time.Since(startedAt).Milliseconds()}); hookErr != nil {
				log.Printf("after_tool_call hook error tool=%s session=%s err=%v", call.Name, sessionID, hookErr)
			}
		}
		result.Content = "error: " + errMsg
		log.Printf("tool %s error: %v", call.Name, execErr)
		errorEvent := ToolLifecycleEvent{
			Type:       ToolLifecycleEventError,
			TS:         time.Now().UnixMilli(),
			SessionID:  sessionID,
			TurnID:     turnID,
			ToolCallID: call.ID,
			ToolName:   call.Name,
			Trace:      trace,
			Error:      errMsg,
		}
		if duplicateErr != nil {
			errorEvent.Data = toolMutationDecisionFromError(duplicateErr)
		}
		emitToolLifecycleEvent(sink, errorEvent)
		if loopAware != nil {
			loopAware.RecordLoopOutcome(ctx, call, value, errMsg)
		}
		if isCriticalToolError(execErr) {
			result.LoopBlocked = true
		}
		return result
	}
	if hooks != nil {
		redactor := NewToolRedactor()
		safeCall := RedactToolCallForPersistence(executor, call)
		if hookErr := hooks.AfterToolCall(ctx, turnhooks.AfterToolCallEvent{BaseEvent: turnhooks.BaseEvent{SessionID: sessionID, TurnID: turnID}, ToolName: call.Name, ToolCallID: call.ID, Args: safeCall.Args, Result: redactor.RedactString(value), DurationMS: time.Since(startedAt).Milliseconds()}); hookErr != nil {
			log.Printf("after_tool_call hook error tool=%s session=%s err=%v", call.Name, sessionID, hookErr)
		}
	}
	if loopAware != nil {
		loopAware.RecordLoopOutcome(ctx, call, value, "")
	}
	if endsTurn {
		finalText := value
		result.FinalText = &finalText
	}
	if loopEnabled && loopResult.Stuck && loopResult.Level == toolloop.Warning {
		value = "[LOOP DETECTION] " + loopResult.Message + "\n\n" + value
	}
	compaction := toolloop.CompactToolOutput(call.Name, value, toolloop.DefaultCompactionConfig())
	if compaction.Compacted {
		value = compaction.Output
		emitToolLifecycleEvent(sink, ToolLifecycleEvent{
			Type:       ToolLifecycleEventProgress,
			TS:         time.Now().UnixMilli(),
			SessionID:  sessionID,
			TurnID:     turnID,
			ToolCallID: call.ID,
			ToolName:   call.Name,
			Trace:      trace,
			Data: map[string]any{
				"kind":                  "tokenjuice_compaction",
				"original_bytes":        compaction.OriginalBytes,
				"compacted_bytes":       compaction.CompactedBytes,
				"preserved_error_lines": compaction.PreservedErrorLines,
				"notice":                compaction.Notice,
			},
		})
	}
	result.Content = value
	emitToolLifecycleEvent(sink, ToolLifecycleEvent{
		Type:       ToolLifecycleEventResult,
		TS:         time.Now().UnixMilli(),
		SessionID:  sessionID,
		TurnID:     turnID,
		ToolCallID: call.ID,
		ToolName:   call.Name,
		Trace:      trace,
		Result:     value,
	})
	return result
}

func toolMutationDecisionFromError(err *DuplicateToolMutationError) ToolMutationDecision {
	if err == nil {
		return ToolMutationDecision{}
	}
	return ToolMutationDecision{
		Kind:        ToolDecisionKindMutationDuplicate,
		Blocked:     true,
		Fingerprint: err.Fingerprint,
		Count:       err.Count,
		Message:     err.Error(),
	}
}

// forceSummary makes a final LLM call with Tools=nil, forcing the model to
// produce a text response. Any pending tool calls are executed first so the
// model has their results as context.
func forceSummary(ctx context.Context, cfg AgenticLoopConfig, messages []LLMMessage, pendingCalls []ToolCall, usage ProviderUsage) (*LLMResponse, []ConversationMessage, error) {
	log.Printf("%s: agentic loop exhausted, forcing summary", cfg.LogPrefix)

	var summaryDelta []ConversationMessage

	// Execute any remaining pending tool calls.
	if len(pendingCalls) > 0 && cfg.Executor != nil {
		refs := make([]ToolCallRef, len(pendingCalls))
		for i, c := range pendingCalls {
			refs[i] = ToolCallRefForPersistence(cfg.Executor, c)
		}
		summaryDelta = append(summaryDelta, ConversationMessage{Role: "assistant", ToolCalls: refs})
		// Append the assistant message with pending calls.
		messages = append(messages, LLMMessage{
			Role:      "assistant",
			ToolCalls: pendingCalls,
		})

		toolCtx := ContextWithToolPolicy(ctx, cfg.ToolPolicy, cfg.ToolPolicyAgentID)
		toolCtx, finishTools := cfg.SteeringControl.beginTools(toolCtx, cfg.Executor, pendingCalls)
		results := executeToolBatches(toolCtx, cfg.Executor, pendingCalls, cfg.SessionID, cfg.TurnID, cfg.ToolEventSink, cfg.Trace, cfg.HookInvoker)
		finishTools()
		for i, r := range results {
			messages = append(messages, LLMMessage{
				Role:       "tool",
				Content:    WrapExternalToolResultPromptData(pendingCalls[i].Name, r.Content),
				ToolCallID: r.ToolCallID,
			})
			summaryDelta = append(summaryDelta, ConversationMessage{
				Role:       "tool",
				Content:    r.Content,
				ToolCallID: r.ToolCallID,
			})
			if r.FinalText != nil {
				return &LLMResponse{Content: *r.FinalText, Usage: usage, Outcome: TurnOutcomeCompletedWithTools,
					StopReason: TurnStopReasonToolCompletion}, appendUnexecutedToolResults(summaryDelta, pendingCalls[i+1:]), nil
			}

		}
	}

	// Drain steering before the synthetic summary prompt so the summary
	// instruction remains the final user message.
	messages, _ = appendDrainedSteeringInput(ctx, messages, cfg.SessionID, cfg.SteeringDrain)

	// Add summary prompt.
	messages = append(messages, LLMMessage{
		Role:    "user",
		Content: "You have used all available tool calls. Please summarise your findings and give a final answer to the user now. Do not attempt any more tool calls.",
	})

	// Call without tools so the model MUST produce text.
	messages = pruneContextBeforeLLM(messages, cfg.LogPrefix, cfg.ContextWindowTokens)
	opts := cfg.Options
	summaryResp, err := chatWithTurnSpan(ctx, cfg, "force_summary", 0, GuardToolResultMessages(messages, cfg.ContextWindowTokens), nil, opts)
	if err != nil {
		log.Printf("%s: force-summary error: %v", cfg.LogPrefix, err)
		// Surface the provider failure. Partial history (executed pending tool
		// calls) is returned so the caller can preserve what actually happened
		// instead of disguising the failure as a successful summary.
		return nil, summaryDelta, fmt.Errorf("force-summary provider call failed: %w", err)
	}
	if summaryResp == nil || summaryResp.Content == "" {
		return nil, summaryDelta, fmt.Errorf("force-summary returned an empty response")
	}

	summaryResp.Usage = ProviderUsage{
		InputTokens:         usage.InputTokens + summaryResp.Usage.InputTokens,
		OutputTokens:        usage.OutputTokens + summaryResp.Usage.OutputTokens,
		CacheReadTokens:     usage.CacheReadTokens + summaryResp.Usage.CacheReadTokens,
		CacheCreationTokens: usage.CacheCreationTokens + summaryResp.Usage.CacheCreationTokens,
	}
	return summaryResp, summaryDelta, nil
}

func getMaxToolUseConcurrency() int {
	if v, err := strconv.Atoi(strings.TrimSpace(os.Getenv("CLAUDE_CODE_MAX_TOOL_USE_CONCURRENCY"))); err == nil && v > 0 {
		return v
	}
	return 10
}

func blockedOutcome(loopBlocked bool) TurnOutcome {
	if loopBlocked {
		return TurnOutcomeBlocked
	}
	return TurnOutcomeFailed
}

func blockedStopReason(loopBlocked bool) TurnStopReason {
	if loopBlocked {
		return TurnStopReasonLoopBlocked
	}
	return TurnStopReasonMaxIterations
}

// compressLargeToolResults truncates overly large tool result content to prevent
// historyDelta from consuming excessive memory in turns with many tool calls.
// Tool results larger than 20KB are replaced with a truncated summary.
func compressLargeToolResults(history []ConversationMessage) []ConversationMessage {
	const maxToolResultSize = 20 * 1024 // 20KB threshold
	const keepPrefix = 5000             // Keep first 5KB
	const keepSuffix = 1000             // Keep last 1KB

	for i := range history {
		if history[i].Role != "tool" {
			continue
		}
		if len(history[i].Content) <= maxToolResultSize {
			continue
		}

		// Compress large tool result: keep prefix + truncation notice + suffix
		prefix := history[i].Content[:keepPrefix]
		suffix := history[i].Content[len(history[i].Content)-keepSuffix:]
		truncated := len(history[i].Content) - keepPrefix - keepSuffix

		history[i].Content = fmt.Sprintf("%s\n\n[... %d characters truncated for history compression ...]\n\n%s",
			prefix, truncated, suffix)
	}

	return history
}

func isCriticalToolError(err error) bool {
	for current := err; current != nil; current = errors.Unwrap(current) {
		if strings.HasPrefix(current.Error(), "CRITICAL:") {
			return true
		}
	}
	return false
}

// generateWithAgenticLoop is a helper that providers call from Generate().
// It builds messages from the Turn, makes the initial call, and runs the
// agentic loop if needed. This eliminates the duplicated loop code from
// each provider.
func generateWithAgenticLoop(ctx context.Context, provider ChatProvider, turn Turn, providerSystemPrompt, logPrefix string) (ProviderResult, error) {
	return generateWithAgenticLoopOpts(ctx, provider, turn, providerSystemPrompt, logPrefix, nil)
}

// generateWithAgenticLoopStreaming mirrors generateWithAgenticLoop but streams
// each round's assistant text via onChunk when the ChatProvider supports it.
func generateWithAgenticLoopStreaming(ctx context.Context, provider ChatProvider, turn Turn, providerSystemPrompt, logPrefix string, onChunk func(string)) (ProviderResult, error) {
	return generateWithAgenticLoopOpts(ctx, provider, turn, providerSystemPrompt, logPrefix, onChunk)
}

func generateWithAgenticLoopOpts(ctx context.Context, provider ChatProvider, turn Turn, providerSystemPrompt, logPrefix string, onChunk func(string)) (ProviderResult, error) {
	profile := disabledPromptCacheProfile()
	if profileProvider, ok := provider.(promptCacheProfileProvider); ok {
		profile = profileProvider.PromptCacheProfile()
	}
	messages := buildLLMMessagesFromTurnWithProfile(turn, providerSystemPrompt, profile)
	opts := chatOptionsFromTurn(turn, profile)
	tools := turn.Tools

	// Pre-flight total budget gate: measure messages + tools together and
	// trim to fit. Individual zone budgets (system prompt, tools, dynamic
	// context) operate in isolation — this is the final coordination point
	// that catches overflow from the sum of all zones.
	preflight := preflightTurnRequest(turn, messages, tools)
	messages = preflight.Messages
	tools = preflight.Tools
	if preflight.HistoryTrimmed > 0 || preflight.ContextTruncated || preflight.ToolsDropped > 0 || preflight.SystemTruncated {
		log.Printf("%s: preflight gate trimmed to fit %d-token window: est=%d budget=%d history_trimmed=%d context_truncated=%v tools_dropped=%d sys_truncated=%v",
			logPrefix, turn.ContextWindowTokens, preflight.EstimatedTokens, preflight.BudgetTokens,
			preflight.HistoryTrimmed, preflight.ContextTruncated, preflight.ToolsDropped, preflight.SystemTruncated)
	}

	// If no executor or no tools, just do a single call.
	if turn.Executor == nil || len(tools) == 0 {
		spanCfg := AgenticLoopConfig{budgetTurn: turn, Provider: provider, SessionID: turn.SessionID, TurnID: turn.TurnID, LogPrefix: logPrefix, OnTextDelta: onChunk}
		resp, err := chatWithTurnSpan(ctx, spanCfg, "single_call", 0, messages, tools, opts)
		if err != nil {
			return ProviderResult{}, turnCancellationCause(ctx, err)
		}
		return llmResponseToProviderResult(resp), nil
	}

	// Run the agentic loop.
	maxIter := turn.MaxAgenticIterations // 0 = use model-tier default in RunAgenticLoop
	var loopDetectionConfig *toolloop.Config
	if provider, ok := turn.Executor.(loopDetectionConfigProvider); ok {
		loopDetectionConfig = provider.LoopDetectionConfig()
	}

	resp, err := RunAgenticLoop(ctx, AgenticLoopConfig{
		budgetTurn:           turn,
		Provider:             provider,
		InitialMessages:      messages,
		Tools:                tools,
		Executor:             turn.Executor,
		LoopDetectionConfig:  loopDetectionConfig,
		Options:              opts,
		MaxIterations:        maxIter,
		ForceText:            !turn.StopAtAgenticIterationLimit,
		LogPrefix:            logPrefix,
		OnTextDelta:          onChunk,
		SessionID:            turn.SessionID,
		TurnID:               turn.TurnID,
		ToolEventSink:        turn.ToolEventSink,
		ContextWindowTokens:  turn.ContextWindowTokens,
		Trace:                turn.Trace,
		LastAssistantTime:    turn.LastAssistantTime,
		DeferredTools:        turn.DeferredTools,
		HookInvoker:          turn.HookInvoker,
		ToolPolicy:           turn.ToolPolicy,
		ToolPolicyAgentID:    turn.ToolPolicyAgentID,
		SteeringDrain:        turn.SteeringDrain,
		SteeringControl:      turn.SteeringControl,
		TurnCheckpointSink:   turn.TurnCheckpointSink,
		ResumeCheckpoint:     turn.ResumeCheckpoint,
		ResumeCheckpointSafe: turn.ResumeCheckpointSafe,
	})
	if err != nil {
		return ProviderResult{}, err
	}

	result := llmResponseToProviderResult(resp)
	if result.Text == "" && len(result.ToolCalls) == 0 && result.StopReason != TurnStopReasonToolCompletion {
		return ProviderResult{}, fmt.Errorf("%s returned no content", logPrefix)
	}

	// Log cache hit ratio when cache tokens are reported by the provider.
	if u := result.Usage; u.CacheReadTokens > 0 || u.CacheCreationTokens > 0 {
		total := u.InputTokens + u.CacheReadTokens + u.CacheCreationTokens
		var pct float64
		if total > 0 {
			pct = float64(u.CacheReadTokens) / float64(total) * 100
		}
		log.Printf("%s: cache tokens read=%d created=%d (%.0f%% hit rate of %d total input)",
			logPrefix, u.CacheReadTokens, u.CacheCreationTokens, pct, total)
	}

	return result, nil
}
