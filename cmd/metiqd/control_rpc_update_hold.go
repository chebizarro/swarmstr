package main

import (
	"context"
	"fmt"
	"os"
	"slices"

	"metiq/internal/gateway/methods"
	"metiq/internal/gateway/protocol"
	gatewayws "metiq/internal/gateway/ws"
	"metiq/internal/installer"
	nostruntime "metiq/internal/nostr/runtime"
)

func handleUpdateHoldRPC(ctx context.Context, in nostruntime.ControlRPCInbound) (nostruntime.ControlRPCResult, error) {
	principal, ok := gatewayws.PrincipalFromContext(ctx)
	_, direct := gatewayws.ConnectionIDFromContext(ctx)
	if !ok || !direct || !in.Authenticated || in.Internal || in.EventID != "" || in.RequestID != "" || in.RelayURL != "" ||
		!principal.Authenticated || !principal.ScopesEnforced || principal.Role != "operator" ||
		!slices.Contains(principal.Scopes, protocol.MethodScopeOperatorAdmin) {
		return nostruntime.ControlRPCResult{}, fmt.Errorf("forbidden: update.hold requires an authenticated gateway admin")
	}
	req, err := methods.DecodeUpdateHoldParams(in.Params)
	if err != nil {
		return nostruntime.ControlRPCResult{}, err
	}
	home, err := os.UserHomeDir()
	if err == nil {
		err = installer.SetHold(home, *req.Held)
	}
	if err != nil {
		return nostruntime.ControlRPCResult{}, fmt.Errorf("could not persist update hold: %w", err)
	}
	return nostruntime.ControlRPCResult{Result: map[string]any{"held": *req.Held}}, nil
}
