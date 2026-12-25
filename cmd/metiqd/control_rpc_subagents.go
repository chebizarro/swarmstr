package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"metiq/internal/agent"
	subagentstore "metiq/internal/agent/subagent"
	"metiq/internal/autoreply"
	"metiq/internal/gateway/methods"
	"metiq/internal/memory"
	"metiq/internal/policy"
	"metiq/internal/sandbox"
	"metiq/internal/store/state"
)

var subagentQueueSettings = queueRuntimeSettings{Cap: 10, Drop: autoreply.QueueDropNewest}

type subagentExecution struct {
	agentID        string
	options        *subagentstore.ManagedOptions
	schema         *jsonschema.Resolved
	format         *agent.ResponseFormatConfig
	creatorPolicy  *policy.ToolPolicy
	creatorAgentID string
	cancel         context.CancelFunc
	stopping       bool // guarded by SubagentRegistry.mu
	mailboxes      *autoreply.SteeringMailboxRegistry
}

func compileSubagentSchema(raw json.RawMessage) (*jsonschema.Resolved, *agent.ResponseFormatConfig, error) {
	if len(raw) == 0 {
		return nil, nil, nil
	}
	if len(raw) > 32<<10 {
		return nil, nil, errors.New("outputSchema exceeds 32 KiB")
	}
	var object map[string]any
	if err := json.Unmarshal(raw, &object); err != nil || object == nil {
		return nil, nil, errors.New("outputSchema must be a JSON schema object")
	}
	var schema jsonschema.Schema
	if err := json.Unmarshal(raw, &schema); err != nil {
		return nil, nil, fmt.Errorf("invalid outputSchema: %w", err)
	}
	resolved, err := schema.Resolve(nil)
	if err != nil {
		return nil, nil, fmt.Errorf("invalid outputSchema: %w", err)
	}
	return resolved, &agent.ResponseFormatConfig{Type: agent.ResponseFormatJSONSchema, Name: "subagent_output", Schema: object}, nil
}

func (c agentRunController) subagentCreatorID(ctx context.Context, parent string) string {
	if id := agent.MemoryScopeFromContext(ctx).AgentID; parent != "" && agent.SessionIDFromContext(ctx) == parent && id != "" {
		return id
	}
	if c.sessionStore != nil && parent != "" {
		if entry, ok := c.sessionStore.Get(parent); ok && entry.AgentID != "" {
			return entry.AgentID
		}
	}
	return c.runAgentID(parent)
}

func prepareSubagentExecution(ctx context.Context, c agentRunController, req methods.SessionsSpawnRequest, cfg state.ConfigDoc, docs *state.DocsRepository, previous *subagentstore.SubagentRunRecord) (*subagentExecution, error) {
	owner := agent.SessionIDFromContext(ctx)
	if owner != "" && owner != req.ParentSessionID {
		return nil, errors.New("subagent parent does not match caller")
	}
	parentAgent := c.subagentCreatorID(ctx, req.ParentSessionID)
	allowed := resolvedSessionRuntimeToolAllowlist(ctx, cfg, docs, req.ParentSessionID, parentAgent)
	if owner != "" {
		surface, ok := agent.DelegationTools(ctx)
		if !ok {
			surface = map[string]bool{}
		}
		allowed = agent.IntersectAllowedToolIDs(allowed, surface)
	}
	exec := &subagentExecution{agentID: defaultAgentID(req.AgentID)}
	exec.creatorPolicy, exec.creatorAgentID = agent.ToolPolicyFromContext(ctx)
	opts := subagentstore.ManagedOptions{TimeoutMS: req.TimeoutMS, OutputSchema: req.OutputSchema}
	if previous != nil {
		if previous.Managed == nil {
			return nil, errors.New("legacy subagent run cannot be resumed safely")
		}
		exec.agentID = previous.AgentID
		opts = *previous.Managed
		if opts.Tools != nil {
			allowed = agent.IntersectAllowedToolIDs(allowed, explicitSubagentToolSet(opts.Tools))
		}
		opts.History = append([]agent.ConversationMessage(nil), opts.History...)
		opts.History = append(opts.History, agent.ConversationMessage{Role: "user", Content: previous.Task})
		if previous.Outcome != nil && previous.Outcome.Result != "" {
			opts.History = append(opts.History, agent.ConversationMessage{Role: "assistant", Content: previous.Outcome.Result})
		}
	} else {
		scope := req.MemoryScope
		if req.ParentSessionID != "" {
			parentScope := state.NormalizeAgentMemoryScope(agent.MemoryScopeFromContext(ctx).Scope)
			if owner == "" {
				parentScope = resolveMemoryScopeContext(ctx, cfg, docs, c.sessionStore, req.ParentSessionID, parentAgent, "").Scope
			}
			if !scope.Valid() {
				scope = parentScope
			}
			if !parentScope.Valid() || (parentScope != state.AgentMemoryScopeUser && exec.agentID != parentAgent) || (parentScope == state.AgentMemoryScopeLocal && scope != parentScope) || (parentScope == state.AgentMemoryScopeProject && scope == state.AgentMemoryScopeUser) {
				scope = state.AgentMemoryScopeLocal
			}
		}
		opts.MemoryScope = string(scope)
		if req.Context == "fork" {
			if req.ParentSessionID == "" || c.transcripts == nil {
				return nil, errors.New("fork requires a parent and transcript repository")
			}
			entries, err := c.transcripts.ListSessionTail(ctx, req.ParentSessionID, 64)
			if err != nil {
				return nil, fmt.Errorf("load parent history: %w", err)
			}
			for _, row := range entries {
				if row.Role == "user" || row.Role == "assistant" {
					opts.History = append(opts.History, agent.ConversationMessage{Role: row.Role, Content: row.Text})
				}
			}
		}
		if req.Definition != "" {
			def, err := subagentstore.LoadFileDefinition(workspaceDirForAgent(cfg, parentAgent), req.Definition)
			if err != nil {
				return nil, err
			}
			opts.SystemPrompt, opts.MaxOutputTokens = def.Prompt, def.MaxOutputTokens
			if def.Tools != nil {
				allowed = agent.IntersectAllowedToolIDs(allowed, explicitSubagentToolSet(*def.Tools))
			}
			if def.TimeoutMS > 0 && (opts.TimeoutMS <= 0 || def.TimeoutMS < opts.TimeoutMS) {
				opts.TimeoutMS = def.TimeoutMS
			}
		}
		if docs != nil && req.ParentSessionID != "" {
			parent, err := docs.GetSession(ctx, req.ParentSessionID)
			if err != nil && !errors.Is(err, state.ErrNotFound) {
				return nil, err
			}
			opts.Sandbox = parent.SandboxRequirement
		}
		if opts.Sandbox.IsZero() && owner == "" {
			reqPolicy, err := sessionSandboxRequirement(cfg, "operator")
			if err != nil {
				return nil, err
			}
			opts.Sandbox = reqPolicy
		}
		if req.Sandbox == "require" && !opts.Sandbox.IsRequired() {
			role := opts.Sandbox.CreatorRole
			if role == "" {
				role = "operator"
				if owner != "" {
					role = "agent"
				}
			}
			_, driver := sandboxConfigFromDaemonAndRequest(cfg, methods.SandboxRunRequest{})
			required, err := sandbox.NewSessionRequirement(role, sandbox.CreatorSandboxRequired, driver)
			if err != nil {
				return nil, err
			}
			opts.Sandbox = required
		}
	}
	if opts.Sandbox.IsRequired() {
		if docs == nil {
			return nil, errors.New("required sandbox needs a session repository")
		}
		scfg, _ := sandboxConfigFromDaemonAndRequest(cfg, methods.SandboxRunRequest{})
		// Preflight the configured backend without allocating a persistent runtime.
		scfg.PersistentRuntime = false
		if _, err := sandbox.NewForSession(scfg, opts.Sandbox); err != nil {
			return nil, err
		}
		// In-process tool implementations aren't made isolated by the presence of
		// a session requirement. Don't hand an isolated child unbound tools.
		allowed = map[string]bool{}
	}
	if owner != "" && previous != nil {
		parentScope := state.NormalizeAgentMemoryScope(agent.MemoryScopeFromContext(ctx).Scope)
		if !parentScope.Valid() || parentScope == state.AgentMemoryScopeLocal || (parentScope == state.AgentMemoryScopeProject && (exec.agentID != parentAgent || opts.MemoryScope == string(state.AgentMemoryScopeUser))) {
			opts.MemoryScope = string(state.AgentMemoryScopeLocal)
		}
	}
	if opts.MemoryScope == "" {
		opts.MemoryScope = string(state.AgentMemoryScopeLocal)
	}
	allowed = agent.IntersectAllowedToolIDs(allowed, resolvedAgentRuntimeToolAllowlist(ctx, cfg, docs, exec.agentID))
	if allowed != nil {
		opts.Tools = make([]string, 0, len(allowed))
		for id, enabled := range allowed {
			if enabled {
				opts.Tools = append(opts.Tools, id)
			}
		}
		sort.Strings(opts.Tools)
	}
	opts.History = boundSubagentHistory(opts.History)
	schema, format, err := compileSubagentSchema(opts.OutputSchema)
	if err != nil {
		return nil, err
	}
	exec.options, exec.schema, exec.format = &opts, schema, format
	return exec, nil
}

func boundSubagentHistory(history []agent.ConversationMessage) []agent.ConversationMessage {
	remaining := 64 << 10
	i := len(history)
	for i > 0 && len(history)-i < 64 && len(history[i-1].Content) <= remaining {
		i--
		remaining -= len(history[i].Content)
	}
	return history[i:]
}

func explicitSubagentToolSet(names []string) map[string]bool {
	set := make(map[string]bool, len(names))
	for _, name := range names {
		set[name] = true
	}
	return set
}

func (e *subagentExecution) decorateTurn(turn *agent.Turn, runID string) {
	turn.History = e.options.History
	turn.StaticSystemPrompt = joinPromptSections(turn.StaticSystemPrompt, e.options.SystemPrompt)
	turn.MaxOutputTokens = e.options.MaxOutputTokens
	turn.ResponseFormat = e.format
	if e.format != nil {
		turn.Context = joinPromptSections(turn.Context, "Return only JSON conforming to this output schema: "+string(e.options.OutputSchema))
	}
	turn.ToolPolicy, turn.ToolPolicyAgentID = e.creatorPolicy, e.creatorAgentID
	turn.SteeringDrain = makeActiveRunSteeringDrain(e.mailboxes, runID, nil)
	if e.options.Tools != nil {
		turn.Executor = agent.FilteredToolExecutor(turn.Executor, explicitSubagentToolSet(e.options.Tools))
	}
}

func (e *subagentExecution) validateResult(text string) error {
	if e.schema == nil {
		return nil
	}
	var value any
	if err := json.Unmarshal([]byte(text), &value); err != nil {
		return errors.New("subagent result is not JSON")
	}
	if err := e.schema.Validate(value); err != nil {
		return fmt.Errorf("subagent result does not match outputSchema: %w", err)
	}
	return nil
}

// Agent tools have a runtime session key; gateway callers also bind the
// current persisted conversation incarnation.
type subagentOwner struct{ key, incarnation string }

func (o subagentOwner) matches(rec *SubagentRecord) bool {
	return o.key != "" && rec != nil && rec.ParentSessionID == o.key &&
		(o.incarnation == "" || o.incarnation == rec.ParentConversationID)
}

func (r *SubagentRegistry) ownedRecordLocked(owner subagentOwner, runID string, generation int) (*SubagentRecord, error) {
	rec := r.records[runID]
	if !owner.matches(rec) {
		return nil, errors.New("subagent run not found for caller")
	}
	if generation <= 0 || rec.Generation != generation {
		return nil, &methods.PreconditionConflictError{Resource: "subagent:" + runID, ExpectedVersion: generation, CurrentVersion: rec.Generation}
	}
	return rec, nil
}

func (r *SubagentRegistry) listOwned(owner subagentOwner) []SubagentRecord {
	r.mu.Lock()
	defer r.mu.Unlock()
	rows := []SubagentRecord{}
	for _, rec := range r.records {
		if owner.matches(rec) {
			rows = append(rows, *rec)
		}
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].RunID < rows[j].RunID })
	return rows
}

func (r *SubagentRegistry) operate(ctx context.Context, owner subagentOwner, action, runID string, generation int, text string) (any, error) {
	if owner.key == "" {
		return nil, errors.New("subagent controls require a parent session")
	}
	if action == "list" {
		return r.listOwned(owner), nil
	}
	r.mu.Lock()
	rec, err := r.ownedRecordLocked(owner, runID, generation)
	if err != nil {
		r.mu.Unlock()
		return nil, err
	}
	if action == "wait" {
		r.mu.Unlock()
		return r.Wait(ctx, runID)
	}
	live := r.controls[runID]
	if rec.Status != "running" || live == nil || live.cancel == nil || live.stopping {
		r.mu.Unlock()
		return nil, errors.New("subagent run is not active")
	}
	defer r.mu.Unlock()
	switch action {
	case "cancel":
		live.stopping = true
		live.cancel()
		return map[string]any{"run_id": runID, "cancellation_requested": true}, nil
	case "steer", "send_input":
		if live.mailboxes == nil {
			return nil, errors.New("active runtime does not support in-turn steering/input")
		}
		if strings.TrimSpace(text) == "" || len(text) > 64<<10 {
			return nil, errors.New("input must contain 1–65536 bytes")
		}
		priority := autoreply.SteeringPriorityNormal
		if action == "steer" {
			priority = autoreply.SteeringPriorityUrgent
		}
		if !enqueueActiveRunSteering(live.mailboxes, subagentQueueSettings, activeRunSteeringInput{SessionID: runID, Text: text, Source: "subagent-parent", Priority: priority}) {
			return nil, errors.New("subagent input mailbox is full")
		}
		return map[string]any{"run_id": runID, "queued": true}, nil
	default:
		return nil, errors.New("unknown subagent action")
	}
}

func (c agentRunController) resumeSubagent(ctx context.Context, runID string, generation int, text string, cfg state.ConfigDoc, docs *state.DocsRepository, index memory.Store) (map[string]any, error) {
	if strings.TrimSpace(text) == "" {
		return nil, errors.New("resume requires new input; automatic replay is not allowed")
	}
	r := c.subagents
	r.mu.Lock()
	rec, err := r.ownedRecordLocked(subagentOwner{key: agent.SessionIDFromContext(ctx)}, runID, generation)
	if err != nil {
		r.mu.Unlock()
		return nil, err
	}
	if rec.Status == "running" || r.durable == nil {
		r.mu.Unlock()
		return nil, errors.New("resume requires a durable terminal run")
	}
	previous := r.durable.Get(runID)
	parent := rec.ParentSessionID
	r.mu.Unlock()
	if previous == nil {
		return nil, errors.New("subagent continuation unavailable")
	}
	return c.spawnSubagent(ctx, methods.SessionsSpawnRequest{ParentSessionID: parent, AgentID: previous.AgentID, Message: text}, cfg, docs, index, previous)
}

func registerSubagentControls(tools *agent.ToolRegistry, config *runtimeConfigStore, docs *state.DocsRepository, index memory.Store) {
	props := map[string]agent.ToolParamProp{"action": {Type: "string", Enum: []string{"list", "wait", "steer", "send_input", "cancel", "resume"}}, "run_id": {Type: "string"}, "generation": {Type: "integer"}, "text": {Type: "string"}}
	tools.SetDefinition("subagents", agent.ToolDefinition{Name: "subagents", Description: "Control only your own local children. List provides run IDs and generations. Wait is event-driven; do not poll. Resume needs new input.", Parameters: agent.ToolParameters{Type: "object", Properties: props, Required: []string{"action"}}})
	tools.Register("subagents", func(ctx context.Context, args map[string]any) (string, error) {
		c := currentAgentRunController()
		if c.subagents == nil {
			return "", errors.New("subagent registry unavailable")
		}
		action, runID, text := agent.ArgString(args, "action"), agent.ArgString(args, "run_id"), agent.ArgString(args, "text")
		gen := agent.ArgInt(args, "generation", 0)
		var out any
		var err error
		if action == "resume" {
			out, err = c.resumeSubagent(ctx, runID, gen, text, config.Get(), docs, index)
		} else {
			if action == "wait" {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, 5*time.Minute)
				defer cancel()
			}
			out, err = c.subagents.operate(ctx, subagentOwner{key: agent.SessionIDFromContext(ctx)}, action, runID, gen, text)
		}
		if err != nil {
			return "", err
		}
		b, err := json.Marshal(out)
		return string(b), err
	})
}
