package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"runtime"
	"strings"

	"metiq/internal/config"
	"metiq/internal/gateway/protocol"
	"metiq/pkg/metiqclient"
)

// resolveGatewayWSURL returns the gateway WebSocket URL and token from flags,
// falling back to the gateway_ws_* fields of the bootstrap config the daemon
// itself reads.
func resolveGatewayWSURL(urlFlag, tokenFlag, bootstrapPath string) (string, string, error) {
	wsURL, token := strings.TrimSpace(urlFlag), strings.TrimSpace(tokenFlag)
	if wsURL != "" && token != "" {
		return wsURL, token, nil
	}
	if bootstrapPath == "" {
		p, err := config.DefaultBootstrapPath()
		if err != nil {
			return "", "", err
		}
		bootstrapPath = p
	}
	var bs config.BootstrapConfig
	if raw, err := os.ReadFile(bootstrapPath); err == nil {
		if err := json.Unmarshal(raw, &bs); err != nil {
			return "", "", fmt.Errorf("parse bootstrap config %s: %w", bootstrapPath, err)
		}
	}
	if token == "" {
		token = strings.TrimSpace(bs.GatewayWSToken)
	}
	if wsURL == "" {
		addr := strings.TrimSpace(bs.GatewayWSListenAddr)
		if addr == "" {
			return "", "", fmt.Errorf("gateway websocket not configured: set gateway_ws_listen_addr in %s or pass --ws-url", bootstrapPath)
		}
		if host, port, err := net.SplitHostPort(addr); err == nil && (host == "" || host == "0.0.0.0" || host == "::") {
			addr = net.JoinHostPort("127.0.0.1", port)
		}
		path := strings.TrimSpace(bs.GatewayWSPath)
		if path == "" {
			path = "/ws"
		}
		wsURL = "ws://" + addr + path
	}
	return wsURL, token, nil
}

// gatewayWSCall performs one operator request over the gateway WebSocket.
// Methods that handle secret values (secrets.store.*) are accepted only on
// this transport, never over admin HTTP or the Nostr control bus.
func gatewayWSCall(ctx context.Context, wsURL, token, method string, params any, scopes ...string) (json.RawMessage, error) {
	client, err := dialGatewayWS(ctx, wsURL, token, scopes...)
	if err != nil {
		return nil, err
	}
	defer client.Close()
	raw, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	return client.Call(ctx, method, raw)
}

func dialGatewayWS(ctx context.Context, wsURL, token string, scopes ...string) (*metiqclient.Client, error) {
	minProtocol := protocol.MinProtocolVersion
	if len(scopes) != 0 {
		minProtocol = 4 // Scoped CLI commands require gateway v4.
	}
	return metiqclient.Dial(ctx, metiqclient.Options{
		Endpoint:    wsURL,
		MinProtocol: minProtocol,
		MaxProtocol: protocol.CurrentProtocolVersion,
		Client:      metiqclient.ClientMetadata{ID: "cli", Version: version, Platform: runtime.GOOS, Mode: "cli"},
		Role:        "operator",
		Scopes:      scopes,
		Credentials: func(context.Context) (metiqclient.Credentials, error) {
			return metiqclient.Credentials{Token: token}, nil
		},
	})
}
