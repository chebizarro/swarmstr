package mcp

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// ServerConnection represents a live connection to an MCP server.
type ServerConnection struct {
	callbackConfig *ServerConfig
	Name           string
	Client         *mcp.Client
	Session        *mcp.ClientSession
	Tools          []*mcp.Tool
	Capabilities   CapabilitySnapshot
	ServerInfo     *ServerInfoSnapshot
	Instructions   string
	// Optional RPC overrides primarily used by tests and synthetic connections.
	CallToolFunc      func(context.Context, *mcp.CallToolParams) (*mcp.CallToolResult, error)
	ListResourcesFunc func(context.Context, *mcp.ListResourcesParams) (*mcp.ListResourcesResult, error)
	ReadResourceFunc  func(context.Context, *mcp.ReadResourceParams) (*mcp.ReadResourceResult, error)
	ListPromptsFunc   func(context.Context, *mcp.ListPromptsParams) (*mcp.ListPromptsResult, error)
	GetPromptFunc     func(context.Context, *mcp.GetPromptParams) (*mcp.GetPromptResult, error)

	ListResourceTemplatesFunc func(context.Context, *mcp.ListResourceTemplatesParams) (*mcp.ListResourceTemplatesResult, error)
}

func (c *ServerConnection) callTool(ctx context.Context, params *mcp.CallToolParams) (*mcp.CallToolResult, error) {
	if c == nil {
		return nil, fmt.Errorf("server is not connected")
	}
	if c.CallToolFunc != nil {
		return c.CallToolFunc(ctx, params)
	}
	if c.Session == nil {
		return nil, fmt.Errorf("server session unavailable")
	}
	return c.Session.CallTool(ctx, params)
}

func (c *ServerConnection) listResources(ctx context.Context, params *mcp.ListResourcesParams) (*mcp.ListResourcesResult, error) {
	if c == nil {
		return nil, fmt.Errorf("server is not connected")
	}
	if c.ListResourcesFunc != nil {
		return c.ListResourcesFunc(ctx, params)
	}
	if c.Session == nil {
		return nil, fmt.Errorf("server session unavailable")
	}
	return c.Session.ListResources(ctx, params)
}

func (c *ServerConnection) readResource(ctx context.Context, params *mcp.ReadResourceParams) (*mcp.ReadResourceResult, error) {
	if c == nil {
		return nil, fmt.Errorf("server is not connected")
	}
	if c.ReadResourceFunc != nil {
		return c.ReadResourceFunc(ctx, params)
	}
	if c.Session == nil {
		return nil, fmt.Errorf("server session unavailable")
	}
	return c.Session.ReadResource(ctx, params)
}

func (c *ServerConnection) listResourceTemplates(ctx context.Context, params *mcp.ListResourceTemplatesParams) (*mcp.ListResourceTemplatesResult, error) {
	if c == nil {
		return nil, fmt.Errorf("server is not connected")
	}
	if c.ListResourceTemplatesFunc != nil {
		return c.ListResourceTemplatesFunc(ctx, params)
	}
	if c.Session == nil {
		return nil, fmt.Errorf("server session unavailable")
	}
	return c.Session.ListResourceTemplates(ctx, params)
}

func (c *ServerConnection) listPrompts(ctx context.Context, params *mcp.ListPromptsParams) (*mcp.ListPromptsResult, error) {
	if c == nil {
		return nil, fmt.Errorf("server is not connected")
	}
	if c.ListPromptsFunc != nil {
		return c.ListPromptsFunc(ctx, params)
	}
	if c.Session == nil {
		return nil, fmt.Errorf("server session unavailable")
	}
	return c.Session.ListPrompts(ctx, params)
}

func (c *ServerConnection) getPrompt(ctx context.Context, params *mcp.GetPromptParams) (*mcp.GetPromptResult, error) {
	if c == nil {
		return nil, fmt.Errorf("server is not connected")
	}
	if c.GetPromptFunc != nil {
		return c.GetPromptFunc(ctx, params)
	}
	if c.Session == nil {
		return nil, fmt.Errorf("server session unavailable")
	}
	return c.Session.GetPrompt(ctx, params)
}

func (m *Manager) defaultConnectServer(ctx context.Context, name string, cfg ServerConfig) (*ServerConnection, error) {
	client := mcp.NewClient(&mcp.Implementation{
		Name:    "metiq",
		Version: "1.0.0",
	}, nil)

	transport, err := m.buildTransport(ctx, name, cfg)
	if err != nil {
		return nil, err
	}

	session, err := client.Connect(ctx, transport, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to connect: %w", err)
	}

	connected := &ServerConnection{
		callbackConfig: &cfg,
		Name:           name,
		Client:         client,
		Session:        session,
	}
	refreshed, err := refreshConnectedServer(ctx, name, connected)
	if err != nil {
		_ = session.Close()
		return nil, err
	}
	return refreshed, nil
}

func refreshConnectedServer(ctx context.Context, name string, conn *ServerConnection) (*ServerConnection, error) {
	if conn == nil || conn.Session == nil {
		return nil, fmt.Errorf("server %s is not connected", name)
	}
	refreshed := *conn
	initResult := conn.Session.InitializeResult()
	refreshed.Capabilities = capabilitySnapshotFromInit(initResult)
	refreshed.ServerInfo = serverInfoSnapshotFromInit(initResult)
	refreshed.Instructions = ""
	if initResult != nil {
		refreshed.Instructions = strings.TrimSpace(initResult.Instructions)
	}

	var tools []*mcp.Tool
	if initResult != nil && initResult.Capabilities != nil && initResult.Capabilities.Tools != nil {
		for tool, err := range conn.Session.Tools(ctx, nil) {
			if err != nil {
				log.Printf("[mcp] error listing tool from %s: %v", name, err)
				continue
			}
			tools = append(tools, tool)
		}
		log.Printf("[mcp] server %s: %d tools available", name, len(tools))
	}
	refreshed.Tools = tools
	return &refreshed, nil
}

func (m *Manager) buildTransport(ctx context.Context, serverName string, cfg ServerConfig) (mcp.Transport, error) {
	// Build transport based on configuration.
	transportType := cfg.Type

	// Auto-detect transport type.
	if transportType == "" {
		if cfg.URL != "" {
			transportType = "sse"
		} else if cfg.Command != "" {
			transportType = "stdio"
		} else {
			return nil, fmt.Errorf("either URL or command must be provided")
		}
	}

	switch transportType {
	case "sse", "http", "sse-legacy":
		if cfg.URL == "" {
			return nil, fmt.Errorf("URL is required for SSE/HTTP transport")
		}
		endpoint, err := url.Parse(cfg.URL)
		if err != nil || mcpOrigin(endpoint) == "" {
			return nil, fmt.Errorf("MCP endpoint must be an HTTP(S) URL without userinfo")
		}
		origin := mcpOrigin(endpoint)
		headers := trimStringMap(cfg.Headers)
		m.mu.RLock()
		authProvider := m.authHeader
		m.mu.RUnlock()
		if authProvider != nil {
			dynamicHeaders, err := authProvider(ctx, serverName, cfg)
			if err != nil {
				return nil, err
			}
			if len(dynamicHeaders) > 0 {
				if headers == nil {
					headers = map[string]string{}
				}
				for key, value := range dynamicHeaders {
					key = strings.TrimSpace(key)
					value = strings.TrimSpace(value)
					if key == "" || value == "" {
						continue
					}
					headers[key] = value
				}
			}
		}
		client := &http.Client{
			Transport: &headerTransport{base: http.DefaultTransport, headers: headers, origin: origin},
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if mcpOrigin(req.URL) != origin {
					return fmt.Errorf("MCP cross-origin redirect refused")
				}
				if len(via) >= 10 {
					return fmt.Errorf("MCP redirect limit exceeded")
				}
				return nil
			},
		}
		if transportType == "sse-legacy" {
			return &mcp.SSEClientTransport{Endpoint: cfg.URL, HTTPClient: client}, nil
		}
		return &mcp.StreamableClientTransport{Endpoint: cfg.URL, HTTPClient: client}, nil
	case "stdio":
		if cfg.Command == "" {
			return nil, fmt.Errorf("command is required for stdio transport")
		}
		cmd := exec.CommandContext(ctx, cfg.Command, cfg.Args...)
		cmd.Env = buildStdioCommandEnv(cfg.Env)
		return &mcp.CommandTransport{Command: cmd}, nil
	default:
		return nil, fmt.Errorf("unsupported transport type: %s (supported: stdio, sse, sse-legacy, http)", transportType)
	}
}

func capabilitySnapshotFromInit(initResult *mcp.InitializeResult) CapabilitySnapshot {
	if initResult == nil || initResult.Capabilities == nil {
		return CapabilitySnapshot{}
	}
	caps := initResult.Capabilities
	return CapabilitySnapshot{
		Tools:     caps.Tools != nil,
		Resources: caps.Resources != nil,
		Prompts:   caps.Prompts != nil,
		Logging:   caps.Logging != nil,
	}
}

func serverInfoSnapshotFromInit(initResult *mcp.InitializeResult) *ServerInfoSnapshot {
	if initResult == nil || initResult.ServerInfo == nil {
		return nil
	}
	info := initResult.ServerInfo
	return &ServerInfoSnapshot{
		Name:    strings.TrimSpace(info.Name),
		Title:   strings.TrimSpace(info.Title),
		Version: strings.TrimSpace(info.Version),
	}
}

func cloneServerInfo(info *ServerInfoSnapshot) *ServerInfoSnapshot {
	if info == nil {
		return nil
	}
	cp := *info
	return &cp
}

func classifyConnectError(err error) ConnectionState {
	msg := strings.ToLower(strings.TrimSpace(err.Error()))
	switch {
	case strings.Contains(msg, "401"),
		strings.Contains(msg, "403"),
		strings.Contains(msg, "unauthorized"),
		strings.Contains(msg, "forbidden"),
		strings.Contains(msg, "needs auth"),
		strings.Contains(msg, "need auth"),
		strings.Contains(msg, "auth required"),
		strings.Contains(msg, "authentication"):
		return ConnectionStateNeedsAuth
	default:
		return ConnectionStateFailed
	}
}

func closeConnections(connections []*ServerConnection) {
	for _, conn := range connections {
		if conn == nil || conn.Session == nil {
			continue
		}
		if err := conn.Session.Close(); err != nil {
			log.Printf("[mcp] close session error: %v", err)
		}
	}
}

func (m *Manager) emitStateChanges(changes []StateChange) {
	if len(changes) == 0 {
		return
	}
	m.mu.RLock()
	observer := m.observe
	m.mu.RUnlock()
	if observer == nil {
		return
	}
	for _, change := range changes {
		observer(change)
	}
}

func runtimeMillis(ts time.Time) int64 {
	if ts.IsZero() {
		return 0
	}
	return ts.UnixMilli()
}

var stdioEnvAllowlist = []string{
	"PATH",
	"HOME",
	"TMPDIR",
	"TMP",
	"TEMP",
	"SYSTEMROOT",
	"COMSPEC",
}

func buildStdioCommandEnv(explicit map[string]string) []string {
	envMap := map[string]string{}
	for _, key := range stdioEnvAllowlist {
		value := strings.TrimSpace(os.Getenv(key))
		if value == "" {
			continue
		}
		envMap[key] = value
	}
	for key, value := range explicit {
		key = strings.TrimSpace(key)
		if key == "" {
			continue
		}
		envMap[key] = value
	}
	env := make([]string, 0, len(envMap))
	for key, value := range envMap {
		env = append(env, fmt.Sprintf("%s=%s", key, value))
	}
	return env
}

// headerTransport is an http.RoundTripper that adds custom headers to requests.
// headerTransport is an http.RoundTripper that adds custom headers to requests.
type headerTransport struct {
	base    http.RoundTripper
	headers map[string]string
	origin  string
}

func mcpOrigin(u *url.URL) string {
	if u == nil || u.User != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return ""
	}
	port := u.Port()
	if port == "" {
		if u.Scheme == "http" {
			port = "80"
		} else {
			port = "443"
		}
	}
	return u.Scheme + "://" + strings.ToLower(u.Hostname()) + ":" + port
}

func (t *headerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.origin == "" || mcpOrigin(req.URL) != t.origin {
		return nil, fmt.Errorf("MCP cross-origin request refused")
	}
	req = req.Clone(req.Context())
	for key, value := range t.headers {
		req.Header.Set(key, value)
	}
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(req)
}

// extractContentText extracts text from MCP content array.
