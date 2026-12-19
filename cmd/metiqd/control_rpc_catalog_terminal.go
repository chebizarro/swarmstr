package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"metiq/internal/gateway/methods"
	"metiq/internal/gateway/protocol"
	"metiq/internal/gateway/terminal"
	nostruntime "metiq/internal/nostr/runtime"
	"metiq/internal/store/state"
	"metiq/internal/workspace"
)

func resolveCatalogTerminalPlan(cfg state.ConfigDoc, req methods.CatalogStartTerminalRequest) (terminal.OpenRequest, error) {
	var plan terminal.OpenRequest
	gateway := asStringMap(cfg.Extra["gateway"])
	cli := asStringMap(gateway["cliAgents"])
	terminalCfg := asStringMap(gateway["terminal"])
	if cli["enabled"] != true || terminalCfg["enabled"] != true || terminalCfg["allowUnconfinedCatalog"] != true {
		return plan, fmt.Errorf("catalog terminal unavailable: local unconfined catalog launch is not enabled")
	}
	sandboxCfg, driver := sandboxConfigFromDaemonAndRequest(cfg, methods.SandboxRunRequest{})
	if (driver != "" && driver != "nop") || sandboxCfg.NetworkDisabled || sandboxCfg.EgressEnforced || sandboxCfg.ReadOnlyRootFS {
		return plan, fmt.Errorf("catalog terminal unavailable under the configured confinement policy")
	}
	if (cfg.Permissions.DefaultBehavior != "" && cfg.Permissions.DefaultBehavior != "allow") ||
		len(cfg.Permissions.Rules) > 0 {
		return plan, fmt.Errorf("catalog terminal unavailable under managed execution permissions")
	}
	if _, exists := cfg.Permissions.Agents[req.AgentID]; exists {
		return plan, fmt.Errorf("catalog terminal unavailable under agent execution overrides")
	}
	if req.CatalogID != "codex" && req.CatalogID != "claude" {
		return plan, fmt.Errorf("invalid request: unknown terminal catalog")
	}
	if req.HostID != nil && *req.HostID != "gateway:local" {
		if strings.HasPrefix(*req.HostID, "node:") && strings.TrimSpace(strings.TrimPrefix(*req.HostID, "node:")) != "" {
			return plan, fmt.Errorf("catalog terminal unavailable on node hosts")
		}
		return plan, fmt.Errorf("invalid request: unknown catalog host")
	}
	known := req.AgentID == "main"
	for _, agent := range cfg.Agents {
		if agent.ID == req.AgentID {
			known = true
			break
		}
	}
	if !known {
		return plan, fmt.Errorf("unknown agent")
	}
	catalog := asStringMap(asStringMap(cli["catalogs"])[req.CatalogID])
	binary, home := stringField(catalog, "executable"), stringField(catalog, "home")
	if !filepath.IsAbs(binary) || !filepath.IsAbs(home) {
		return plan, fmt.Errorf("catalog terminal unavailable: configure an absolute executable and CLI home")
	}
	binaryInfo, binaryErr := os.Stat(binary)
	homeInfo, homeErr := os.Stat(home)
	if binaryErr != nil || !binaryInfo.Mode().IsRegular() || binaryInfo.Mode().Perm()&0111 == 0 || homeErr != nil || !homeInfo.IsDir() {
		return plan, fmt.Errorf("catalog terminal unavailable: executable or CLI home is not available")
	}
	root, err := sessionFileService.CanonicalRoot(workspace.ResolveWorkspaceDir(cfg, req.AgentID))
	if err != nil {
		return plan, fmt.Errorf("catalog terminal unavailable: agent workspace is not available")
	}
	cwd, err := sessionFileService.CanonicalRoot(req.Cwd)
	if err != nil || !filepath.IsAbs(req.Cwd) || cwd != req.Cwd {
		return plan, fmt.Errorf("invalid request: cwd must be an existing canonical absolute directory")
	}
	rel, err := filepath.Rel(root, cwd)
	if err != nil || !filepath.IsLocal(rel) {
		return plan, fmt.Errorf("invalid request: cwd is outside the agent workspace")
	}
	env := []string{"HOME=" + home, "PATH=" + os.Getenv("PATH")}
	if req.CatalogID == "codex" {
		env = append(env, "CODEX_HOME="+home)
	}
	if req.CatalogID == "claude" {
		env = append(env, "CLAUDE_CONFIG_DIR="+home)
	}
	plan = terminal.OpenRequest{AgentID: req.AgentID, Shell: binary, Cwd: cwd, Env: env, IsolatedEnv: true, Cols: 80, Rows: 24}
	if req.InitialMessage != nil {
		plan.Args = []string{"--", *req.InitialMessage}
	}
	return plan, nil
}

func (h controlRPCHandler) handleCatalogStartTerminal(ctx context.Context, in nostruntime.ControlRPCInbound, cfg state.ConfigDoc) (nostruntime.ControlRPCResult, error) {
	req, err := methods.DecodeCatalogStartTerminal(in.Params)
	if err != nil {
		return nostruntime.ControlRPCResult{}, err
	}
	principal, err := authenticatedGatewayOperator(ctx)
	if err != nil {
		return nostruntime.ControlRPCResult{}, err
	}
	if !slices.Contains(principal.Scopes, protocol.MethodScopeOperatorAdmin) {
		return nostruntime.ControlRPCResult{}, fmt.Errorf("forbidden: admin scope is needed for a catalog terminal")
	}
	conn, err := terminalConnID(ctx)
	if err != nil {
		return nostruntime.ControlRPCResult{}, err
	}
	manager, err := h.requireTerminalManager()
	if err != nil {
		return nostruntime.ControlRPCResult{}, err
	}
	plan, err := resolveCatalogTerminalPlan(cfg, req)
	if err != nil {
		return nostruntime.ControlRPCResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return nostruntime.ControlRPCResult{}, err
	}
	plan.ConnID = conn
	result, err := manager.Open(plan)
	if err != nil {
		return nostruntime.ControlRPCResult{}, err
	}
	if err := ctx.Err(); err != nil {
		manager.Close(conn, result.SessionID)
		return nostruntime.ControlRPCResult{}, err
	}
	return nostruntime.ControlRPCResult{Result: map[string]any{
		"sessionId": result.SessionID, "agentId": result.AgentID, "shell": result.Shell, "cwd": result.Cwd, "confined": result.Confined, "title": req.CatalogID,
	}}, nil
}
