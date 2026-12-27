package main

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"metiq/internal/config"
	"metiq/internal/gateway/methods"
	"metiq/internal/gateway/protocol"
	gatewayws "metiq/internal/gateway/ws"
	"metiq/internal/memory"
	nostruntime "metiq/internal/nostr/runtime"
	"metiq/internal/observability/graphtrace"
	"metiq/internal/store/state"
	"metiq/internal/workspace"
)

const nativeMemoryProvider = methods.NativeMemoryProvider

func authenticatedGatewayOperator(ctx context.Context) (gatewayws.ControlPrincipal, error) {
	p, ok := gatewayws.PrincipalFromContext(ctx)
	if !ok || !p.Authenticated || p.Role != "operator" {
		return p, fmt.Errorf("forbidden: an authenticated operator connection is required")
	}
	return p, ctx.Err()
}

func (h controlRPCHandler) canReadPrivateMemory(p gatewayws.ControlPrincipal) bool {
	if slices.Contains(p.Scopes, protocol.MethodScopeOperatorAdmin) {
		return true
	}
	// Native stores are shared, not one store per credential. Only a known
	// sole resident may use ordinary read scope to retrieve content.
	if p.PubKey == "" || h.deps.userProfiles == nil {
		return false
	}
	profiles := h.deps.userProfiles.List()
	return len(profiles) == 1 && profiles[0].ID == p.PubKey
}

func (h controlRPCHandler) handleMemoryProvider(ctx context.Context, in nostruntime.ControlRPCInbound, method string) (nostruntime.ControlRPCResult, error) {
	req, err := methods.DecodeMemoryProviderParams(method, in.Params)
	if err != nil {
		return nostruntime.ControlRPCResult{}, invalidMemoryRequest{err}
	}
	p, err := authenticatedGatewayOperator(ctx)
	if err != nil {
		return nostruntime.ControlRPCResult{}, err
	}
	req.AgentID, err = h.resolveMemoryAgent(req.AgentID)
	if err != nil {
		return nostruntime.ControlRPCResult{}, invalidMemoryRequest{err}
	}
	result := map[string]any{"version": 2, "agentId": req.AgentID, "providerId": nativeMemoryProvider}
	reply := nostruntime.ControlRPCResult{Result: result}
	store := h.deps.memoryIndex
	if method == methods.MethodMemoryStatus {
		authority, ready := memory.MemoryAuthorityReadiness(store)
		result["authority"] = authority
		result["status"] = "unavailable"
		if ready {
			result["status"] = "ready"
		}
		return reply, ctx.Err()
	}
	if !protocol.OperatorScopeAllows(protocol.MethodScopeOperatorRead, p.Scopes) {
		return nostruntime.ControlRPCResult{}, invalidMemoryRequest{fmt.Errorf("invalid memory.get request: operator.read scope required")}
	}
	if req.History && (!gatewayws.MemoryHistoryEnabled(ctx) || memory.MemoryEditorAuthority(store) == nil) {
		return nostruntime.ControlRPCResult{}, errMemoryEditorUnavailable
	}
	if !h.canReadPrivateMemory(p) {
		if req.History {
			result["status"] = "not_found"
			return reply, nil
		}
		return nostruntime.ControlRPCResult{}, fmt.Errorf("private memory unavailable to this caller")
	}
	if store == nil {
		return nostruntime.ControlRPCResult{}, errMemoryEditorUnavailable
	}
	result["status"] = "not_found"
	if req.Reference.ProviderID != nativeMemoryProvider || req.Reference.Fragment != "" {
		return reply, nil
	}
	record, found, err := memory.ReadAdmittedMemory(ctx, store, h.gatewayMemoryAccess(ctx, p, req.AgentID).ForHistory(req.History), req.Reference.ID)
	if err != nil || ctx.Err() != nil {
		return nostruntime.ControlRPCResult{}, errMemoryEditorUnavailable
	}
	reference := methods.MemoryRecordReference(record)
	if !found || (req.Reference.Revision != "" && req.Reference.Revision != reference.Revision) {
		return reply, ctx.Err()
	}
	lines := strings.Split(record.Text, "\n")
	from := max(req.From, 1)
	start := min(from-1, len(lines))
	end := len(lines)
	if req.Lines > 0 {
		end = start + min(req.Lines, end-start)
	}
	// Keep the response below the gateway frame limit even with JSON escaping.
	maxTextBytes := 512 * 1024
	if req.History {
		result["status"], result["reference"], result["text"] = "ok", reference, ""
		result["from"], result["lines"] = from, end-start
		encoded, err := json.Marshal(result)
		if err != nil {
			return nostruntime.ControlRPCResult{}, errMemoryEditorUnavailable
		}
		maxTextBytes = gatewayws.ResponsePayloadBudget(ctx) - len(encoded) - 64 // nextFrom and truncated
		if maxTextBytes < 0 {
			return nostruntime.ControlRPCResult{}, errMemoryResourceLimit
		}
	}
	for n, i := 0, start; i < end; i++ {
		cost := len(lines[i]) + 1
		if req.History {
			encoded, _ := json.Marshal(lines[i])
			cost = len(encoded) - 2
			if i > start {
				cost += 2 // Escaped newline.
			}
		}
		if cost > maxTextBytes-n {
			if i == start {
				if !req.History {
					return nostruntime.ControlRPCResult{}, fmt.Errorf("memory line exceeds response limit")
				}
				return nostruntime.ControlRPCResult{}, errMemoryResourceLimit
			}
			result["truncated"], result["nextFrom"] = true, i+1
			end = i
			break
		}
		n += cost
	}
	result["status"], result["reference"], result["text"] = "ok", reference, strings.Join(lines[start:end], "\n")
	result["from"], result["lines"] = from, end-start
	return reply, nil
}

func (h controlRPCHandler) resolveMemoryAgent(id string) (string, error) {
	agents := heartbeatRunnerAgentIDs(h.memoryConfig())
	if id == "" {
		if len(agents) != 1 {
			return "", fmt.Errorf("invalid memory request: agentId is required with multiple configured agents")
		}
		return agents[0], nil
	}
	if !slices.Contains(agents, id) {
		return "", fmt.Errorf("unknown agentId")
	}
	return id, nil
}

func (h controlRPCHandler) memoryConfig() state.ConfigDoc {
	if h.deps.configState == nil {
		return state.ConfigDoc{}
	}
	return h.deps.configState.Get()
}

func (h controlRPCHandler) memorySessionAgent(id string) string {
	if h.deps.sessionStore != nil {
		if s, ok := h.deps.sessionStore.Get(id); ok {
			return strings.TrimSpace(s.AgentID)
		}
	}
	return ""
}

func (h controlRPCHandler) memoryRecordAgentMatches(r memory.MemoryRecord, selected string) bool {
	id, ok := memory.ResolveRecordAgent(r, heartbeatRunnerAgentIDs(h.memoryConfig()), h.memorySessionAgent(r.Source.SessionID))
	return ok && defaultAgentID(id) == selected
}

func (h controlRPCHandler) memoryWorkspaceID(cfg state.ConfigDoc, selected string) string {
	if h.deps.services == nil || h.deps.services.memoryWorkspaces == nil {
		return ""
	}
	id, _ := h.deps.services.memoryWorkspaces.Lookup(workspace.ConfiguredMemoryWorkspaceForAgent(cfg, selected))
	return id
}

func (h controlRPCHandler) gatewayMemoryAccess(ctx context.Context, p gatewayws.ControlPrincipal, selected string) memory.MemoryAccess {
	access, _ := h.bindGatewayMemoryAccess(ctx, p, selected, h.memoryWorkspaceID, false)
	return access
}

// bindGatewayMemoryAccess can pin filesystem workspace resolution for a single
// graph response. The caller must run the returned fence before delivery. Other
// admission checks (including session authorization) still run against live
// state. Non-graph readers retain their per-record workspace check.
func (h controlRPCHandler) bindGatewayMemoryAccess(ctx context.Context, p gatewayws.ControlPrincipal, selected string, workspaceLookup func(state.ConfigDoc, string) string, pinWorkspace bool) (memory.MemoryAccess, func() bool) {
	cfg := h.memoryConfig()
	teams, _ := config.MemoryTeamsFromConfig(cfg)
	admin := slices.Contains(p.Scopes, protocol.MethodScopeOperatorAdmin)
	actor := sessionCollabActor(ctx)
	actor.Admin = false // An unenforced frame scope is not a session grant.
	ids := heartbeatRunnerAgentIDs(cfg)
	lookup := func(cfg state.ConfigDoc) string {
		defer graphtrace.Start(ctx, "workspace")()
		return workspaceLookup(cfg, selected)
	}
	workspaceID := lookup(cfg)
	configured := workspace.ConfiguredMemoryWorkspaceForAgent(cfg, selected)
	available := func(current state.ConfigDoc) bool {
		currentTeams, err := config.MemoryTeamsFromConfig(current)
		return err == nil && reflect.DeepEqual(teams, currentTeams) && slices.Equal(ids, heartbeatRunnerAgentIDs(current)) &&
			(!pinWorkspace || configured == workspace.ConfiguredMemoryWorkspaceForAgent(current, selected)) &&
			p.Authenticated && p.Role == "operator" && h.canReadPrivateMemory(p)
	}
	workspaceCurrent := func() bool {
		current := h.memoryConfig()
		return available(current) && workspaceID == lookup(current) && available(h.memoryConfig())
	}
	var teamOperator string
	if p.Method == "nip98" {
		teamOperator = p.PubKey
	}
	_, graph := memory.MemoryAuthorityReadiness(h.deps.memoryIndex)
	return memory.NewMemoryAccess(memory.AccessBinding{
		PartitionBinding: memory.PartitionBinding{OwnerPubKey: p.PubKey, AgentID: selected, WorkspaceID: workspaceID},
		Operator:         true, TeamOperatorPubKey: teamOperator, Admin: admin, Agents: ids, Teams: teams, AllowLegacy: !graph,
		Available: func() bool {
			if pinWorkspace {
				return available(h.memoryConfig())
			}
			return workspaceCurrent()
		},
		SessionAgent: h.memorySessionAgent,
		SessionAllows: func(ctx context.Context, id string) bool {
			return admin || h.deps.sessionCoordinator.WithSessionWriteAccess(ctx, id, actor, func() error { return nil }) == nil
		},
	}), workspaceCurrent
}

func (h controlRPCHandler) canProjectMemoryRecord(ctx context.Context, p gatewayws.ControlPrincipal, selected string, r memory.MemoryRecord) bool {
	return h.gatewayMemoryAccess(ctx, p, selected).Allows(ctx, r)
}

func (h controlRPCHandler) handleMemorySearch(ctx context.Context, in nostruntime.ControlRPCInbound) (nostruntime.ControlRPCResult, error) {
	var out nostruntime.ControlRPCResult
	req, err := methods.DecodeMemorySearchParams(in.Params)
	if err != nil {
		return out, err
	}
	req, err = req.Normalize()
	if err != nil {
		return out, err
	}
	p, err := authenticatedGatewayOperator(ctx)
	if err != nil {
		return out, err
	}
	if !protocol.OperatorScopeAllows(protocol.MethodScopeOperatorRead, p.Scopes) {
		return out, fmt.Errorf("invalid memory.search request: operator.read scope required")
	}
	selected, err := h.resolveMemoryAgent(req.AgentID)
	if err != nil {
		return out, err
	}
	results := make([]memory.IndexedMemory, 0)
	store := h.deps.memoryIndex
	if store != nil && h.canReadPrivateMemory(p) {
		access := h.gatewayMemoryAccess(ctx, p, selected)
		results, err = memory.AdmitMemoryHits(ctx, store, access, memory.SearchDocs(ctx, store, req.Query, 200))
		if err != nil {
			return out, err
		}
		results = results[:min(len(results), req.Limit)]
	}
	out.Result = methods.MemorySearchResponse{Results: results}
	return out, ctx.Err()
}
