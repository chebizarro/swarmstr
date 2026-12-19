package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"

	"metiq/internal/agent"
	toolbuiltin "metiq/internal/agent/toolbuiltin"
	hookspkg "metiq/internal/hooks"
	pluginhooks "metiq/internal/plugins/hooks"
	"metiq/internal/plugins/registry"
	"metiq/internal/store/state"
	"metiq/internal/workspace"
)

type turnPromptBuilderParams struct {
	WorkingDir           string // from the caller's captured session state
	Config               state.ConfigDoc
	SessionID            string
	AgentID              string
	Channel              string
	SelfPubkey           string
	SelfNPub             string
	StaticSystemPrompt   string
	Context              string
	Tools                []agent.ToolDefinition
	SessionThinkingLevel string
	SessionModel         string
}

type builtTurnPrompt struct {
	StaticSystemPrompt  string
	Context             string
	ContextWindowTokens int
}

func applyPromptEnvelopeToPreparedTurn(prepared preparedAgentRunTurn, params turnPromptBuilderParams) preparedAgentRunTurn {
	envelope := buildTurnPromptEnvelope(params)
	prepared.Turn.StaticSystemPrompt = envelope.StaticSystemPrompt
	prepared.Turn.Context = envelope.Context
	prepared.Turn.ContextWindowTokens = envelope.ContextWindowTokens
	return prepared
}

func sessionPromptWorkingDir(sessions *state.SessionStore, sessionID string) string {
	if sessions != nil && sessionID != "" {
		if entry, ok := sessions.Get(sessionID); ok {
			return entry.SpawnedWorkspace
		}
	}
	return ""
}

func buildTurnPromptEnvelope(params turnPromptBuilderParams) builtTurnPrompt {
	agentID := defaultAgentID(params.AgentID)
	currentGen := promptConfigGeneration.Load()
	wsDir, agentSystemPrompt, agentModel, agentThinkingLevel := resolvePromptAgentConfig(params.Config, agentID)
	bootstrapRoot, workingDir, bootstrapPathErr := agent.ResolveProjectBootstrapPaths(wsDir, strings.TrimSpace(params.WorkingDir))
	// The cached stable prompt bakes the effective thinking level into its
	// Runtime section (the slow path folds SessionThinkingLevel into the stable
	// context below). Key the cache on the session thinking level so a
	// mid-session thinking-level change invalidates the warm entry instead of
	// silently reusing the level captured at first cache fill (swarmstr-2yhb).
	cacheKey := promptSectionCacheKey(agentID, params.SessionThinkingLevel) + "\x00" + bootstrapRoot + "\x00" + workingDir
	if params.SessionModel != "" {
		cacheKey += "\x00" + params.SessionModel
	}

	// ── Fast path: check prompt section cache ───────────────────────────────
	// The static system prompt (bootstrap + agent system prompt + stable
	// runtime context) is identical between turns for the same agent unless
	// config changes. Cache it to improve provider prompt cache hit rates.
	if cached, ok := globalPromptSectionCache.get(cacheKey, currentGen); ok && bootstrapPathErr == nil {
		// Cache hit — only recompute per-turn portions (tools, time).
		contextBudget := agent.ComputeContextBudget(
			agent.ProfileFromContextWindowTokens(cached.contextWindowTokens))

		turnTools := params.Tools
		if len(turnTools) > 0 {
			turnTools = agent.FitToolDefinitions(turnTools, contextBudget, agent.DefaultCriticalToolNames())
		}

		// Append the per-turn tool summary to the cached static prompt.
		staticPrompt := cached.staticSystemPrompt
		if toolSection := buildToolSummarySection(turnTools); toolSection != "" {
			staticPrompt = joinPromptSections(staticPrompt, toolSection)
		}

		// Enforce system prompt budget.
		if enforced, truncated := agent.EnforceSystemPromptBudget(staticPrompt, contextBudget); truncated {
			log.Printf("context-budget: system prompt truncated from %d to %d chars (budget=%d)",
				len(staticPrompt), len(enforced), contextBudget.SystemPromptMax)
			staticPrompt = enforced
		}

		contextText := joinPromptSections(params.Context, buildTurnRuntimeDynamicContext())
		// Enforce dynamic context budget.
		if enforced, truncated := agent.EnforceDynamicContextBudget(contextText, contextBudget); truncated {
			log.Printf("context-budget: dynamic context truncated from %d to %d chars (budget=%d)",
				len(contextText), len(enforced), contextBudget.DynamicContextMax)
			contextText = enforced
		}

		return builtTurnPrompt{
			StaticSystemPrompt:  staticPrompt,
			Context:             contextText,
			ContextWindowTokens: cached.contextWindowTokens,
		}
	}

	// ── Slow path: full computation ─────────────────────────────────────────
	if level := strings.TrimSpace(params.SessionThinkingLevel); level != "" && level != "inherit" {
		agentThinkingLevel = level
	}
	if params.SessionModel != "" {
		agentModel = params.SessionModel
	}
	if params.SelfNPub == "" && params.SelfPubkey != "" {
		params.SelfNPub = toolbuiltin.NostrNPubFromHex(params.SelfPubkey)
	}

	// ── Context budget resolution ───────────────────────────────────────────
	ctxWindow := contextWindowForAgent(params.Config, agentID)
	if params.SessionModel != "" {
		ctxWindow = agent.ResolveModelContext(params.SessionModel).ContextWindowTokens
	}
	maxCtx := maxContextTokensForAgent(params.Config, agentID)
	effectiveWindow := ctxWindow
	if maxCtx > 0 && maxCtx < effectiveWindow {
		effectiveWindow = maxCtx
	}
	modelProfile := agent.ProfileFromContextWindowTokens(effectiveWindow)
	contextBudget := agent.ComputeContextBudget(modelProfile)

	// Use budget-scaled bootstrap limits instead of fixed defaults.
	bootstrapMaxChars, bootstrapTotalMaxChars := agent.ScaleBootstrapBudget(contextBudget)

	bootstrapWarnings := make([]string, 0)
	var bootstrapFiles []agent.WorkspaceBootstrapFile
	if bootstrapPathErr != nil {
		bootstrapWarnings = append(bootstrapWarnings, bootstrapPathErr.Error())
	} else {
		var warnings []string
		bootstrapFiles, warnings = agent.LoadProjectBootstrapFiles(bootstrapRoot, workingDir, agent.DefaultBootstrapFileNames())
		bootstrapWarnings = append(bootstrapWarnings, warnings...)
	}
	var hm *hookspkg.Manager
	if controlServices != nil {
		hm = controlServices.handlers.hooksMgr
	}
	if extraFiles, extraWarnings := loadBootstrapHookFiles(hm, params.SessionID, params.Config, wsDir); len(extraFiles) > 0 || len(extraWarnings) > 0 {
		bootstrapWarnings = append(bootstrapWarnings, extraWarnings...)
		bootstrapFiles = append(bootstrapFiles, extraFiles...)
	}
	bootstrapFiles = dedupeBootstrapFiles(bootstrapFiles)
	contextFiles := agent.BuildBootstrapContextFiles(bootstrapFiles, func(message string) {
		bootstrapWarnings = append(bootstrapWarnings, message)
	}, bootstrapMaxChars, bootstrapTotalMaxChars)
	analysis := agent.AnalyzeBootstrapBudget(
		agent.BuildBootstrapInjectionStats(bootstrapFiles, contextFiles),
		bootstrapMaxChars,
		bootstrapTotalMaxChars,
	)
	bootstrapWarnings = append(bootstrapWarnings, agent.FormatBootstrapTruncationWarningLines(analysis, agent.DefaultBootstrapPromptWarningMaxFiles)...)

	// Build the stable (tool-independent) static system prompt.
	stableStaticPrompt := params.StaticSystemPrompt
	if memoryBootstrapper != nil {
		stableStaticPrompt = memoryBootstrapper.prepend(context.Background(), params.SessionID, agentID, stableStaticPrompt)
	}
	if bootstrapPrompt := agent.RenderBootstrapPromptContext(contextFiles); bootstrapPrompt != "" {
		stableStaticPrompt = joinPromptSections(stableStaticPrompt, "Workspace guidance below is subordinate to managed policy and agent configuration.", bootstrapPrompt)
	}
	if agentSystemPrompt != "" {
		stableStaticPrompt = joinPromptSections(stableStaticPrompt, agentSystemPrompt)
	}

	channel := strings.TrimSpace(params.Channel)
	if channel == "" {
		channel = "nostr"
	}

	runtimeParams := turnRuntimeParams{
		AgentID:           agentID,
		SelfPubkey:        params.SelfPubkey,
		SelfNPub:          params.SelfNPub,
		Model:             agentModel,
		Channel:           channel,
		Capabilities:      resolveRuntimeCapabilities(params.Config),
		Config:            params.Config,
		WorkspaceDir:      wsDir,
		ThinkingLevel:     agentThinkingLevel,
		SkillsPrompt:      buildSkillsPromptWithBudget(params.Config, agentID, contextBudget),
		BootstrapWarnings: bootstrapWarnings,
	}
	stableStaticPrompt = joinPromptSections(stableStaticPrompt, buildTurnRuntimeStableContext(runtimeParams))

	// Cache the stable portion for subsequent turns.
	if bootstrapPathErr == nil {
		globalPromptSectionCache.set(cacheKey, promptSectionCacheEntry{
			staticSystemPrompt:  stableStaticPrompt,
			contextWindowTokens: modelProfile.ContextWindowTokens,
			configGeneration:    currentGen,
		})
	}

	// Now add the per-turn tool-dependent sections.
	turnTools := params.Tools
	if len(turnTools) > 0 {
		turnTools = agent.FitToolDefinitions(turnTools, contextBudget, agent.DefaultCriticalToolNames())
		if len(turnTools) < len(params.Tools) {
			log.Printf("context-budget: fitted %d/%d tool definitions (model=%s window=%d)",
				len(turnTools), len(params.Tools), agentModel, effectiveWindow)
		}
	}

	staticSystemPrompt := stableStaticPrompt
	if toolSection := buildToolSummarySection(turnTools); toolSection != "" {
		staticSystemPrompt = joinPromptSections(staticSystemPrompt, toolSection)
	}

	contextText := joinPromptSections(params.Context, buildTurnRuntimeDynamicContext())

	// Enforce budgets on assembled prompts.
	if enforced, truncated := agent.EnforceSystemPromptBudget(staticSystemPrompt, contextBudget); truncated {
		log.Printf("context-budget: system prompt truncated from %d to %d chars (budget=%d)",
			len(staticSystemPrompt), len(enforced), contextBudget.SystemPromptMax)
		staticSystemPrompt = enforced
	}
	if enforced, truncated := agent.EnforceDynamicContextBudget(contextText, contextBudget); truncated {
		log.Printf("context-budget: dynamic context truncated from %d to %d chars (budget=%d)",
			len(contextText), len(enforced), contextBudget.DynamicContextMax)
		contextText = enforced
	}

	return builtTurnPrompt{
		StaticSystemPrompt:  staticSystemPrompt,
		Context:             contextText,
		ContextWindowTokens: modelProfile.ContextWindowTokens,
	}
}

func resolvePromptAgentConfig(cfg state.ConfigDoc, agentID string) (workspaceDir, systemPrompt, model, thinking string) {
	agentID = defaultAgentID(agentID)
	for _, ac := range cfg.Agents {
		if defaultAgentID(ac.ID) != agentID {
			continue
		}
		systemPrompt = strings.TrimSpace(ac.SystemPrompt)
		model = strings.TrimSpace(ac.Model)
		thinking = strings.TrimSpace(ac.ThinkingLevel)
		break
	}
	workspaceDir = workspace.ResolveWorkspaceDir(cfg, agentID)
	if model == "" {
		model = strings.TrimSpace(cfg.Agent.DefaultModel)
	}
	return workspaceDir, systemPrompt, model, thinking
}

func resolveRuntimeCapabilities(cfg state.ConfigDoc) []string {
	capsRaw, ok := cfg.Extra["capabilities"]
	if !ok {
		return nil
	}
	var caps []string
	switch v := capsRaw.(type) {
	case []string:
		caps = append(caps, v...)
	case []any:
		for _, item := range v {
			if s, ok := item.(string); ok {
				caps = append(caps, s)
			}
		}
	}
	return caps
}

func loadBootstrapHookFiles(hooksMgr *hookspkg.Manager, sessionID string, cfg state.ConfigDoc, workspaceDir string) ([]agent.WorkspaceBootstrapFile, []string) {
	if hooksMgr == nil || strings.TrimSpace(workspaceDir) == "" {
		return nil, nil
	}
	var extraPaths []string
	if befRaw, ok := cfg.Extra["bootstrap_extra_files"]; ok {
		if befMap, ok := befRaw.(map[string]any); ok {
			for _, key := range []string{"paths", "patterns", "files"} {
				if raw, ok := befMap[key]; ok {
					switch v := raw.(type) {
					case []string:
						extraPaths = append(extraPaths, v...)
					case []any:
						for _, item := range v {
							if s, ok := item.(string); ok {
								extraPaths = append(extraPaths, s)
							}
						}
					}
				}
			}
		}
	}
	if len(extraPaths) == 0 {
		return nil, nil
	}
	evCtx := map[string]any{"paths": extraPaths}
	errs := hooksMgr.Fire("agent:bootstrap", sessionID, evCtx)
	warnings := make([]string, 0, len(errs))
	for _, err := range errs {
		msg := fmt.Sprintf("agent:bootstrap hook: %v", err)
		log.Print(msg)
		warnings = append(warnings, msg)
	}
	if files, ok := evCtx["bootstrapFiles"].([]agent.WorkspaceBootstrapFile); ok {
		return files, warnings
	}
	legacy, ok := evCtx["injectedFiles"].([]string)
	if !ok || len(legacy) == 0 {
		return nil, warnings
	}
	out := make([]agent.WorkspaceBootstrapFile, 0, len(legacy))
	for i, content := range legacy {
		trimmed := strings.TrimSpace(content)
		if trimmed == "" {
			continue
		}
		name := fmt.Sprintf("HOOK_EXTRA_%d.md", i+1)
		out = append(out, agent.WorkspaceBootstrapFile{Name: name, Path: name, Content: trimmed})
	}
	return out, warnings
}

func dedupeBootstrapFiles(files []agent.WorkspaceBootstrapFile) []agent.WorkspaceBootstrapFile {
	if len(files) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(files))
	out := make([]agent.WorkspaceBootstrapFile, 0, len(files))
	for _, file := range files {
		key := strings.TrimSpace(file.Path)
		if key == "" {
			key = strings.TrimSpace(file.Name)
		}
		if key == "" {
			continue
		}
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, file)
	}
	return out
}

var errPluginTurnRejected = errors.New("prompt blocked by plugin hook")

func preparePluginTurn(ctx context.Context, invoker *pluginhooks.HookInvoker, agentID string, turn *agent.Turn) error {
	if invoker == nil || !invoker.HasHandlers(registry.HookAgentTurnPrepare) {
		return ctx.Err()
	}
	event := pluginhooks.AgentTurnPrepareEvent{
		BaseEvent:        pluginhooks.BaseEvent{SessionID: turn.SessionID, AgentID: agentID, TurnID: turn.TurnID},
		Prompt:           turn.UserText,
		Messages:         make([]pluginhooks.Message, 0, len(turn.History)),
		QueuedInjections: []struct{}{},
	}
	for _, msg := range turn.History {
		event.Messages = append(event.Messages, pluginhooks.Message{Role: msg.Role, Content: msg.Content})
	}
	results, err := invoker.EmitAgentTurnPrepare(ctx, event)
	if err != nil {
		log.Printf("agent_turn_prepare hook session=%s: %v", turn.SessionID, err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	var before, after string
	for _, result := range results {
		if result.Reject {
			return errPluginTurnRejected
		}
		before = joinPromptSections(before, result.PrependContext)
		after = joinPromptSections(after, result.AppendContext)
	}
	if before != "" || after != "" {
		turn.Context = joinPromptSections(joinPromptSections(before, turn.Context), after)
	}
	return nil
}
