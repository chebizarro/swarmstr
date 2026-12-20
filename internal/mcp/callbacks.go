package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"metiq/internal/agent"
)

// CallbackIdentity is set by the attended local caller, never by the MCP peer.
type CallbackIdentity struct{ Principal, Workspace, Server, Tool string }

type CallbackUI interface {
	Elicit(context.Context, CallbackIdentity, *sdk.ElicitParams) (*sdk.ElicitResult, error)
	ConfirmSampling(context.Context, CallbackIdentity, string, []agent.LLMMessage, int) (bool, error)
	ConfirmSamplingResult(context.Context, CallbackIdentity, string) (bool, error)
}

type CallbackOptions struct {
	Identity CallbackIdentity
	UI       CallbackUI
	// A host-selected plain chat provider, with no tools or workspace context.
	Sampler   agent.ChatProvider
	Model     string
	MaxTokens int
}

// CallAttended uses a dedicated connection and authorizes callbacks only during
// one explicit call. Background connections never advertise these capabilities.
func CallAttended(ctx context.Context, cfg ServerConfig, args map[string]any, opts CallbackOptions) (*sdk.CallToolResult, error) {
	return NewManager().callAttended(ctx, cfg, args, opts, true)
}

func (m *Manager) callAttended(ctx context.Context, cfg ServerConfig, args map[string]any, opts CallbackOptions, setCommandDir bool) (*sdk.CallToolResult, error) {
	if opts.UI == nil || opts.Identity.Principal == "" || opts.Identity.Server == "" || opts.Identity.Tool == "" || !filepath.IsAbs(opts.Identity.Workspace) {
		return nil, fmt.Errorf("MCP callbacks require an attended principal, workspace, server and tool")
	}
	if opts.Sampler != nil && (opts.Model == "" || opts.MaxTokens < 1 || opts.MaxTokens > 2048) {
		return nil, fmt.Errorf("invalid MCP sampling budget")
	}
	workspace, err := filepath.EvalSymlinks(opts.Identity.Workspace)
	if err != nil {
		return nil, err
	}
	opts.Identity.Workspace = workspace
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	transport, err := m.buildTransport(ctx, opts.Identity.Server, cfg)
	if err != nil {
		return nil, err
	}
	if cmd, ok := transport.(*sdk.CommandTransport); ok && setCommandDir {
		cmd.Command.Dir = workspace
	}
	leaseCtx, closeLease := context.WithCancel(ctx)
	defer closeLease()
	lease := callbackLease{ctx: leaseCtx, opts: opts, tokens: int64(opts.MaxTokens)}
	client := sdk.NewClient(&sdk.Implementation{Name: "metiq-attended", Version: "1.0.0"}, lease.clientOptions())
	session, err := client.Connect(ctx, transport, nil)
	if err != nil {
		return nil, err
	}
	return lease.call(session, args, closeLease)
}

type callbackOptionsKey struct{}

// WithAttendedCallbacks allows manager tool calls in a host-owned turn to
// negotiate elicitation on a dedicated connection, never on the shared session.
func WithAttendedCallbacks(ctx context.Context, opts CallbackOptions) context.Context {
	return context.WithValue(ctx, callbackOptionsKey{}, opts)
}

type callbackLease struct {
	ctx    context.Context
	opts   CallbackOptions
	active atomic.Bool
	// The SDK serializes client callbacks on a connection.
	calls  int
	tokens int64
}

func (l *callbackLease) call(session *sdk.ClientSession, args map[string]any, cancel context.CancelFunc) (*sdk.CallToolResult, error) {
	defer func() { l.active.Store(false); cancel(); _ = session.Close() }()
	l.active.Store(true)
	return session.CallTool(l.ctx, &sdk.CallToolParams{Name: l.opts.Identity.Tool, Arguments: args})
}

func (l *callbackLease) clientOptions() *sdk.ClientOptions {
	options := &sdk.ClientOptions{Capabilities: &sdk.ClientCapabilities{Elicitation: &sdk.ElicitationCapabilities{Form: &sdk.FormElicitationCapabilities{}, URL: &sdk.URLElicitationCapabilities{}}}, ElicitationHandler: l.elicit}
	if l.opts.Sampler != nil {
		options.CreateMessageHandler = l.sample
	}
	return options
}

func (l *callbackLease) authorize(ctx context.Context) (context.Context, func(), error) {
	if !l.active.Load() || l.ctx.Err() != nil || ctx.Err() != nil || l.calls >= 4 {
		return nil, nil, fmt.Errorf("MCP callback unavailable or budget exhausted")
	}
	l.calls++
	child, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(l.ctx, cancel)
	return child, func() { stop(); cancel() }, nil
}

func (l *callbackLease) elicit(ctx context.Context, req *sdk.ElicitRequest) (*sdk.ElicitResult, error) {
	ctx, done, err := l.authorize(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	p := req.Params
	input, err := json.Marshal(p)
	if err != nil || len(input) > 16<<10 {
		return nil, fmt.Errorf("MCP elicitation exceeds input budget")
	}
	if p.Mode == "url" {
		u, err := url.Parse(p.URL)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || p.ElicitationID == "" {
			return nil, fmt.Errorf("MCP URL elicitation requires an HTTPS URL without userinfo and an elicitation ID")
		}
	}
	res, err := l.opts.UI.Elicit(ctx, l.opts.Identity, p)
	if err != nil {
		return nil, err
	}
	if ctx.Err() != nil || l.ctx.Err() != nil {
		return &sdk.ElicitResult{Action: "cancel"}, nil
	}
	if res == nil {
		return nil, fmt.Errorf("no MCP elicitation answer")
	}
	switch res.Action {
	case "accept", "decline", "cancel":
	default:
		return nil, fmt.Errorf("invalid MCP elicitation answer")
	}
	clean := &sdk.ElicitResult{Action: res.Action}
	if res.Action == "accept" && p.Mode != "url" {
		data, err := json.Marshal(res.Content)
		if err != nil || len(data) > 16<<10 || res.Content == nil {
			return nil, fmt.Errorf("invalid or oversized MCP form response")
		}
		clean.Content = res.Content
	}
	return clean, nil
}

func (l *callbackLease) sample(ctx context.Context, req *sdk.CreateMessageRequest) (*sdk.CreateMessageResult, error) {
	ctx, done, err := l.authorize(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	p := req.Params
	if p == nil || p.MaxTokens <= 0 || l.tokens <= 0 || (p.IncludeContext != "" && p.IncludeContext != "none") || len(p.Messages) == 0 || len(p.Messages) > 32 {
		return nil, fmt.Errorf("unsupported MCP sampling request")
	}
	messages := make([]agent.LLMMessage, 0, len(p.Messages)+1)
	bytes := len(p.SystemPrompt)
	if p.SystemPrompt != "" {
		messages = append(messages, agent.LLMMessage{Role: "system", Content: p.SystemPrompt})
	}
	for _, message := range p.Messages {
		if message == nil || (message.Role != "user" && message.Role != "assistant") {
			return nil, fmt.Errorf("unsupported MCP sampling role")
		}
		text, ok := message.Content.(*sdk.TextContent)
		if !ok || text == nil {
			return nil, fmt.Errorf("only text MCP sampling is supported")
		}
		bytes += len(text.Text)
		if bytes > 16<<10 {
			return nil, fmt.Errorf("MCP sampling exceeds input budget")
		}
		messages = append(messages, agent.LLMMessage{Role: string(message.Role), Content: text.Text})
	}
	tokens := min(p.MaxTokens, l.tokens)
	l.tokens -= tokens
	ok, err := l.opts.UI.ConfirmSampling(ctx, l.opts.Identity, l.opts.Model, messages, int(tokens))
	if err != nil || !ok || ctx.Err() != nil || l.ctx.Err() != nil {
		return nil, fmt.Errorf("MCP sampling not approved")
	}
	response, err := l.opts.Sampler.Chat(ctx, messages, nil, agent.ChatOptions{MaxTokens: int(tokens)})
	if err != nil || response == nil || len(response.ToolCalls) != 0 || len(response.Content) > 16<<10 || strings.TrimSpace(response.Content) == "" {
		return nil, fmt.Errorf("MCP sampling failed or returned unsupported output")
	}
	if ctx.Err() != nil || l.ctx.Err() != nil {
		return nil, fmt.Errorf("MCP sampling cancelled")
	}
	ok, err = l.opts.UI.ConfirmSamplingResult(ctx, l.opts.Identity, response.Content)
	if err != nil || !ok || ctx.Err() != nil || l.ctx.Err() != nil {
		return nil, fmt.Errorf("MCP sampling response not approved")
	}
	return &sdk.CreateMessageResult{Role: "assistant", Model: l.opts.Model, Content: &sdk.TextContent{Text: response.Content}}, nil
}
