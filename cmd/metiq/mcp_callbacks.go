package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/signal"
	"os/user"
	"path/filepath"
	"strings"
	"syscall"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/term"
	"metiq/internal/agent"
	mcppkg "metiq/internal/mcp"
)

func runMCPCall(args []string) error {
	fs := flag.NewFlagSet("mcp call", flag.ContinueOnError)
	var cfg mcppkg.ServerConfig
	var model, workspace, tool, argsJSON string
	var argv stringListFlag
	var maxTokens int
	fs.StringVar(&cfg.Type, "transport", "", "http, sse-legacy, or stdio")
	fs.StringVar(&cfg.URL, "url", "", "MCP endpoint")
	fs.StringVar(&cfg.Command, "command", "", "local MCP executable")
	fs.Var(&argv, "arg", "argument to --command (repeatable)")
	fs.StringVar(&workspace, "workspace", ".", "local workspace identity for approvals; not shared")
	fs.StringVar(&tool, "tool", "", "MCP tool name")
	fs.StringVar(&argsJSON, "arguments", "{}", "tool arguments object (JSON)")
	fs.StringVar(&model, "sample-model", "", "opt in to attended OpenAI sampling with this model")
	fs.IntVar(&maxTokens, "sample-tokens", 512, "total output token budget for sampling callbacks")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 || tool == "" || (cfg.URL == "") == (cfg.Command == "") || !term.IsTerminal(int(os.Stdin.Fd())) || !term.IsTerminal(int(os.Stderr.Fd())) {
		return fmt.Errorf("mcp call requires an interactive terminal, --tool, and exactly one of --url or --command")
	}
	var arguments map[string]any
	if json.Unmarshal([]byte(argsJSON), &arguments) != nil || arguments == nil {
		return fmt.Errorf("--arguments must be a JSON object")
	}
	who, err := user.Current()
	if err != nil {
		return fmt.Errorf("identify local MCP principal: %w", err)
	}
	workspace, err = filepath.Abs(workspace)
	if err != nil {
		return err
	}
	cfg.Args = []string(argv)
	server := cfg.Command
	if cfg.URL != "" {
		endpoint, err := url.Parse(cfg.URL)
		if err != nil {
			return fmt.Errorf("invalid MCP endpoint")
		}
		server = endpoint.Scheme + "://" + endpoint.Host
	}
	opts := mcppkg.CallbackOptions{Identity: mcppkg.CallbackIdentity{Principal: who.Uid, Workspace: workspace, Server: server, Tool: tool}, Model: model, MaxTokens: maxTokens}
	if model != "" {
		key := strings.TrimSpace(os.Getenv("OPENAI_API_KEY"))
		if key == "" {
			return fmt.Errorf("--sample-model requires OPENAI_API_KEY")
		}
		opts.Sampler = &agent.OpenAIChatProviderChat{BaseURL: "https://api.openai.com/v1", APIKey: key, Model: model}
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	ctx, cancelCall := context.WithCancel(ctx)
	defer cancelCall()
	opts.UI = terminalMCPUI{in: os.Stdin, out: os.Stderr, abort: cancelCall}
	result, err := mcppkg.CallAttended(ctx, cfg, arguments, opts)
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(result)
}

type terminalMCPUI struct {
	in      io.Reader
	out     io.Writer
	abort   context.CancelFunc
	openURL func(context.Context, string) error
}

// A dedicated CLI call is retired if an active terminal read is cancelled.
// No later callback can compete for stdin with the abandoned read.
func (ui terminalMCPUI) prompt(ctx context.Context, label string, confirm bool) (string, error) {
	type reply struct {
		text string
		err  error
	}
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	ch := make(chan reply, 1)
	go func() {
		in := io.LimitReader(ui.in, (16<<10)+1)
		if confirm {
			yes, err := promptConfirm(in, ui.out, label, false)
			if yes {
				ch <- reply{"yes", err}
			} else {
				ch <- reply{"no", err}
			}
			return
		}
		text, err := promptText(in, ui.out, label, "cancel", false)
		ch <- reply{text, err}
	}()
	select {
	case <-ctx.Done():
		if ui.abort != nil {
			ui.abort()
		}
		return "", ctx.Err()
	case reply := <-ch:
		return reply.text, reply.err
	}
}

func (ui terminalMCPUI) heading(id mcppkg.CallbackIdentity, kind string) {
	fmt.Fprintf(ui.out, "MCP %s: server=%q tool=%q local-user=%q workspace=%q\n", kind, id.Server, id.Tool, id.Principal, id.Workspace)
}

func (ui terminalMCPUI) Elicit(ctx context.Context, id mcppkg.CallbackIdentity, p *sdk.ElicitParams) (*sdk.ElicitResult, error) {
	ui.heading(id, "elicitation")
	fmt.Fprintf(ui.out, "Server message: %q\n", p.Message)
	if p.Mode == "url" {
		fmt.Fprintf(ui.out, "Requested URL: %q\n", p.URL)
		action, err := ui.prompt(ctx, "Type open to launch the browser, decline to refuse, or cancel", false)
		if err != nil {
			return nil, err
		}
		switch action {
		case "open":
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			openURL := ui.openURL
			if openURL == nil {
				openURL = func(ctx context.Context, target string) error { return browserCommand(ctx, target).Run() }
			}
			if err := openURL(ctx, p.URL); err != nil {
				return nil, fmt.Errorf("open elicitation URL: %w", err)
			}
			return &sdk.ElicitResult{Action: "accept"}, nil
		case "decline", "cancel":
			return &sdk.ElicitResult{Action: action}, nil
		default:
			return nil, fmt.Errorf("unknown MCP URL elicitation action")
		}
	}
	schema, err := json.MarshalIndent(p.RequestedSchema, "", "  ")
	if err != nil {
		return nil, err
	}
	fmt.Fprintf(ui.out, "Requested form (do not enter secrets):\n%s\n", schema)
	answer, err := ui.prompt(ctx, "Enter a JSON object to submit, or type decline or cancel", false)
	if err != nil {
		return nil, err
	}
	if answer == "decline" || answer == "cancel" {
		return &sdk.ElicitResult{Action: answer}, nil
	}
	var content map[string]any
	if json.Unmarshal([]byte(answer), &content) != nil || content == nil {
		return nil, fmt.Errorf("invalid MCP form response")
	}
	return &sdk.ElicitResult{Action: "accept", Content: content}, nil
}

func (ui terminalMCPUI) ConfirmSampling(ctx context.Context, id mcppkg.CallbackIdentity, model string, messages []agent.LLMMessage, tokens int) (bool, error) {
	ui.heading(id, "sampling")
	for _, msg := range messages {
		fmt.Fprintf(ui.out, "%s: %q\n", msg.Role, msg.Content)
	}
	yes, err := ui.prompt(ctx, fmt.Sprintf("Send these messages to OpenAI model %q (max %d output tokens)?", model, tokens), true)
	return yes == "yes", err
}

func (ui terminalMCPUI) ConfirmSamplingResult(ctx context.Context, id mcppkg.CallbackIdentity, result string) (bool, error) {
	ui.heading(id, "sampling response")
	fmt.Fprintf(ui.out, "Model response: %q\n", result)
	yes, err := ui.prompt(ctx, "Release this response to the MCP server?", true)
	return yes == "yes", err
}
