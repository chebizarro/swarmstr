package main

import (
	"context"
	"crypto/sha256"
	"fmt"
	"slices"
	"strings"
	"time"

	"metiq/internal/config"
	"metiq/internal/gateway/methods"
	"metiq/internal/gateway/protocol"
	gatewayws "metiq/internal/gateway/ws"
	"metiq/internal/memory"
	nostruntime "metiq/internal/nostr/runtime"
	"metiq/internal/workspace"
)

const nativeMemoryProvider = "metiq"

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
		return nostruntime.ControlRPCResult{}, err
	}
	p, err := authenticatedGatewayOperator(ctx)
	if err != nil {
		return nostruntime.ControlRPCResult{}, err
	}
	req.AgentID, err = h.resolveMemoryAgent(req.AgentID)
	if err != nil {
		return nostruntime.ControlRPCResult{}, err
	}
	result := map[string]any{"version": 2, "agentId": req.AgentID, "providerId": nativeMemoryProvider}
	reply := nostruntime.ControlRPCResult{Result: result}
	store := h.deps.memoryIndex
	if method == methods.MethodMemoryStatus {
		if store == nil {
			return nostruntime.ControlRPCResult{}, fmt.Errorf("memory provider unavailable")
		}
		health, err := memory.MemoryHealth(ctx, store)
		if err != nil || ctx.Err() != nil {
			return nostruntime.ControlRPCResult{}, fmt.Errorf("memory provider health unavailable")
		}
		result["status"] = "ready"
		if health.Status != "ok" {
			result["status"] = "degraded"
		}
		return reply, nil
	}
	if !h.canReadPrivateMemory(p) {
		return nostruntime.ControlRPCResult{}, fmt.Errorf("private memory unavailable to this caller")
	}
	if store == nil {
		return nostruntime.ControlRPCResult{}, fmt.Errorf("memory provider unavailable")
	}
	result["status"] = "not_found"
	if req.Reference.ProviderID != nativeMemoryProvider || req.Reference.Fragment != "" {
		return reply, nil
	}
	record, found, err := memory.GetMemoryRecord(ctx, store, req.Reference.ID)
	if err != nil || ctx.Err() != nil {
		return nostruntime.ControlRPCResult{}, fmt.Errorf("memory provider read unavailable")
	}
	reference := memoryRecordReference(record)
	if !found || (req.Reference.Revision != "" && req.Reference.Revision != reference.Revision) ||
		!h.canProjectMemoryRecord(ctx, p, req.AgentID, record) {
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
	const maxTextBytes = 512 * 1024
	for n, i := 0, start; i < end; i++ {
		if len(lines[i])+1 > maxTextBytes-n {
			if i == start {
				return nostruntime.ControlRPCResult{}, fmt.Errorf("memory line exceeds response limit")
			}
			result["truncated"], result["nextFrom"] = true, i+1
			end = i
			break
		}
		n += len(lines[i]) + 1
	}
	result["status"], result["reference"], result["text"] = "ok", reference, strings.Join(lines[start:end], "\n")
	result["from"], result["lines"] = from, end-start
	return reply, nil
}

func (h controlRPCHandler) resolveMemoryAgent(id string) (string, error) {
	agents := heartbeatRunnerAgentIDs(h.deps.configState.Get())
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

func memoryRecordReference(r memory.MemoryRecord) methods.MemoryReference {
	return methods.MemoryReference{ProviderID: nativeMemoryProvider, ID: r.ID, Revision: fmt.Sprintf("%x", sha256.Sum256([]byte(r.Text)))}
}

// memoryRecordAgentMatches shares the namespace decision between exact
// lookups, list projection, and edit admission. Conflicting sources deny.
func (h controlRPCHandler) memoryRecordAgentMatches(r memory.MemoryRecord, selected string) bool {
	agentID, valid := memory.RecordAgent(r)
	if !valid {
		return false
	}
	if r.Source.SessionID != "" && h.deps.sessionStore != nil {
		if entry, ok := h.deps.sessionStore.Get(r.Source.SessionID); ok && entry.AgentID != "" {
			if agentID != "" && agentID != entry.AgentID {
				return false
			}
			agentID = entry.AgentID
		}
	}
	return defaultAgentID(agentID) == selected
}

func (h controlRPCHandler) memoryPartitionAllows(p gatewayws.ControlPrincipal, selected string, r memory.MemoryRecord) bool {
	if r.PartitionKey == memory.QuarantinePartitionKey {
		return false
	}
	// Preserve exact-reference behavior for legacy non-graph stores. Graph
	// pages and writes never use that compatibility path.
	if r.PartitionKey == "" {
		return r.LineageID == ""
	}
	binding := memory.PartitionBinding{OwnerPubKey: p.PubKey, AgentID: selected, SessionID: r.Source.SessionID}
	admin := slices.Contains(p.Scopes, protocol.MethodScopeOperatorAdmin)
	switch r.Scope {
	case memory.MemoryRecordScopeUser, memory.MemoryRecordScopeAgent, memory.MemoryRecordScopeProject:
		// Admin is the existing cross-resident operator override. The
		// separate selected-agent and session-attribution checks still apply.
		if admin {
			return true
		}
		if r.Scope == memory.MemoryRecordScopeProject {
			if h.deps.services == nil || h.deps.services.memoryWorkspaces == nil {
				return false
			}
			ws := workspace.ConfiguredMemoryWorkspaceForAgent(h.deps.configState.Get(), selected)
			id, err := h.deps.services.memoryWorkspaces.Lookup(ws)
			if err != nil {
				return false
			}
			binding.WorkspaceID = id
		}
	case memory.MemoryRecordScopeTeam:
		if admin {
			return true
		}
		teams, err := config.MemoryTeamsFromConfig(h.deps.configState.Get())
		if err != nil {
			return false
		}
		key, err := memory.TeamPartitionKey(teams, memory.RecordTeamID(r), "", p.PubKey)
		return err == nil && key == r.PartitionKey
	case memory.MemoryRecordScopeLocal, memory.MemoryRecordScopeSession:
		// Even an admin only overrides session ACL, not graph binding.
	default:
		return false
	}
	key, err := binding.Key(r.Scope)
	return err == nil && key == r.PartitionKey
}

func (h controlRPCHandler) canProjectMemoryRecord(ctx context.Context, p gatewayws.ControlPrincipal, selected string, r memory.MemoryRecord) bool {
	check := func() bool {
		now := time.Now()
		return ctx.Err() == nil && r.DeletedAt == nil && r.SupersededBy == "" &&
			(r.ValidUntil == nil || r.ValidUntil.After(now)) && !r.ValidFrom.After(now) &&
			h.canReadPrivateMemory(p) && h.memoryRecordAgentMatches(r, selected) && h.memoryPartitionAllows(p, selected, r)
	}
	if !check() {
		return false
	}
	if r.Source.SessionID == "" || slices.Contains(p.Scopes, protocol.MethodScopeOperatorAdmin) {
		return true
	}
	actor := sessionCollabActor(ctx)
	actor.Admin = false // Legacy unenforced scopes do not grant session access.
	admitted := false
	err := h.deps.sessionCoordinator.WithSessionWriteAccess(ctx, r.Source.SessionID, actor, func() error {
		admitted = check()
		return nil
	})
	return err == nil && admitted
}
