package main

import (
	"context"
	"fmt"
	"slices"

	"metiq/internal/diagnostics"
	"metiq/internal/gateway/methods"
	"metiq/internal/gateway/protocol"
	gatewayws "metiq/internal/gateway/ws"
	"metiq/internal/memory"
	nostruntime "metiq/internal/nostr/runtime"
	"metiq/internal/store/state"
)

func (h controlRPCHandler) handleDoctorRPC(ctx context.Context, in nostruntime.ControlRPCInbound, cfg state.ConfigDoc) (nostruntime.ControlRPCResult, error) {
	principal, ok := gatewayws.PrincipalFromContext(ctx)
	_, direct := gatewayws.ConnectionIDFromContext(ctx)
	if !ok || !direct || !in.Authenticated || in.Internal || in.EventID != "" || in.RequestID != "" || in.RelayURL != "" ||
		!principal.Authenticated || !principal.ScopesEnforced || principal.Role != "operator" ||
		!slices.Contains(principal.Scopes, protocol.MethodScopeOperatorAdmin) {
		return nostruntime.ControlRPCResult{}, fmt.Errorf("forbidden: diagnostics.doctor requires an authenticated gateway admin")
	}
	if _, err := methods.DecodeDiagnosticsDoctorParams(in.Params); err != nil {
		return nostruntime.ControlRPCResult{}, fmt.Errorf("diagnostics.doctor: invalid params")
	}

	// Do not call methods on arbitrary memory.Store implementations. In
	// particular, Qdrant Count and hybrid MemoryStatus may call the network.
	var counts *diagnostics.MemoryCounts
	switch index := h.deps.memoryIndex.(type) {
	case *memory.Index, *memory.IndexBackend, *memory.SQLiteBackend:
		counts = &diagnostics.MemoryCounts{Docs: index.Count(), Sessions: index.SessionCount()}
	}
	return nostruntime.ControlRPCResult{Result: diagnostics.RuntimeDoctor(h.deps.bootstrapPath, cfg, counts)}, nil
}
