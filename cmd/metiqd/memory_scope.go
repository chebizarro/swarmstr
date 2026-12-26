package main

import (
	"context"
	"errors"
	"metiq/internal/config"
	"reflect"
	"slices"
	"strings"

	"metiq/internal/agent"
	"metiq/internal/gateway/userprofiles"
	"metiq/internal/memory"
	"metiq/internal/nostr/nostrhex"
	"metiq/internal/store/state"
	"metiq/internal/workspace"
)

func configuredAgentMemoryScope(ctx context.Context, cfg state.ConfigDoc, docsRepo *state.DocsRepository, agentID string) state.AgentMemoryScope {
	agentID = defaultAgentID(agentID)
	if docsRepo != nil {
		if doc, err := docsRepo.GetAgent(ctx, agentID); err == nil && doc.Meta != nil {
			if raw, ok := doc.Meta["memory_scope"].(string); ok {
				if scope := state.NormalizeAgentMemoryScope(raw); scope.Valid() {
					return scope
				}
			}
		}
	}
	for _, agCfg := range cfg.Agents {
		if strings.TrimSpace(agCfg.ID) != agentID {
			continue
		}
		if agCfg.MemoryScope.Valid() {
			return agCfg.MemoryScope
		}
		break
	}
	return ""
}

func workspaceDirForAgent(cfg state.ConfigDoc, agentID string) string {
	return workspace.ResolveWorkspaceDir(cfg, agentID)
}

func resolveMemoryScopeContext(ctx context.Context, cfg state.ConfigDoc, docsRepo *state.DocsRepository, sessionStore *state.SessionStore, sessionID, explicitAgentID string, explicitScope state.AgentMemoryScope) memory.ScopedContext {
	sessionID = strings.TrimSpace(sessionID)
	agentID := defaultAgentID(explicitAgentID)
	scope := explicitScope
	var sessionWorkspaceDir string
	if sessionStore != nil && sessionID != "" {
		if se, ok := sessionStore.Get(sessionID); ok {
			if agentID == "main" && strings.TrimSpace(explicitAgentID) == "" && strings.TrimSpace(se.AgentID) != "" {
				agentID = defaultAgentID(se.AgentID)
			}
			if !scope.Valid() && se.MemoryScope.Valid() {
				scope = se.MemoryScope
			}
			sessionWorkspaceDir = strings.TrimSpace(se.SpawnedWorkspace)
		}
	}
	if agentID == "main" && strings.TrimSpace(explicitAgentID) == "" && controlServices != nil && controlServices.session.sessionRouter != nil && sessionID != "" {
		if routed := strings.TrimSpace(controlServices.session.sessionRouter.Get(sessionID)); routed != "" {
			agentID = defaultAgentID(routed)
		}
	}
	if !scope.Valid() {
		scope = configuredAgentMemoryScope(ctx, cfg, docsRepo, agentID)
	}
	resolved := memory.ScopedContext{
		Scope:     scope,
		AgentID:   agentID,
		SessionID: sessionID,
	}
	if !resolved.Enabled() {
		// Return a scope with just the agent ID preserved - it's needed for
		// permission checks (e.g., tool_profile: "full") even when memory
		// scoping is disabled.
		return memory.ScopedContext{AgentID: agentID, SessionID: sessionID}
	}
	if resolved.Scope == state.AgentMemoryScopeProject || resolved.Scope == state.AgentMemoryScopeLocal {
		resolved.WorkspaceDir = workspaceDirForAgent(cfg, agentID)
		if resolved.Scope == state.AgentMemoryScopeLocal && strings.TrimSpace(sessionWorkspaceDir) != "" {
			resolved.WorkspaceDir = sessionWorkspaceDir
		}
	}
	if resolved.Scope == state.AgentMemoryScopeProject {
		if strings.TrimSpace(resolved.WorkspaceDir) == "" {
			// Preserve agent ID for permission checks even when workspace is missing
			return memory.ScopedContext{AgentID: agentID, SessionID: sessionID}
		}
	}
	if resolved.Scope == state.AgentMemoryScopeLocal {
		if resolved.SessionID == "" || strings.TrimSpace(sessionWorkspaceDir) == "" {
			// Preserve agent ID for permission checks even when workspace is missing
			return memory.ScopedContext{AgentID: agentID, SessionID: sessionID}
		}
	}
	return resolved
}

// memoryOwnerBindingError refuses an authenticated owner-attributed mutation
// without a trusted resident. Admin privileges are not an ownership grant.
type memoryOwnerBindingError struct{}

func (*memoryOwnerBindingError) Error() string {
	return "forbidden: memory mutation requires a resident owner binding"
}

func resolveMemoryMutationOwner(ctx context.Context, profiles *userprofiles.Manager) (string, error) {
	principal, err := authenticatedGatewayOperator(ctx)
	if err != nil {
		return "", err
	}
	if profiles != nil {
		residents := profiles.List()
		if len(residents) == 1 {
			if pk, err := nostrhex.PubKey(residents[0].ID); err == nil {
				return pk.Hex(), nil
			}
		} else if principal.Method == "nip98" {
			// Gateway ControlPrincipal.PubKey is overloaded: device auth puts a
			// device ID there and trusted-proxy auth puts the subject there.
			// Only nip98 carries a verified Nostr pubkey.
			if caller, err := nostrhex.PubKey(principal.PubKey); err == nil {
				for _, profile := range residents {
					if pk, err := nostrhex.PubKey(profile.ID); err == nil && pk.Hex() == caller.Hex() {
						return pk.Hex(), nil
					}
				}
			}
		}
	}
	return "", &memoryOwnerBindingError{}
}

// resolveOwnedMemoryMutationPartition is the admission seam for new graph
// writes in owner-attributed scopes. Scope must be resolved by the daemon (not
// copied from a record). Legacy v1 writers do not persist graph partitions.
func (h controlRPCHandler) resolveOwnedMemoryMutationPartition(ctx context.Context, scope memory.ScopedContext) (string, error) {
	owner, err := resolveMemoryMutationOwner(ctx, h.deps.userProfiles)
	if err != nil {
		return "", err
	}
	switch string(scope.Scope) {
	case memory.MemoryRecordScopeProject:
		if scope.AgentID == "" || h.deps.configState == nil || h.deps.services == nil || h.deps.services.memoryWorkspaces == nil {
			return "", errors.New("memory project mutation requires a configured workspace")
		}
		// Always resolve the workspace from trusted config for the active agent,
		// not the legacy path tag or a caller-supplied identifier.
		ws := workspace.ConfiguredMemoryWorkspaceForAgent(h.deps.configState.Get(), scope.AgentID)
		scope.WorkspaceID, err = h.deps.services.memoryWorkspaces.Resolve(ws)
		if err != nil {
			return "", err
		}
	case memory.MemoryRecordScopeUser, memory.MemoryRecordScopeAgent:
	default:
		return "", errors.New("memory mutation scope is not owner-attributed")
	}
	return scope.PartitionBinding(owner).Key(string(scope.Scope))
}

func contextWithMemoryScope(ctx context.Context, scope memory.ScopedContext) context.Context {
	// Always set the memory scope context if we have an agent ID, even if
	// memory scoping is disabled. The agent ID is needed for permission
	// checks (e.g., tool_profile: "full") in the tool middleware.
	if !scope.Enabled() && scope.AgentID == "" {
		return ctx
	}
	ctx = agent.ContextWithMemoryScope(ctx, agent.MemoryScopeContext{
		Scope:        string(scope.Scope),
		AgentID:      scope.AgentID,
		WorkspaceDir: scope.WorkspaceDir,
		SessionID:    scope.SessionID,
	})
	if svc := controlServices; svc != nil {
		h := newControlRPCHandler(controlRPCDeps{services: svc, sessionStore: svc.session.sessionStore, configState: svc.runtimeConfig, userProfiles: controlUserProfiles, sessionCoordinator: svc.session.sessionCoordinator, memoryIndex: svc.session.memoryStore})
		ctx = memory.WithMemoryAccess(ctx, h.agentMemoryAccess(ctx, scope))
		ctx = memory.WithMemoryWriteActor(ctx, h.scopedMemoryWriteActor(ctx, scope))
	}
	return ctx
}

// The invoking operator can establish the resident, but the running model
// remains the actor and never inherits the operator's admin override.
func (h controlRPCHandler) agentMemoryAccess(ctx context.Context, scope memory.ScopedContext) memory.MemoryAccess {
	cfg := h.memoryConfig()
	teams, _ := config.MemoryTeamsFromConfig(cfg)
	ids := heartbeatRunnerAgentIDs(cfg)
	owner, _ := resolveMemoryMutationOwner(ctx, h.deps.userProfiles)
	workspace := h.memoryWorkspaceID(cfg, scope.AgentID)
	var session string
	if h.deps.sessionStore != nil {
		if s, ok := h.deps.sessionStore.Get(scope.SessionID); ok && (s.AgentID == "" || s.AgentID == scope.AgentID) {
			session = s.SessionID
		}
	}
	_, operatorErr := authenticatedGatewayOperator(ctx)
	actor := sessionCollabActor(ctx)
	actor.Admin = false
	_, graph := memory.MemoryAuthorityReadiness(h.deps.memoryIndex)
	return memory.NewMemoryAccess(memory.AccessBinding{
		PartitionBinding: memory.PartitionBinding{OwnerPubKey: owner, AgentID: scope.AgentID, WorkspaceID: workspace, SessionID: session},
		Agents:           ids, Teams: teams, AllowLegacy: !graph,
		Available: func() bool {
			current := h.memoryConfig()
			ts, err := config.MemoryTeamsFromConfig(current)
			currentOwner, _ := resolveMemoryMutationOwner(ctx, h.deps.userProfiles)
			assigned := h.memorySessionAgent(session)
			return err == nil && currentOwner == owner && reflect.DeepEqual(ts, teams) && slices.Equal(ids, heartbeatRunnerAgentIDs(current)) &&
				slices.Contains(ids, scope.AgentID) && (assigned == "" || assigned == scope.AgentID) && workspace == h.memoryWorkspaceID(current, scope.AgentID)
		},
		SessionAgent: h.memorySessionAgent,
		SessionAllows: func(ctx context.Context, source string) bool {
			if operatorErr != nil {
				return session != "" && source == session
			}
			return h.deps.sessionCoordinator.WithSessionWriteAccess(ctx, source, actor, func() error { return nil }) == nil
		},
		WithSessionWrites: func(ctx context.Context, sources []string, commit func() error) error {
			if operatorErr == nil {
				return h.deps.sessionCoordinator.WithSessionsWriteAccess(ctx, sources, actor, commit)
			}
			for _, source := range sources {
				if session == "" || source != session {
					return memory.ErrGraphNotFound
				}
			}
			return commit()
		},
	})
}

// scopedMemoryWriteActor consumes the runtime's scope, never the tool patch or
// document fields. An unresolved partition is an explicit refusal, not a v1
// fallback. A system or agent producer may not impersonate an operator.
func (h controlRPCHandler) scopedMemoryWriteActor(ctx context.Context, scope memory.ScopedContext) memory.GraphActor {
	actor := memory.GraphActor{ID: "system:turn-memory", AgentID: scope.AgentID}
	if scope.AgentID != "" {
		actor.ID = "agent:" + scope.AgentID
	}
	if h.deps.sessionStore != nil {
		if session, ok := h.deps.sessionStore.Get(scope.SessionID); ok {
			if session.AgentID != "" && session.AgentID != scope.AgentID {
				return actor
			}
			actor.SessionID = strings.TrimSpace(session.SessionID)
		}
	}
	switch scope.Scope {
	case state.AgentMemoryScopeUser, state.AgentMemoryScopeProject:
		actor.PartitionKey, _ = h.resolveOwnedMemoryMutationPartition(ctx, scope)
	case state.AgentMemoryScopeLocal, "":
		actor.PartitionKey, _ = (memory.PartitionBinding{SessionID: actor.SessionID}).Key(memory.MemoryRecordScopeLocal)
	}
	return actor
}

// legacyMemoryBindings snapshots attribution the daemon can actually prove.
// Session state has no historical resident or team binding; the current
// operator is deliberately not used to fill that gap during repair.
func legacyMemoryBindings(cfg state.ConfigDoc, sessions *state.SessionStore, ids *memory.WorkspaceIdentities, profiles *userprofiles.Manager) memory.LegacyWriteBindings {
	out := memory.LegacyWriteBindings{Sessions: map[string]memory.LegacySessionBinding{}, WorkspaceIDs: ids}
	if profiles != nil {
		residents := profiles.List()
		if len(residents) == 1 {
			if pk, err := nostrhex.PubKey(residents[0].ID); err == nil {
				out.SoleResidentPubKey = pk.Hex()
			}
		}
	}
	for _, ag := range cfg.Agents {
		out.AgentIDs = append(out.AgentIDs, ag.ID)
	}
	for _, ws := range workspace.ConfiguredMemoryWorkspaces(cfg) {
		out.Workspaces = append(out.Workspaces, memory.LegacyWorkspaceBinding{Workspace: ws})
	}
	if sessions != nil {
		ambiguous := map[string]bool{}
		add := func(key string, binding memory.LegacySessionBinding) {
			if key == "" || ambiguous[key] {
				return
			}
			if old, ok := out.Sessions[key]; ok && old != binding {
				delete(out.Sessions, key)
				ambiguous[key] = true
				return
			}
			out.Sessions[key] = binding
		}
		for key, session := range sessions.List() {
			if session.SessionID == "" || session.AgentID == "" {
				continue
			}
			binding := memory.LegacySessionBinding{SessionID: session.SessionID, AgentID: session.AgentID}
			add(key, binding)
			add(session.SessionID, binding)
		}
	}
	return out
}

func scopedMemoryDocs(docs []state.MemoryDoc, scope memory.ScopedContext) []state.MemoryDoc {
	if len(docs) == 0 || !scope.Enabled() {
		return docs
	}
	out := make([]state.MemoryDoc, len(docs))
	for i, doc := range docs {
		out[i] = memory.ApplyScope(doc, scope)
	}
	return out
}

func persistSessionMemoryScope(sessionStore *state.SessionStore, sessionID, agentID string, scope state.AgentMemoryScope) {
	if sessionStore == nil || strings.TrimSpace(sessionID) == "" {
		return
	}
	entry := sessionStore.GetOrNew(sessionID)
	if strings.TrimSpace(agentID) != "" {
		entry.AgentID = defaultAgentID(agentID)
	}
	if scope.Valid() {
		entry.MemoryScope = scope
	}
	_ = sessionStore.Put(sessionID, entry)
}
