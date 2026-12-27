package main

import (
	"context"
	"errors"
	"flag"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"fiatjaf.com/nostr"
	"metiq/internal/agent"
	"metiq/internal/agent/toolbuiltin"
	"metiq/internal/config"
	"metiq/internal/policy"
	"metiq/internal/store/state"
	"metiq/internal/tasks"
)

func roleAgentMain(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("metiqd role-agent", flag.ContinueOnError)
	path := fs.String("config", "", "path to the role-agent JSON profile")
	local := fs.Bool("local-rehearsal", false, "use a throwaway signer from stdin (loopback only)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 || *path == "" {
		return errors.New("role-agent requires --config")
	}
	cfg, err := config.LoadRoleAgent(*path, *local)
	if err != nil {
		return err
	}
	var signer nostr.Keyer
	if *local {
		data, err := io.ReadAll(io.LimitReader(os.Stdin, 129))
		if err != nil {
			return errors.New("read rehearsal signer")
		}
		signer, err = config.ResolveSigner(ctx, config.BootstrapConfig{PrivateKey: string(data)}, nil)
		if err != nil {
			return errors.New("invalid rehearsal signer")
		}
	} else {
		connect, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		remote, err := config.ResolveRoleSigner(connect, cfg)
		if err != nil {
			return err
		}
		defer remote.Close()
		signer = remote
	}
	provider, err := roleProvider(cfg, *local)
	if err != nil {
		return err
	}
	return runRoleAgent(ctx, cfg, signer, provider)
}

func roleProvider(cfg config.RoleAgentConfig, rehearsal bool) (agent.Provider, error) {
	if rehearsal {
		return &agent.HTTPProvider{URL: cfg.ModelBaseURL, Client: &http.Client{
			Timeout:       20 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}}, nil
	}
	return agent.BuildProviderWithOverride(cfg.Model, agent.ProviderOverride{BaseURL: cfg.ModelBaseURL})
}

func runRoleAgent(ctx context.Context, cfg config.RoleAgentConfig, signer nostr.Signer, provider agent.Provider) error {
	tools, toolPolicy, closeTools, err := roleTools(cfg)
	if err != nil {
		return err
	}
	defer closeTools()
	runtime, err := agent.NewProviderRuntime(provider, tools)
	if err != nil {
		return err
	}
	return runFleetBoardIntake(ctx, cfg.FleetTasks(), signer, cfg.StateDir,
		func(ctx context.Context, turn tasks.BoardTurn, instructions, text string, complete func(agent.TurnResult, error, []state.UsageAttempt)) {
			gitTurn := ctx.Value(roleGitContextKey{}).(*roleGitTurn)
			gitTurn.enabled = true
			if turn.Role == "worker" {
				instructions += "\nFor this role the harness does not close tasks or accept merge_commit. Use git_commit, git_push_task_branch and request_merge to report verified pushed work."
			}
			ctx = agent.ContextWithToolPolicy(ctx, toolPolicy, cfg.Role)
			r, err := runtime.ProcessTurn(ctx, agent.Turn{
				SessionID:          turn.Task.ID.Hex(),
				StaticSystemPrompt: instructions, UserText: text, Tools: tools.Definitions(),
				ToolPolicy: toolPolicy, ToolPolicyAgentID: cfg.Role,
			})
			complete(r, err, []state.UsageAttempt{{Model: cfg.Model}})
		})
}

func roleTools(cfg config.RoleAgentConfig) (*agent.ToolRegistry, *policy.ToolPolicy, func(), error) {
	tools := agent.NewToolRegistry()
	p := &policy.ToolPolicy{DefaultAction: policy.ToolPolicyDeny}
	add := func(def agent.ToolDefinition, fn agent.ToolFunc) {
		tools.RegisterWithDef(def.Name, fn, def)
		p.Rules = append(p.Rules, policy.ToolPolicyRule{ToolName: def.Name, Action: policy.ToolPolicyAllow})
	}
	if cfg.Role != "worker" && cfg.Role != "reviewer" {
		return tools, p, func() {}, nil
	}
	root, err := os.OpenRoot(cfg.Workspace)
	if err != nil {
		return nil, nil, nil, err
	}
	// Reject Git internals and symlink aliases before opening workspace files.
	safePath := func(path string) (string, error) {
		if !filepath.IsLocal(path) {
			return "", errors.New("path must stay inside the workspace")
		}
		name := filepath.Clean(path)
		prefix := ""
		for _, part := range strings.Split(name, string(filepath.Separator)) {
			if strings.EqualFold(part, ".git") {
				return "", errors.New("Git metadata is not accessible to file tools")
			}
			prefix = filepath.Join(prefix, part)
			info, err := root.Lstat(prefix)
			if err != nil && !os.IsNotExist(err) {
				return "", err
			}
			if err == nil && info.Mode()&os.ModeSymlink != 0 {
				return "", errors.New("workspace file tools do not follow symlinks")
			}
		}
		return name, nil
	}
	add(toolbuiltin.ReadFileDef, func(_ context.Context, args map[string]any) (string, error) {
		path, err := safePath(agent.ArgString(args, "path"))
		if err != nil {
			return "", err
		}
		f, err := root.Open(path)
		if err != nil {
			return "", err
		}
		defer f.Close()
		info, err := f.Stat()
		if err != nil || !info.Mode().IsRegular() {
			return "", errors.New("read_file requires a regular workspace file")
		}
		data, err := io.ReadAll(io.LimitReader(f, 256<<10))
		return string(data), err
	})
	if cfg.Role == "worker" {
		add(toolbuiltin.WriteFileDef, func(_ context.Context, args map[string]any) (string, error) {
			path, err := safePath(agent.ArgString(args, "path"))
			if err != nil {
				return "", err
			}
			return "workspace file written", root.WriteFile(path, []byte(agent.ArgString(args, "content")), 0600)
		})
		pin := func(fn agent.ToolFunc) agent.ToolFunc {
			return func(ctx context.Context, args map[string]any) (string, error) {
				args["directory"] = cfg.Workspace
				return fn(ctx, args)
			}
		}
		add(toolbuiltin.GitStatusDef, pin(toolbuiltin.GitStatusTool))
		add(toolbuiltin.GitDiffDef, pin(func(ctx context.Context, args map[string]any) (string, error) {
			target := agent.ArgString(args, "target")
			if target != "" {
				// Resolve revisions before passing anything to the generic Git tool.
				parts := strings.Split(target, "..")
				if len(parts) > 2 {
					return "", errors.New("expected a revision or two-dot range")
				}
				for i, part := range parts {
					oid, err := roleGit(ctx, cfg, "rev-parse", "--verify", "--end-of-options", part+"^{commit}")
					if err != nil {
						return "", errors.New("invalid Git revision")
					}
					parts[i] = oid
				}
				args["target"] = strings.Join(parts, "..")
			}
			return toolbuiltin.GitDiffTool(ctx, args)
		}))
		registerRoleGit(cfg, add)
		add(toolbuiltin.TestRunDef, pin(func(ctx context.Context, args map[string]any) (string, error) {
			if strings.HasPrefix(agent.ArgString(args, "package"), "-") {
				return "", errors.New("test package must not be a command-line option")
			}
			return toolbuiltin.TestRunTool(ctx, args)
		}))
	}
	return tools, p, func() { _ = root.Close() }, nil
}
