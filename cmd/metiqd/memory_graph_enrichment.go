package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"slices"
	"strconv"

	"metiq/internal/agent"
	"metiq/internal/gateway/methods"
	"metiq/internal/gateway/protocol"
	"metiq/internal/memory"
	nostruntime "metiq/internal/nostr/runtime"
	"metiq/internal/store/state"
)

func graphEnrichmentConfig(extra map[string]any) (bool, int, error) {
	enabled := true
	if value, exists := extra["graph_model_enabled"]; exists {
		var ok bool
		enabled, ok = value.(bool)
		if !ok {
			return false, 0, fmt.Errorf("graph_model_enabled must be a boolean")
		}
	}
	calls := 24
	if value, exists := extra["graph_model_calls_per_hour"]; exists {
		switch n := value.(type) {
		case int:
			calls = n
		case float64:
			if n < 1 || n > 120 || n != float64(int(n)) {
				return false, 0, fmt.Errorf("graph_model_calls_per_hour must be an integer from 1 through 120")
			}
			calls = int(n)
		case json.Number:
			var err error
			calls, err = strconv.Atoi(string(n))
			if err != nil {
				return false, 0, fmt.Errorf("graph_model_calls_per_hour must be an integer from 1 through 120")
			}
		default:
			return false, 0, fmt.Errorf("graph_model_calls_per_hour must be an integer from 1 through 120")
		}
	}
	if calls < 1 || calls > 120 {
		return false, 0, fmt.Errorf("graph_model_calls_per_hour must be an integer from 1 through 120")
	}
	return enabled, calls, nil
}

func startMemoryGraphEnrichment(ctx context.Context, store memory.Store, cfg state.ConfigDoc, runtime agent.Runtime) func() {
	extra, _ := cfg.Extra["memory"].(map[string]any)
	enabled, calls, err := graphEnrichmentConfig(extra)
	if err != nil {
		log.Printf("memory enrichment disabled: %v", err)
	}
	if !enabled || err != nil {
		return func() {}
	}
	return memory.StartGraphEnrichment(ctx, store, memory.NewGraphEnrichmentProvider(runtime), calls)
}

func (h controlRPCHandler) handleMemoryEnrichmentRetry(ctx context.Context, in nostruntime.ControlRPCInbound) (nostruntime.ControlRPCResult, error) {
	var out nostruntime.ControlRPCResult
	p, err := authenticatedGatewayOperator(ctx)
	if err != nil || !slices.Contains(p.Scopes, protocol.MethodScopeOperatorAdmin) {
		return out, errMemoryEditorForbidden
	}
	req, err := methods.DecodeMemoryEnrichmentRetryParams(in.Params)
	if err != nil {
		return out, invalidMemoryRequest{err}
	}
	agentID, err := h.resolveMemoryAgent(memoryValue(req.AgentID, ""))
	if err != nil {
		return out, invalidMemoryRequest{err}
	}
	store := h.deps.memoryIndex
	if memory.MemoryEditorAuthority(store) == nil {
		return out, errMemoryEditorUnavailable
	}
	_, found, err := memory.ReadAdmittedMemory(ctx, store, h.gatewayMemoryAccess(ctx, p, agentID), req.VersionID)
	if err != nil {
		return out, err
	}
	changed := false
	if found {
		changed, err = memory.RetryInvalidGraphEnrichment(ctx, store, req.VersionID)
		if err != nil {
			return out, err
		}
	}
	out.Result = methods.MemoryEnrichmentRetryResult{Requeued: changed}
	return out, nil
}
