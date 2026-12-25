package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"path/filepath"

	"metiq/internal/agent"
	subagentstore "metiq/internal/agent/subagent"
	"metiq/internal/autoreply"
	"metiq/internal/gateway/methods"
	gatewayws "metiq/internal/gateway/ws"
	mcppkg "metiq/internal/mcp"
	"metiq/internal/memory"
	"metiq/internal/store/state"
	cfgTimeouts "metiq/internal/timeouts"
)

type agentRunController struct {
	inputOwner         *gatewayws.OperatorInputOwner
	operatorChat       bool
	clientMessageID    string
	admittedAgentID    string
	runtimeConfig      *runtimeConfigStore
	sessionStore       *state.SessionStore
	transcriptRepo     *state.TranscriptRepository
	sessionRouter      *agent.AgentSessionRouter
	agentRegistry      *agent.AgentRuntimeRegistry
	defaultRuntime     agent.Runtime
	jobs               *agentJobRegistry
	steering           targetedSteering
	subagents          *SubagentRegistry
	emitEvent          func(string, any)
	daemonCtx          context.Context
	runWG              *sync.WaitGroup
	runMu              *sync.Mutex
	runClosed          *bool
	transcripts        *state.TranscriptRepository
	subagentTurn       *subagentExecution
	profileCredentials sessionProfileCredentials
	inputImages        []agent.ImageRef // validated inline media for this admission only
}

func currentAgentRunController() agentRunController {
	if controlServices != nil {
		return agentRunController{
			runtimeConfig:      controlServices.runtimeConfig,
			sessionStore:       controlServices.session.sessionStore,
			transcriptRepo:     controlServices.transcriptRepo,
			sessionRouter:      controlServices.session.sessionRouter,
			agentRegistry:      controlServices.session.agentRegistry,
			defaultRuntime:     controlServices.session.agentRuntime,
			jobs:               controlServices.session.agentJobs,
			steering:           targetedSteering{runs: controlServices.session.chatCancels, sessions: controlServices.session.sessionStore, sharing: controlServices.session.sessionCoordinator, docs: controlServices.docsRepo, transcripts: controlServices.transcriptRepo, config: controlServices.runtimeConfig},
			subagents:          controlServices.session.subagents,
			emitEvent:          controlServices.emitWSEvent,
			daemonCtx:          controlServices.lifecycleCtx,
			runWG:              controlServices.agentRunWG,
			runMu:              controlServices.agentRunMu,
			runClosed:          controlServices.agentRunClosed,
			transcripts:        controlServices.transcriptRepo,
			profileCredentials: sessionProfileCredentials{rings: controlServices.handlers.keyRings, secrets: controlServices.handlers.secretsStore},
		}
	}
	// Fallback: use package-level globals (test compatibility).
	return agentRunController{
		runtimeConfig:      controlRuntimeConfig,
		profileCredentials: sessionProfileCredentials{rings: controlKeyRings},
		sessionStore:       controlSessionStore,
		sessionRouter:      controlSessionRouter,
		agentRegistry:      controlAgentRegistry,
		defaultRuntime:     controlAgentRuntime,
		jobs:               controlAgentJobs,
		subagents:          controlSubagents,
	}
}

func (c agentRunController) runContext() context.Context {
	if c.daemonCtx != nil {
		return c.daemonCtx
	}
	return context.Background()
}

func (c agentRunController) Emit(event string, payload any) {
	if c.emitEvent != nil {
		c.emitEvent(event, payload)
		return
	}
	emitControlWSEvent(event, payload)
}

func resolveInboundChannelRuntime(configuredAgentID, sessionID string) (string, agent.Runtime) {
	return currentAgentRunController().resolveInboundChannelRuntime(configuredAgentID, sessionID)
}

func (c agentRunController) resolveInboundChannelRuntime(configuredAgentID, sessionID string) (string, agent.Runtime) {
	agentID := strings.TrimSpace(configuredAgentID)
	if agentID == "" && c.sessionRouter != nil {
		agentID = strings.TrimSpace(c.sessionRouter.Get(sessionID))
	}
	if agentID == "" {
		agentID = "main"
	}
	rt := c.defaultRuntime
	if c.agentRegistry != nil {
		if selected := c.agentRegistry.Get(agentID); selected != nil {
			rt = selected
		}
	}
	entry := sessionRuntimeSettings(c.sessionStore, sessionID)
	if entry.RuntimeMetadata().Pinned() {
		var cfg state.ConfigDoc
		if c.runtimeConfig != nil {
			cfg = c.runtimeConfig.Get()
		}
		pinned, _, err := c.profileCredentials.withPin(rt, cfg, agentID, entry)
		if err != nil {
			return agentID, sessionPinErrorRuntime{err}
		}
		rt = pinned
	}
	return agentID, rt
}

func applySessionsSpawn(ctx context.Context, req methods.SessionsSpawnRequest, cfg state.ConfigDoc, docsRepo *state.DocsRepository, memoryIndex memory.Store) (map[string]any, error) {
	return currentAgentRunController().applySessionsSpawn(ctx, req, cfg, docsRepo, memoryIndex)
}

func resolveMaxLiveSubagents(cfg state.ConfigDoc) int {
	maxLive := defaultMaxLiveSubagents
	if extra, ok := cfg.Extra["multitasking"].(map[string]any); ok {
		if v := positiveConfigInt(extra["max_live_subagents"]); v > 0 {
			maxLive = v
		}
	}
	if extra, ok := cfg.Extra["subagents"].(map[string]any); ok {
		if v := positiveConfigInt(extra["max_live"]); v > 0 {
			maxLive = v
		}
		if v := positiveConfigInt(extra["max_live_count"]); v > 0 {
			maxLive = v
		}
	}
	return maxLive
}

func positiveConfigInt(v any) int {
	switch n := v.(type) {
	case int:
		if n > 0 {
			return n
		}
	case int64:
		if n > 0 {
			return int(n)
		}
	case float64:
		if n > 0 {
			return int(n)
		}
	}
	return 0
}

func (c agentRunController) applySessionsSpawn(ctx context.Context, req methods.SessionsSpawnRequest, cfg state.ConfigDoc, docsRepo *state.DocsRepository, memoryIndex memory.Store) (map[string]any, error) {
	return c.spawnSubagent(ctx, req, cfg, docsRepo, memoryIndex, nil)
}

func (c agentRunController) spawnSubagent(ctx context.Context, req methods.SessionsSpawnRequest, cfg state.ConfigDoc, docsRepo *state.DocsRepository, memoryIndex memory.Store, previous *subagentstore.SubagentRunRecord) (map[string]any, error) {
	var err error
	req, err = req.Normalize()
	if err != nil {
		return nil, err
	}
	if req.Context != "" && req.Context != "isolated" && req.Context != "fork" {
		return nil, fmt.Errorf("context must be isolated or fork")
	}
	if req.Sandbox != "" && req.Sandbox != "inherit" && req.Sandbox != "require" {
		return nil, fmt.Errorf("sandbox must be inherit or require")
	}
	if c.defaultRuntime == nil || c.jobs == nil {
		return nil, fmt.Errorf("agent runtime not configured")
	}
	if c.subagents == nil {
		return nil, fmt.Errorf("subagent registry not initialised")
	}
	if removed := c.subagents.CleanupStale(time.Now()); removed > 0 {
		log.Printf("subagent registry stale cleanup removed=%d", removed)
	}
	if req.AgentID == "" && req.ParentSessionID != "" {
		req.AgentID = c.subagentCreatorID(ctx, req.ParentSessionID)
	}
	exec, err := prepareSubagentExecution(ctx, c, req, cfg, docsRepo, previous)
	if err != nil {
		return nil, err
	}
	var rt agent.Runtime
	if c.agentRegistry != nil && exec.agentID != "" {
		rt = c.agentRegistry.Get(exec.agentID)
	}
	if rt == nil {
		rt = c.defaultRuntime
	}
	if rt == nil {
		return nil, fmt.Errorf("agent runtime not configured")
	}

	resolvedAgentID := exec.agentID
	var parentRunID, parentConversationID string
	if c.sessionStore != nil {
		if parent, ok := c.sessionStore.Get(req.ParentSessionID); ok {
			parentRunID, parentConversationID = parent.ActiveRunID, parent.SessionID
		}
	}
	orch := &subagentstore.Orchestrator{}
	rec, err := orch.SpawnManaged(ctx, subagentstore.SpawnRequest{
		AgentID: resolvedAgentID, ParentSessionID: req.ParentSessionID, Task: req.Message,
	}, subagentstore.ManagedLifecycle{
		Admit: func(record subagentstore.SubagentRunRecord) (subagentstore.SubagentRunRecord, error) {
			record.ParentRunID, record.ParentConversationID = parentRunID, parentConversationID
			record.Managed = exec.options
			if previous != nil {
				record.PreviousRunID, record.ChildSessionKey = previous.RunID, previous.ChildSessionKey
			}
			if parentRunID == "" {
				record.ParentRunID = agent.RunIDFromContext(ctx)
			}
			admitted, err := c.subagents.admit(record, resolveMaxLiveSubagents(cfg))
			if err == nil {
				record.Depth, record.StartedAt, record.Generation = admitted.Depth, admitted.StartedAt, admitted.Generation
			}
			return record, err
		},
		Launch: func(record subagentstore.SubagentRunRecord) error {
			return c.launchSubagent(ctx, record, docsRepo, memoryIndex, rt, exec)
		},
		Refuse: func(runID string, err error) { c.subagents.Finish(runID, "", err.Error()) },
	})
	if err != nil {
		return nil, err
	}
	return methods.ApplyCompatResponseAliases(map[string]any{
		"run_id": rec.RunID, "session_id": rec.ChildSessionKey,
		"parent_session_id": rec.RequesterSessionKey, "depth": rec.Depth,
		"status": "accepted", "accepted_at": rec.StartedAt, "generation": rec.Generation,
	}), nil
}

func (c agentRunController) launchSubagent(ctx context.Context, record subagentstore.SubagentRunRecord, docsRepo *state.DocsRepository, memoryIndex memory.Store, rt agent.Runtime, exec *subagentExecution) error {
	runID, sessionID, resolvedAgentID := record.RunID, record.ChildSessionKey, record.AgentID
	if exec.options.Tools != nil {
		rt = filterRuntimeByAllowedTools(rt, explicitSubagentToolSet(exec.options.Tools))
	}
	agentReq := methods.AgentRequest{
		SessionID: sessionID, Message: record.Task,
		MemoryScope: state.AgentMemoryScope(exec.options.MemoryScope), TimeoutMS: exec.options.TimeoutMS,
	}
	if docsRepo != nil && record.PreviousRunID == "" {
		if _, err := docsRepo.PutSession(ctx, sessionID, state.SessionDoc{Version: 1, SessionID: sessionID, SandboxRequirement: exec.options.Sandbox, Meta: map[string]any{"session_mode": "private"}}); err != nil {
			return fmt.Errorf("persist child sandbox policy: %w", err)
		}
	}
	if c.sessionStore != nil {
		se := c.sessionStore.GetOrNew(sessionID)
		se.AgentID = resolvedAgentID
		se.SpawnedBy = "sessions.spawn"
		se.MemoryScope = agentReq.MemoryScope
		if parentEntry, ok := c.sessionStore.Get(record.RequesterSessionKey); ok {
			if strings.TrimSpace(parentEntry.ActiveTaskID) != "" {
				se.ParentTaskID = strings.TrimSpace(parentEntry.ActiveTaskID)
				se.ParentRunID = strings.TrimSpace(parentEntry.ActiveRunID)
			}
		}
		if putErr := c.sessionStore.Put(sessionID, se); putErr != nil {
			return fmt.Errorf("persist child session %s: %w", sessionID, putErr)
		}
	}

	jobs := c.jobs
	subagents := c.subagents
	if capable, ok := rt.(interface{ SupportsSteering() bool }); ok && capable.SupportsSteering() {
		exec.mailboxes = autoreply.NewSteeringMailboxRegistry(subagentQueueSettings.Cap, subagentQueueSettings.Drop)
	}
	c.daemonCtx, exec.cancel = context.WithCancel(c.runContext())
	c.subagentTurn = exec
	subagents.mu.Lock()
	subagents.controls[runID] = exec
	subagents.mu.Unlock()
	jobs.Begin(runID, sessionID)
	return c.launchManagedRun(runID, agentReq, rt, nil, nil, memoryIndex, jobs, func(final agentJobSnapshot, found bool) {
		exec.cancel()
		if !found {
			final.Err = "subagent worker outcome unavailable"
		}
		subagents.Finish(runID, final.Result, final.Err)
	})
}

type agentRunFinalizer func(final agentJobSnapshot, found bool)

func (c agentRunController) launchManagedRun(runID string, req methods.AgentRequest, primary agent.Runtime, fallbacks []agent.Runtime, runtimeLabels []string, memoryIndex memory.Store, jobs *agentJobRegistry, finalizer agentRunFinalizer) error {
	if strings.TrimSpace(runID) == "" {
		return fmt.Errorf("agent run id required")
	}
	if primary == nil {
		return fmt.Errorf("agent runtime not configured")
	}
	if jobs == nil {
		jobs = c.jobs
	}
	if jobs == nil {
		return fmt.Errorf("agent job registry not configured")
	}
	baseCtx := c.runContext()
	if c.runMu != nil {
		c.runMu.Lock()
	}
	var launchErr error
	if c.runClosed != nil && *c.runClosed {
		launchErr = context.Canceled
	}
	if launchErr == nil {
		launchErr = baseCtx.Err()
	}
	if launchErr != nil {
		if c.runMu != nil {
			c.runMu.Unlock()
		}
		jobs.Finish(runID, "", launchErr)
		if final, found := jobs.Get(runID); finalizer != nil {
			finalizer(final, found)
		}
		return launchErr
	}
	releaseChat, releaseProjection := func() {}, func() {}
	if c.operatorChat {
		var acquired bool
		baseCtx, releaseChat, acquired = c.steering.runs.begin(req.SessionID, baseCtx, false)
		if !acquired {
			if c.runMu != nil {
				c.runMu.Unlock()
			}
			return fmt.Errorf("session already has an active run")
		}
		releaseProjection = c.steering.runs.trackProjectedChatRun(req.SessionID, runID, c.runAgentID(req.SessionID))
	}
	tracked := c.runWG != nil
	if c.runWG != nil {
		c.runWG.Add(1)
	}
	if c.runMu != nil {
		c.runMu.Unlock()
	}
	go func(ctrl agentRunController) {
		if tracked {
			defer ctrl.runWG.Done()
		}
		defer releaseChat()
		defer releaseProjection()
		ctrl.executeAgentRunWithFallbacks(baseCtx, runID, req, primary, fallbacks, runtimeLabels, memoryIndex, jobs)
		if final, found := jobs.Get(runID); found {
			if finalizer != nil {
				finalizer(final, found)
			}
		} else if finalizer != nil {
			finalizer(agentJobSnapshot{}, false)
		}
	}(c)
	return nil
}

func isRetryableAgentError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "429") ||
		strings.Contains(msg, "rate_limit") ||
		strings.Contains(msg, "rate limit") ||
		strings.Contains(msg, "context_length_exceeded") ||
		strings.Contains(msg, "context length") ||
		strings.Contains(msg, "too many tokens") ||
		strings.Contains(msg, "model_not_found")
}

func executeAgentRun(runID string, req methods.AgentRequest, runtime agent.Runtime, memoryIndex memory.Store, jobs *agentJobRegistry) {
	currentAgentRunController().executeAgentRun(runID, req, runtime, memoryIndex, jobs)
}

func (c agentRunController) executeAgentRun(runID string, req methods.AgentRequest, runtime agent.Runtime, memoryIndex memory.Store, jobs *agentJobRegistry) {
	c.executeAgentRunWithFallbacks(c.runContext(), runID, req, runtime, nil, nil, memoryIndex, jobs)
}

type agentRunAttemptResult struct {
	Result         *agent.TurnResult
	Err            error
	FallbackUsed   bool
	FallbackFrom   string
	FallbackTo     string
	FallbackReason string
}

func runAgentTurnWithFallbacks(baseCtx context.Context, req methods.AgentRequest, primary agent.Runtime, fallbacks []agent.Runtime, runtimeLabels []string, memoryIndex memory.Store) agentRunAttemptResult {
	return currentAgentRunController().runAgentTurnWithFallbacks(baseCtx, req, primary, fallbacks, runtimeLabels, memoryIndex, nil)
}

func (c agentRunController) runAgentTurnWithFallbacks(baseCtx context.Context, req methods.AgentRequest, primary agent.Runtime, fallbacks []agent.Runtime, runtimeLabels []string, memoryIndex memory.Store, output *gatewayws.RuntimeChatProjection) agentRunAttemptResult {
	if memory.SessionForgotten(memoryIndex, req.SessionID) {
		return agentRunAttemptResult{Err: memory.ErrSessionForgotten}
	}
	if primary == nil {
		return agentRunAttemptResult{Err: fmt.Errorf("agent runtime not configured")}
	}
	timeout := time.Duration(req.TimeoutMS) * time.Millisecond
	if timeout <= 0 {
		if c.runtimeConfig != nil {
			timeout = cfgTimeouts.SubagentDefault(c.runtimeConfig.Get().Timeouts)
		} else {
			timeout = cfgTimeouts.SubagentDefault(state.ConfigDoc{}.Timeouts)
		}
	}
	ctx, cancel := context.WithTimeout(baseCtx, timeout)
	defer cancel()

	agentID := c.runAgentID(req.SessionID)

	c.Emit(gatewayws.EventAgentStatus, gatewayws.AgentStatusPayload{
		TS:      time.Now().UnixMilli(),
		AgentID: agentID,
		Status:  "thinking",
		Session: req.SessionID,
	})
	defer func() {
		c.Emit(gatewayws.EventAgentStatus, gatewayws.AgentStatusPayload{
			TS:      time.Now().UnixMilli(),
			AgentID: agentID,
			Status:  "idle",
			Session: req.SessionID,
		})
	}()

	cfg := state.ConfigDoc{}
	if c.runtimeConfig != nil {
		cfg = c.runtimeConfig.Get()
	}
	entry := sessionRuntimeSettings(c.sessionStore, req.SessionID)
	var pinnedModel string
	if entry.RuntimeMetadata().Pinned() {
		pinned, model, err := c.profileCredentials.withPin(primary, cfg, agentID, entry)
		if err != nil {
			return agentRunAttemptResult{Err: err}
		}
		primary, pinnedModel = pinned, model
		fallbacks = nil // An explicit pin forbids changing the model or profile.
	}
	runtimesToTry := append([]agent.Runtime{primary}, fallbacks...)
	scopeCtx := resolveMemoryScopeContext(ctx, cfg, nil, c.sessionStore, req.SessionID, agentID, req.MemoryScope)
	workspace := workspaceDirForAgent(cfg, agentID)
	if c.inputOwner != nil && filepath.IsAbs(workspace) {
		ctx = mcppkg.WithAttendedCallbacks(ctx, mcppkg.CallbackOptions{
			Identity: mcppkg.CallbackIdentity{Principal: c.inputOwner.Subject(), Workspace: workspace},
			UI:       gatewayMCPInput{owner: c.inputOwner, session: req.SessionID, run: agent.RunIDFromContext(ctx)},
		})
	}
	if c.subagentTurn != nil && (!scopeCtx.Enabled() || scopeCtx.Scope == state.AgentMemoryScopeLocal) {
		// Disabled memory scopes otherwise fall back to unscoped recall.
		scopeCtx = memory.ScopedContext{Scope: state.AgentMemoryScopeLocal, AgentID: agentID, SessionID: req.SessionID}
		workspace = ""
	}
	persistSessionMemoryScope(c.sessionStore, req.SessionID, agentID, scopeCtx.Scope)
	ctx = contextWithMemoryScope(ctx, scopeCtx)
	prepared := buildAgentRunTurn(ctx, req, memoryIndex, scopeCtx, workspace, c.sessionStore)
	channel, thinking := "nostr", entry.ThinkingLevel
	if editor, ok := ctx.Value(editorTurnKey{}).(editorTurn); ok {
		channel = "editor-acp"
		if editor.session.Thinking != "" {
			thinking = editor.session.Thinking
		}
		for _, msg := range editor.session.History {
			prepared.Turn.History = append(prepared.Turn.History, agent.ConversationMessage{Role: msg.Role, Content: msg.Text})
		}
	}
	prepared = applyPromptEnvelopeToPreparedTurn(prepared, turnPromptBuilderParams{Config: cfg, SessionID: req.SessionID, WorkingDir: sessionPromptWorkingDir(c.sessionStore, req.SessionID), AgentID: agentID, Channel: channel, StaticSystemPrompt: prepared.Turn.StaticSystemPrompt, Context: prepared.Turn.Context, Tools: prepared.Turn.Tools, SessionThinkingLevel: thinking, SessionModel: pinnedModel})
	turn := prepared.Turn
	turn.Images = append(turn.Images, c.inputImages...)
	if c.operatorChat {
		entries, err := c.transcriptRepo.ListSessionAll(ctx, req.SessionID)
		if err != nil {
			return agentRunAttemptResult{Err: err}
		}
		for _, e := range entries[max(0, len(entries)-50):] {
			if (e.Role == "user" || e.Role == "assistant") && e.Meta["message_kind"] != "tool_call" {
				turn.History = append(turn.History, agent.ConversationMessage{Role: e.Role, Content: e.Text})
			}
		}
		if err := c.persistOperatorChatMessage(ctx, req.SessionID, agent.RunIDFromContext(ctx), "user", req.Message); err != nil {
			return agentRunAttemptResult{Err: err}
		}
		turn.ToolEventSink = toolLifecycleEmitter(c, agentID)
	}
	if err := preparePluginTurn(ctx, controlHookInvoker, agentID, &turn); err != nil {
		return agentRunAttemptResult{Err: err}
	}
	if c.subagentTurn == nil {
		if err := applySkillInvocation(&turn, cfg, agentID, workspace); err != nil {
			return agentRunAttemptResult{Err: err}
		}
		if err := applySessionLibrarySkills(&turn, c.sessionStore, entry, cfg, workspace); err != nil {
			return agentRunAttemptResult{Err: err}
		}
		defer c.steering.bind(ctx, &turn, req.SessionID, entry.SessionID, agent.RunIDFromContext(ctx), agentID)()
	} else {
		defer c.steering.runs.trackProjectedChatRun(req.SessionID, agent.RunIDFromContext(ctx), agentID)()
	}
	turn.Reasoning = sessionReasoningPolicy(cfg, agentID, entry)
	if c.subagentTurn != nil {
		c.subagentTurn.decorateTurn(&turn, agent.RunIDFromContext(ctx))
	}
	toolMayHaveRun := trackTurnToolActivity(&turn)
	var result *agent.TurnResult
	var lastErr error
	attempt := agentRunAttemptResult{}
	turnStartedAt := time.Now()
	turnID := agent.RunIDFromContext(ctx)
	if turnID == "" {
		turnID = turn.TurnID
	}
	usage := &agent.UsageRecorder{}
	ctx = agent.WithUsageRecorder(ctx, usage)
	defer func() {
		var terminal agent.TurnResult
		if result != nil {
			terminal = *result
		}
		recordTerminalUsage(ctx, c.transcriptRepo, req.SessionID, turnID, time.Now(), terminal, attempt.Err, usage)
	}()
	for i, rt := range runtimesToTry {
		if rt == nil {
			continue
		}
		if lastErr != nil {
			if ctx.Err() != nil {
				lastErr = ctx.Err()
				break
			}
			output.RetryAttempt(i+1, len(runtimesToTry), lastErr)
		}
		var r agent.TurnResult
		r, lastErr = processTurnWithChatOutput(ctx, rt, turn, output)
		if lastErr == nil && c.subagentTurn != nil {
			if ctx.Err() != nil {
				lastErr = ctx.Err()
			} else {
				lastErr = c.subagentTurn.validateResult(r.Text)
			}
		}
		if lastErr == nil {
			if i > 0 {
				attempt.FallbackUsed = true
				attempt.FallbackFrom = runtimeLabelAt(runtimeLabels, i-1)
				attempt.FallbackTo = runtimeLabelAt(runtimeLabels, i)
			}
			result = &r

			// ── Commitment Guard: detect unbacked promises ──────────────────
			// Build commitment state from tool traces and apply the guard to
			// warn users when the agent makes promises without concrete actions.
			commitState := agent.BuildCommitmentStateFromTraces(result.ToolTraces)
			if guardedText, modified := agent.ApplyCommitmentGuard(result.Text, commitState); modified && (c.subagentTurn == nil || c.subagentTurn.schema == nil) {
				result.Text = guardedText
			}
			break
		}
		if ctx.Err() != nil {
			lastErr = ctx.Err()
			break
		}
		partial, _ := agent.PartialTurnResult(lastErr)
		if i < len(runtimesToTry)-1 && !toolMayHaveRun.Load() && len(r.ToolTraces) == 0 && len(partial.ToolTraces) == 0 &&
			!errors.Is(lastErr, context.Canceled) && !errors.Is(lastErr, context.DeadlineExceeded) && isRetryableAgentError(lastErr) {
			log.Printf("executeAgentRun session=%s fallback attempt %d/%d err=%v", req.SessionID, i+1, len(runtimesToTry)-1, lastErr)
			if attempt.FallbackReason == "" {
				attempt.FallbackReason = strings.TrimSpace(lastErr.Error())
			}
			continue
		}
		break
	}

	if lastErr != nil {
		turnTelemetry := buildTurnTelemetry(turnID, turnStartedAt, time.Now(), agent.TurnResult{}, lastErr, attempt.FallbackUsed, attempt.FallbackFrom, attempt.FallbackTo, attempt.FallbackReason, false)
		persistTurnTelemetry(c.sessionStore, req.SessionID, turnTelemetry)
		c.Emit(gatewayws.EventTurnResult, turnTelemetryPayload(agentID, req.SessionID, turnTelemetry))
		attempt.Err = lastErr
		return attempt
	}
	if result == nil {
		err := fmt.Errorf("all runtimes returned nil result")
		turnTelemetry := buildTurnTelemetry(turnID, turnStartedAt, time.Now(), agent.TurnResult{}, err, attempt.FallbackUsed, attempt.FallbackFrom, attempt.FallbackTo, attempt.FallbackReason, false)
		persistTurnTelemetry(c.sessionStore, req.SessionID, turnTelemetry)
		c.Emit(gatewayws.EventTurnResult, turnTelemetryPayload(agentID, req.SessionID, turnTelemetry))
		attempt.Err = err
		return attempt
	}
	commitMemoryRecallArtifacts(c.sessionStore, req.SessionID, prepared.Turn.TurnID, prepared.MemoryRecallSample, prepared.SurfacedFileMemory)
	if c.sessionStore != nil {
		se := c.sessionStore.GetOrNew(req.SessionID)
		if attempt.FallbackUsed {
			se.FallbackFrom = attempt.FallbackFrom
			se.FallbackTo = attempt.FallbackTo
			se.FallbackReason = truncateRunes(attempt.FallbackReason, 200)
			se.FallbackAt = time.Now().UnixMilli()
		} else {
			se.FallbackFrom = ""
			se.FallbackTo = ""
			se.FallbackReason = ""
			se.FallbackAt = 0
		}
		if putErr := c.sessionStore.Put(req.SessionID, se); putErr != nil {
			log.Printf("session store put failed session=%s: %v", req.SessionID, putErr)
		}
	}
	turnTelemetry := buildTurnTelemetry(turnID, turnStartedAt, time.Now(), *result, nil, attempt.FallbackUsed, attempt.FallbackFrom, attempt.FallbackTo, attempt.FallbackReason, false)
	persistTurnTelemetry(c.sessionStore, req.SessionID, turnTelemetry)
	c.Emit(gatewayws.EventTurnResult, turnTelemetryPayload(agentID, req.SessionID, turnTelemetry))
	if c.operatorChat {
		if err := ctx.Err(); err != nil {
			attempt.Err = err
			return attempt
		}
		if strings.TrimSpace(result.Text) != "" {
			if err := c.persistOperatorChatMessage(ctx, req.SessionID, agent.RunIDFromContext(ctx), "assistant", result.Text); err != nil {
				attempt.Err = err
				return attempt
			}
		}
	}
	attempt.Result = result
	return attempt
}

func executeAgentRunWithFallbacks(baseCtx context.Context, runID string, req methods.AgentRequest, primary agent.Runtime, fallbacks []agent.Runtime, runtimeLabels []string, memoryIndex memory.Store, jobs *agentJobRegistry) {
	currentAgentRunController().executeAgentRunWithFallbacks(baseCtx, runID, req, primary, fallbacks, runtimeLabels, memoryIndex, jobs)
}

func (c agentRunController) executeAgentRunWithFallbacks(baseCtx context.Context, runID string, req methods.AgentRequest, primary agent.Runtime, fallbacks []agent.Runtime, runtimeLabels []string, memoryIndex memory.Store, jobs *agentJobRegistry) {
	var output *gatewayws.RuntimeChatProjection
	defer func() {
		if r := recover(); r != nil {
			log.Printf("panic in executeAgentRun runID=%s panic=%v", runID, r)
			err := fmt.Errorf("agent runtime panic: %v", r)
			output.Finish(agent.TurnResult{}, err)
			if jobs != nil {
				jobs.Finish(runID, "", err)
			}
		}
	}()

	if jobs == nil {
		jobs = c.jobs
	}
	if jobs == nil {
		return
	}
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	baseCtx = agent.ContextWithRunID(baseCtx, runID)
	agentID := c.runAgentID(req.SessionID)
	output = gatewayws.NewRuntimeChatProjection(gatewayws.NewChatStream(c, runID, req.SessionID, agentID), c, agentID)
	output.Start()
	attempt := c.runAgentTurnWithFallbacks(baseCtx, req, primary, fallbacks, runtimeLabels, memoryIndex, output)
	if c.subagentTurn != nil {
		c.subagents.mu.Lock()
		if c.subagentTurn.stopping && attempt.Err == nil {
			attempt.Err = context.Canceled
		}
		c.subagentTurn.stopping = true
		c.subagents.mu.Unlock()
	}
	if attempt.FallbackUsed {
		jobs.SetFallback(runID, attempt.FallbackFrom, attempt.FallbackTo, attempt.FallbackReason)
	}
	if attempt.Err != nil {
		output.Finish(agent.TurnResult{}, attempt.Err)
		jobs.Finish(runID, "", attempt.Err)
		return
	}
	if attempt.Result == nil {
		err := fmt.Errorf("all runtimes returned nil result")
		output.Finish(agent.TurnResult{}, err)
		jobs.Finish(runID, "", err)
		return
	}
	output.Finish(*attempt.Result, nil)
	jobs.Finish(runID, attempt.Result.Text, nil)
}

func (c agentRunController) persistOperatorChatMessage(ctx context.Context, session, run, role, text string) error {
	meta := map[string]any{"run_id": run}
	if role == "user" && c.clientMessageID != "" {
		meta["client_message_id"] = c.clientMessageID
	}
	_, err := c.transcriptRepo.PutEntry(ctx, state.TranscriptEntryDoc{
		SessionID: session, EntryID: "turn:" + run + ":" + role, Role: role, Text: text,
		Meta: meta,
	})
	return err
}

func (c agentRunController) runAgentID(sessionID string) string {
	if c.admittedAgentID != "" {
		return c.admittedAgentID
	}
	if c.subagentTurn != nil {
		return c.subagentTurn.agentID
	}
	if c.sessionRouter != nil {
		if id := c.sessionRouter.Get(sessionID); id != "" {
			return id
		}
	}
	return "main"
}

// A started tool may have changed external state even if it returned an error
// or the runtime never produced a completed trace. Fail closed on replay.
func trackTurnToolActivity(turn *agent.Turn) *atomic.Bool {
	var started atomic.Bool
	next := turn.ToolEventSink
	turn.ToolEventSink = func(evt agent.ToolLifecycleEvent) {
		switch evt.Type {
		case agent.ToolLifecycleEventStart, agent.ToolLifecycleEventResult, agent.ToolLifecycleEventError:
			started.Store(true)
		}
		if next != nil {
			next(evt)
		}
	}
	return &started
}

func processTurnWithChatOutput(ctx context.Context, rt agent.Runtime, turn agent.Turn, output *gatewayws.RuntimeChatProjection) (agent.TurnResult, error) {
	return agent.CaptureRuntimeUsage(ctx, func() (agent.TurnResult, error) {
		if output != nil {
			turn.RuntimeEventSink = output.RuntimeEventSink()
			if sr, ok := rt.(agent.StreamingRuntime); ok {
				return sr.ProcessTurnStreaming(ctx, turn, output.LegacyDelta)
			}
		}
		return rt.ProcessTurn(ctx, turn)
	})
}

func runtimeLabelAt(labels []string, idx int) string {
	if idx < 0 || idx >= len(labels) {
		if idx == 0 {
			return "primary"
		}
		return fmt.Sprintf("fallback-%d", idx)
	}
	if strings.TrimSpace(labels[idx]) == "" {
		if idx == 0 {
			return "primary"
		}
		return fmt.Sprintf("fallback-%d", idx)
	}
	return strings.TrimSpace(labels[idx])
}
