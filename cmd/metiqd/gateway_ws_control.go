package main

import (
	"context"
	"strings"

	gatewayprotocol "metiq/internal/gateway/protocol"
	gatewayws "metiq/internal/gateway/ws"
	nostruntime "metiq/internal/nostr/runtime"
)

func gatewayWSControlHandler(handle func(context.Context, nostruntime.ControlRPCInbound) (nostruntime.ControlRPCResult, error)) gatewayws.RequestHandler {
	return func(ctx context.Context, req gatewayprotocol.RequestFrame) (any, *gatewayprotocol.ErrorShape) {
		principal, _ := gatewayws.PrincipalFromContext(ctx)
		res, err := handle(ctx, gatewayControlRPCInbound(principal, req))
		if err != nil {
			return nil, mapGatewayWSError(err)
		}
		if strings.TrimSpace(res.Error) != "" {
			return nil, gatewayprotocol.NewError(gatewayprotocol.ErrorCodeUnavailable, res.Error, nil)
		}
		return res.Result, nil
	}
}

func gatewayControlRPCInbound(principal gatewayws.ControlPrincipal, req gatewayprotocol.RequestFrame) nostruntime.ControlRPCInbound {
	method := strings.TrimSpace(req.Method)
	callerPubKey := strings.TrimSpace(principal.PubKey)
	authenticated := principal.Authenticated
	if strings.EqualFold(strings.TrimSpace(principal.Method), "none") {
		authenticated = false
	}
	return nostruntime.ControlRPCInbound{
		FromPubKey:    callerPubKey,
		Method:        method,
		Params:        req.Params,
		Authenticated: authenticated,
	}
}
