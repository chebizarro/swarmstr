//go:build experimental_fips && linux

package main

import (
	"context"
	"fmt"
	"log"
	"net"
	"net/http"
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
	if status.IPv6Adapter != nostruntime.FIPSAdapterAvailable || status.TUNName == "" {
		return nil, fmt.Errorf("FIPS IPv6 adapter status is not available (%s)", status.IPv6Adapter)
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
	serveCtx, cancel := context.WithCancel(ctx)
	srv := &http.Server{
		Handler: gateway.FIPSHandler(func(remoteAddr string) string {
			return peers[sidecar.transport.ResolveIdentity(remoteAddr)]
		}),
		BaseContext:       func(net.Listener) context.Context { return serveCtx },
		ReadHeaderTimeout: 5 * time.Second,
	}
	stop := func() {
		cancel() // also terminates upgraded WebSockets owned by this listener
		_ = ln.Close()
		_ = srv.Close()
	}
	context.AfterFunc(serveCtx, stop)
	go func() {
		defer stop()
		if err := srv.Serve(ln); err != nil && serveCtx.Err() == nil {
			log.Printf("FIPS gateway WebSocket: %v", err)
		}
	}()
	log.Printf("FIPS gateway websocket listening on %s via %s", ln.Addr(), status.TUNName)
	return stop, nil
}
