package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"time"

	"metiq/internal/gateway/methods"
)

// Each slash command either shares a CLI handler or explicitly fails closed.
var gatewayCommands = []gatewayCommand{
	{"sessions", "fork", "fork", methods.MethodSessionsFork, "sessionKey entryId", "", "fork a session at a transcript entry"},
	{"sessions", "compact", "compact", methods.MethodSessionsCompact, "session_id", "", "compact a session transcript"},
	{"sessions", "usage", "usage", methods.MethodSessionsUsage, "key", "", "show recorded session usage"},
	{"models", "catalog", "model", methods.MethodModelsList, "", "", "show the gateway model catalog"},
	{"models", "auth-status", "", methods.MethodModelsAuthStatus, "", "provider", "show model provider authentication status"},
	{"tools", "profile", "permissions", methods.MethodToolsProfileGet, "", "agent_id", "show an agent's tool permission profile (read-only)"},
	{"status", "gateway", "status", methods.MethodStatus, "", "", "show daemon status over gateway v4"},
	{slash: "resume", summary: "terminal resume is deferred to 2.2b"},
	{slash: "diff", summary: "no authorized workspace diff operation is available"},
	{slash: "review", summary: "no authorized workspace review operation is available"},
	{"diagnostics", "capabilities", "", methods.MethodDiagnosticsCapabilities, "", "", "show daemon diagnostics capabilities"},
	{"mcp", "auth-status", "", methods.MethodMCPAuthStatus, "", "", "show MCP authentication status"},
	{"agent", "submit", "", methods.MethodAgent, "session_id message", "", "submit an agent turn and return its run ID"},
	{"audit", "list", "", methods.MethodAuditActivityList, "", "session_id", "list lifecycle activity"},
	{"devices", "list", "", methods.MethodDevicePairList, "", "", "list pending and paired gateway devices"},
	{"devices", "approve", "", methods.MethodDevicePairApprove, "request_id", "", "approve a pending device request"},
	{"devices", "reject", "", methods.MethodDevicePairReject, "request_id", "", "reject a pending device request"},
	{"pairing", "list", "", methods.MethodChannelsPairingList, "", "channel account_id", "list pending channel DM access requests"},
	{"pairing", "approve", "", methods.MethodChannelsPairingApprove, "channel account_id request_id", "", "approve a channel DM access request"},
	{"pairing", "dismiss", "", methods.MethodChannelsPairingDismiss, "channel account_id request_id", "", "dismiss a channel DM access request"},
	{"tools", "catalog", "", methods.MethodToolsCatalog, "", "agent_id", "show registered tools"},
	{"worktrees", "list", "", methods.MethodWorktreesList, "", "", "list daemon-managed worktrees"},
}

type gatewayCommand struct {
	group, sub, slash, method string
	required, optional        string // positional arguments in wire-key order
	summary                   string
}

func (c gatewayCommand) usage() string {
	line := c.group + " " + c.sub
	for _, key := range strings.Fields(c.required) {
		line += " <" + key + ">"
	}
	for _, key := range strings.Fields(c.optional) {
		line += " [" + key + "]"
	}
	return line
}

func (c gatewayCommand) run(ctx context.Context, args []string, out io.Writer) error {
	if c.method == "" {
		return fmt.Errorf("/%s unsupported: %s", c.slash, c.summary)
	}
	fs := flag.NewFlagSet(c.usage(), flag.ContinueOnError)
	fs.SetOutput(out)
	url := fs.String("ws-url", "", "gateway WebSocket URL")
	token := fs.String("ws-token", "", "gateway bearer token")
	bootstrap := fs.String("bootstrap", "", "bootstrap config path")
	fs.Usage = func() {
		fmt.Fprintf(out, "Usage: metiq %s\n%s\nGateway flags precede positional arguments:\n", c.usage(), c.summary)
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return nil
		}
		return err
	}
	required := strings.Fields(c.required)
	keys := append(required, strings.Fields(c.optional)...)
	if fs.NArg() < len(required) || fs.NArg() > len(keys) {
		return fmt.Errorf("usage: metiq %s", c.usage())
	}
	params := make(map[string]string, fs.NArg())
	for i, value := range fs.Args() {
		if strings.TrimSpace(value) == "" {
			return fmt.Errorf("%s must not be empty", keys[i])
		}
		params[keys[i]] = value
	}
	endpoint, credential, err := resolveGatewayWSURL(*url, *token, *bootstrap)
	if err != nil {
		return err
	}
	// The deadline only bounds failures; a matching v4 response completes the request.
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	result, err := gatewayWSCall(ctx, endpoint, credential, c.method, params, methods.MethodDescriptor(c.method).Scope)
	if err != nil {
		return fmt.Errorf("%s: %w", c.method, err)
	}
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	return enc.Encode(result)
}

// dispatchSlash accepts tokenized input. A recognized unsupported command must
// not fall through as chat text. The terminal front end is owned by 2.2b.
func dispatchSlash(ctx context.Context, args []string, out io.Writer) (bool, error) {
	if len(args) != 0 {
		for _, c := range gatewayCommands {
			if c.slash != "" && args[0] == "/"+c.slash {
				return true, c.run(ctx, args[1:], out)
			}
		}
	}
	return false, nil
}

func withGatewayCommands(cmd cliCommand, fallback func([]string) error) (cliCommand, func([]string) error) {
	var entries []gatewayCommand
	for _, c := range gatewayCommands {
		if c.group == cmd.Name {
			entries = append(entries, c)
			cmd.Details = append(cmd.Details, c.usage()+"  "+c.summary)
		}
	}
	if len(entries) == 0 {
		return cmd, fallback
	}
	return cmd, func(args []string) error {
		if len(args) != 0 {
			for _, c := range entries {
				if c.sub == args[0] {
					ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
					defer stop()
					return c.run(ctx, args[1:], os.Stdout)
				}
			}
		}
		if fallback != nil {
			return fallback(args)
		}
		return fmt.Errorf("usage: metiq help %s", cmd.Name)
	}
}
