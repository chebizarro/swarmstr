//go:build experimental_fips && linux

package main

import (
	"context"
	"fmt"
	"log"
	"net"
	"net/http"
	"sync"
	"time"

	"fiatjaf.com/nostr/nip19"
	gatewayws "metiq/internal/gateway/ws"
	nostruntime "metiq/internal/nostr/runtime"
	"metiq/internal/store/state"
)

func startFIPSGateway(ctx context.Context, cfg state.FIPSConfig, localPubkey string, sidecar *fipsDaemonRuntime, gateway *gatewayws.Runtime) (func(), error) {
	if !cfg.Enabled || sidecar == nil {
		return nil, fmt.Errorf("requires enabled FIPS transport and its sidecar")
	}
	if gateway == nil {
		return nil, fmt.Errorf("requires the existing gateway WebSocket runtime")
	}
	localIP, err := nostruntime.FIPSIPv6FromPubkey(localPubkey)
	if err != nil {
		return nil, err
	}
	peers := make(map[string]string, len(cfg.GatewayAllowedPeers))
	for i, raw := range cfg.GatewayAllowedPeers {
		pk, err := nostruntime.ParsePubKey(raw)
		if err != nil {
			return nil, fmt.Errorf("gateway_allowed_peers[%d]: %w", i, err)
		}
		peers[pk.Hex()] = nip19.EncodeNpub(pk)
	}
	status, err := sidecar.control.ShowStatus(ctx)
	if err != nil {
		return nil, err
	}
	sidecarIP, err := nostruntime.FIPSGatewayAdapter(status)
	if err != nil {
		return nil, err
	}
	if !sidecarIP.Equal(localIP) {
		return nil, fmt.Errorf("FIPS gateway: sidecar identity does not match the daemon identity")
	}
	// The local address must be assigned to the adapter named by the sidecar;
	// ListenFIPSGateway also requires the kernel to bind the socket to it.
	ln, err := nostruntime.ListenFIPSGateway(ctx, status.TUNName, localIP)
	if err != nil {
		return nil, err
	}
	for hex := range peers {
		sidecar.transport.RegisterIdentity(hex)
	}
	handler := gateway.FIPSHandler(func(remoteAddr string) string {
		return peers[sidecar.transport.ResolveIdentity(remoteAddr)]
	})
	stop := serveFIPSGateway(ctx, ln, handler)
	log.Printf("FIPS gateway websocket listening on %s via %s", ln.Addr(), status.TUNName)
	return stop, nil
}

// serveFIPSGateway closes only the FIPS listener and drains its handlers,
// including hijacked WebSockets. No WaitGroup.Add can race the drain.
func serveFIPSGateway(ctx context.Context, ln net.Listener, handler http.Handler) func() {
	serveCtx, cancel := context.WithCancel(ctx)
	var mu sync.Mutex
	var handlers sync.WaitGroup
	stopping := false
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			if stopping {
				mu.Unlock()
				http.Error(w, "FIPS gateway stopping", http.StatusServiceUnavailable)
				return
			}
			handlers.Add(1)
			mu.Unlock()
			defer handlers.Done()
			handler.ServeHTTP(w, r)
		}),
		BaseContext:       func(net.Listener) context.Context { return serveCtx },
		ReadHeaderTimeout: 5 * time.Second,
	}
	stop := sync.OnceFunc(func() {
		mu.Lock()
		stopping = true
		mu.Unlock()
		cancel()
		_ = ln.Close()
		_ = srv.Close()
		done := make(chan struct{})
		go func() { handlers.Wait(); close(done) }()
		deadline := time.NewTimer(5 * time.Second)
		defer deadline.Stop()
		select {
		case <-done:
		case <-deadline.C:
			log.Printf("FIPS gateway WebSocket: handler shutdown deadline exceeded")
		}
	})
	unwatch := context.AfterFunc(ctx, stop)
	go func() {
		defer stop()
		defer unwatch()
		if err := srv.Serve(ln); err != nil && serveCtx.Err() == nil {
			log.Printf("FIPS gateway WebSocket: %v", err)
		}
	}()
	return stop
}
