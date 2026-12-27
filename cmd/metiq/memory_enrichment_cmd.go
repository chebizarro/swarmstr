package main

import (
	"context"
	"flag"
	"fmt"
	"time"

	"metiq/internal/gateway/methods"
	"metiq/internal/gateway/protocol"
)

func runMemoryEnrichment(args []string) error {
	if len(args) == 0 || args[0] != "retry" {
		return fmt.Errorf("usage: metiq memory enrich retry --version-id ID [--agent-id ID]")
	}
	fs := flag.NewFlagSet("memory enrich retry", flag.ContinueOnError)
	version := fs.String("version-id", "", "Invalid memory version ID")
	agentID := fs.String("agent-id", "", "Agent access context")
	ws := fs.String("ws-url", "", "Daemon gateway WebSocket URL")
	token := fs.String("ws-token", "", "Daemon gateway token")
	bootstrap := fs.String("bootstrap", "", "Daemon bootstrap config")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if *version == "" || fs.NArg() != 0 {
		return fmt.Errorf("memory enrich retry: --version-id is required")
	}
	url, credential, err := resolveGatewayWSURL(*ws, *token, *bootstrap)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	request := methods.MemoryEnrichmentRetryRequest{VersionID: *version}
	if *agentID != "" {
		request.AgentID = agentID
	}
	result, err := gatewayWSCall(ctx, url, credential, methods.MethodMemoryEnrichmentRetry, request, protocol.MethodScopeOperatorAdmin)
	if err != nil {
		return err
	}
	fmt.Println(string(result))
	return nil
}
