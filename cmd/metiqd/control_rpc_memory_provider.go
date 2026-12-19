package main

import (
	"context"
	"crypto/sha256"
	"fmt"
	"slices"
	"strings"
	"time"

	"metiq/internal/gateway/methods"
	"metiq/internal/gateway/protocol"
	gatewayws "metiq/internal/gateway/ws"
	"metiq/internal/memory"
	nostruntime "metiq/internal/nostr/runtime"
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
	cfg := h.deps.configState.Get()
	agents := heartbeatRunnerAgentIDs(cfg)
	if req.AgentID == "" {
		if len(agents) != 1 {
			return nostruntime.ControlRPCResult{}, fmt.Errorf("invalid memory request: agentId is required with multiple configured agents")
		}
		req.AgentID = agents[0]
	} else if !slices.Contains(agents, req.AgentID) {
		return nostruntime.ControlRPCResult{}, fmt.Errorf("unknown agentId")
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
	if !found || record.DeletedAt != nil || record.SupersededBy != "" || (record.ValidUntil != nil && !record.ValidUntil.After(time.Now())) || (!record.ValidFrom.IsZero() && record.ValidFrom.After(time.Now())) {
		return reply, nil
	}
	agentID, valid := memory.RecordAgent(record)
	if !valid {
		return reply, nil
	}
	if record.Source.SessionID != "" && h.deps.sessionStore != nil {
		if entry, ok := h.deps.sessionStore.Get(record.Source.SessionID); ok && entry.AgentID != "" {
			if agentID != "" && agentID != entry.AgentID {
				return reply, nil
			}
			agentID = entry.AgentID
		}
	}
	if defaultAgentID(agentID) != req.AgentID {
		return reply, nil
	}
	reference := methods.MemoryReference{ProviderID: nativeMemoryProvider, ID: record.ID, Revision: fmt.Sprintf("%x", sha256.Sum256([]byte(record.Text)))}
	if req.Reference.Revision != "" && req.Reference.Revision != reference.Revision {
		return reply, nil
	}
	project := func() error {
		if !h.canReadPrivateMemory(p) {
			return fmt.Errorf("private memory unavailable to this caller")
		}
		return ctx.Err()
	}
	// Session-derived records also obey current session visibility.
	if record.Source.SessionID != "" && !slices.Contains(p.Scopes, protocol.MethodScopeOperatorAdmin) {
		if err := h.deps.sessionCoordinator.WithSessionWriteAccess(ctx, record.Source.SessionID, sessionCollabActor(ctx), project); err != nil {
			return reply, nil
		}
	} else if err := project(); err != nil {
		return nostruntime.ControlRPCResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return nostruntime.ControlRPCResult{}, err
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
