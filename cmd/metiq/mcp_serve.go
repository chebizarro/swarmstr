package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	mcppkg "metiq/internal/mcp"
	"metiq/internal/policy"
)

func runMCPServe(args []string) error {
	fs := flag.NewFlagSet("mcp serve", flag.ContinueOnError)
	var stdio bool
	var policyPath string
	opts := mcppkg.WorkspaceServerOptions{}
	fs.BoolVar(&stdio, "stdio", false, "serve MCP on stdin/stdout")
	fs.StringVar(&opts.Workspace, "workspace", ".", "workspace root")
	fs.StringVar(&policyPath, "policy", "", "local tool policy JSON file")
	fs.Func("allow", "allow one workspace-relative file (repeatable)", func(value string) error { opts.Paths = append(opts.Paths, value); return nil })
	if err := fs.Parse(args); err != nil {
		return err
	}
	if !stdio || fs.NArg() != 0 {
		return fmt.Errorf("usage: metiq mcp serve --stdio [--workspace <dir>] [--allow <file>]...")
	}
	if policyPath != "" {
		if err := readMCPToolPolicy(policyPath, &opts.Policy); err != nil {
			return err
		}
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	return mcppkg.ServeWorkspaceStdio(ctx, opts)
}

func readMCPToolPolicy(path string, p *policy.ToolPolicy) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, (1<<20)+1))
	if err != nil {
		return err
	}
	if len(data) > 1<<20 || json.Unmarshal(data, p) != nil || (p.DefaultAction != "" && !p.DefaultAction.Valid()) {
		return fmt.Errorf("invalid MCP tool policy")
	}
	for _, rule := range p.Rules {
		if !rule.Action.Valid() {
			return fmt.Errorf("invalid MCP tool policy rule action")
		}
	}
	return nil
}
