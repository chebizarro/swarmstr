//go:build experimental_fips && linux

package main

import (
	"context"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/coder/websocket"
	gatewayws "metiq/internal/gateway/ws"
)

func TestFIPSGatewayStopClosesUpgradedHandshake(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	gateway, err := gatewayws.Start(ctx, gatewayws.RuntimeOptions{Addr: "127.0.0.1:0"})
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	handler := gateway.FIPSHandler(func(string) string { return "fixture-transport-peer" })
	stop := serveFIPSGateway(ctx, ln, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(exited)
		handler.ServeHTTP(w, r)
	}))
	defer stop()
	conn, _, err := websocket.Dial(ctx, "ws://"+ln.Addr().String()+"/ws", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	if _, _, err := conn.Read(ctx); err != nil {
		t.Fatalf("challenge: %v", err)
	}
	// Deliberately never complete the handshake. The stop must interrupt the
	// hijacked socket and wait for the handler rather than its handshake TTL.
	stop()
	select {
	case <-exited:
	default:
		t.Fatal("stop did not drain upgraded handler")
	}
	if _, _, err := conn.Read(ctx); err == nil || ctx.Err() != nil {
		t.Fatalf("expected socket shutdown, got %v", err)
	}
}
