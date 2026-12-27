package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"metiq/internal/agent"
)

const version = "0.1.0"

type gitSettings struct {
	Branch      string `json:"branch"`
	Remote      string `json:"remote,omitempty"`
	AuthorName  string `json:"author_name"`
	AuthorEmail string `json:"author_email"`
}
type settings struct {
	Git         gitSettings `json:"git"`
	TestCommand []string    `json:"test_command,omitempty"`
}
type hostPolicy struct {
	Tools    []string          `json:"tools"`
	Remotes  map[string]string `json:"remotes"`
	Settings settings          `json:"tool_settings"`
}
type outcomeDefinition struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}
type turnParams struct {
	Outcomes     []outcomeDefinition `json:"outcomes,omitempty"`
	Instructions string              `json:"instructions"`
	Input        string              `json:"input"`
	Workspace    string              `json:"workspace"`
	Model        string              `json:"model"`
	BaseURL      string              `json:"provider_base_url"`
	Allowed      []string            `json:"allowed_tools"`
	Settings     struct {
		Git *gitSettings `json:"git"`
	} `json:"tool_settings"`
	Limits struct {
		MaxSteps            int `json:"max_steps"`
		TimeoutMS           int `json:"timeout_ms"`
		ContextWindowTokens int `json:"context_window_tokens"`
	} `json:"limits"`
}
type callReport struct {
	Name       string            `json:"name"`
	Arguments  map[string]string `json:"arguments"`
	Success    bool              `json:"success"`
	DurationMS int64             `json:"duration_ms"`
}
type result struct {
	DeclaredOutcome string           `json:"declared_outcome"`
	Text            string           `json:"text"`
	Outcome         string           `json:"outcome"`
	Model           string           `json:"model"`
	Usage           *agent.TurnUsage `json:"usage,omitempty"`
	Calls           []callReport     `json:"tool_calls"`
}
type rpcRequest struct {
	Version string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}
type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func decode(data []byte, dst any) error {
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(dst); err != nil {
		return err
	}
	if d.Decode(new(any)) != io.EOF {
		return errors.New("expected one JSON value")
	}
	return nil
}

type providerFactory func(turnParams) (agent.Provider, error)

// modelProvider routes any model ID Metiq can serve, hosted or local, with
// credentials from the environment. A model ID Metiq does not recognise is
// served from provider_base_url as an OpenAI-compatible endpoint.
func modelProvider(p turnParams) (agent.Provider, error) {
	m := strings.ToLower(strings.TrimSpace(p.Model))
	// Thete's tool policy must be the only tool surface. Refuse the routes that
	// are not plain model APIs: the echo stub, the generic HTTP agent endpoint,
	// and Copilot, which brings its own tools and stored OAuth state.
	switch {
	case m == "echo", m == "http", m == "http-default", m == "github-copilot", m == "copilot-cli", strings.HasPrefix(m, "copilot-cli/"),
		strings.Contains(strings.ToLower(p.BaseURL), "githubcopilot.com"):
		return nil, errors.New("unsupported model")
	}
	// These adapters have fixed endpoints and would silently ignore an override.
	if p.BaseURL != "" && (m == "anthropic" || m == "gemini" || m == "cohere" ||
		strings.HasPrefix(m, "claude-") || strings.HasPrefix(m, "gemini-") || strings.HasPrefix(m, "command-")) {
		return nil, errors.New("unsupported provider override")
	}
	return agent.BuildProviderWithOverride(p.Model, agent.ProviderOverride{BaseURL: p.BaseURL})
}

// privateHost reports whether host is this machine or a private-network
// address, the same test Metiq uses before it allows a keyless endpoint.
func privateHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && (ip.IsLoopback() || ip.IsPrivate())
}

func providerFamilies() []string {
	var ids []string
	for _, d := range agent.DefaultProviderRegistry().Descriptors() {
		ids = append(ids, d.ID)
	}
	slices.Sort(ids)
	return ids
}

func serve(in io.Reader, out io.Writer, host hostPolicy, provider providerFactory) error {
	scanner := bufio.NewScanner(in)
	scanner.Buffer(make([]byte, 4096), 2<<20)
	encoder := json.NewEncoder(out)
	var output, state sync.Mutex
	var active context.CancelFunc
	var workers sync.WaitGroup
	var writeErr error
	send := func(id json.RawMessage, value any, failure *rpcError) {
		output.Lock()
		defer output.Unlock()
		if writeErr != nil {
			return
		}
		msg := map[string]any{"jsonrpc": "2.0", "id": id}
		if failure != nil {
			msg["error"] = failure
		} else {
			msg["result"] = value
		}
		writeErr = encoder.Encode(msg)
	}
	for scanner.Scan() {
		line := scanner.Bytes()
		var q rpcRequest
		if !json.Valid(line) {
			send(nil, nil, &rpcError{-32700, "Parse error"})
			continue
		}
		if json.Unmarshal(line, &q) != nil || q.Version != "2.0" || q.Method == "" || !validID(q.ID) {
			send(nil, nil, &rpcError{-32600, "Invalid request"})
			continue
		}
		reply := func(value any, failure *rpcError) {
			if q.ID != nil {
				send(q.ID, value, failure)
			}
		}
		switch q.Method {
		case "initialize":
			reply(map[string]any{"version": version, "tools": toolNames, "providers": providerFamilies()}, nil)
		case "turn.cancel":
			state.Lock()
			running := active != nil
			if running {
				active()
			}
			state.Unlock()
			reply(map[string]bool{"cancelled": running}, nil)
		case "turn.run":
			// A run needs an ID so the driver can observe its terminal outcome.
			if q.ID == nil {
				continue
			}
			var p turnParams
			if decode(q.Params, &p) != nil || !p.valid(host) {
				reply(nil, &rpcError{-32602, "Invalid turn parameters or tool settings"})
				continue
			}
			state.Lock()
			if active != nil {
				state.Unlock()
				reply(nil, &rpcError{-32001, "Turn already running"})
				continue
			}
			ctx, cancel := context.WithTimeout(context.Background(), time.Duration(p.Limits.TimeoutMS)*time.Millisecond)
			active = cancel
			state.Unlock()
			workers.Add(1)
			go func() {
				defer workers.Done()
				res := runTurn(ctx, p, host, provider)
				state.Lock()
				active = nil
				cancel()
				send(q.ID, res, nil)
				state.Unlock()
			}()
		default:
			reply(nil, &rpcError{-32601, "Method not found"})
		}
	}
	state.Lock()
	if active != nil {
		active()
	}
	state.Unlock()
	workers.Wait()
	if err := scanner.Err(); err != nil {
		return err
	}
	return writeErr
}

func validID(id json.RawMessage) bool {
	if id == nil {
		return true
	}
	switch id[0] {
	case '"', 'n', '-', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
		return true
	}
	return false
}

// Bounds for limits.context_window_tokens. The lower bound leaves room for
// instructions, tool definitions and one file; the upper bound only rejects
// nonsense.
const (
	minContextWindowTokens = 2048
	maxContextWindowTokens = 10_000_000
)

func (p *turnParams) valid(host hostPolicy) bool {
	if p.Limits.MaxSteps == 0 {
		p.Limits.MaxSteps = 8
	}
	if p.Limits.TimeoutMS == 0 {
		p.Limits.TimeoutMS = 120000
	}
	if p.Limits.MaxSteps < 1 || p.Limits.MaxSteps > 100 || p.Limits.TimeoutMS < 1 || p.Limits.TimeoutMS > 3600000 {
		return false
	}
	if p.Limits.ContextWindowTokens == 0 {
		// The tool loop sizes its tool-result budget from this window. Left at
		// zero it assumes about 1,000 characters for the whole conversation and
		// blanks every tool result longer than a line.
		p.Limits.ContextWindowTokens = agent.ResolveModelContext(p.Model).ContextWindowTokens
	}
	if p.Limits.ContextWindowTokens < minContextWindowTokens || p.Limits.ContextWindowTokens > maxContextWindowTokens {
		return false
	}
	if strings.TrimSpace(p.Input) == "" || strings.TrimSpace(p.Model) == "" || p.Workspace == "" {
		return false
	}
	seen := make(map[string]bool, len(p.Outcomes))
	for _, outcome := range p.Outcomes {
		if strings.TrimSpace(outcome.Name) == "" || seen[outcome.Name] {
			return false
		}
		seen[outcome.Name] = true
	}
	if p.Settings.Git != nil {
		git := *p.Settings.Git
		fixed := host.Settings.Git
		if _, ok := host.Remotes[git.Remote]; !ok || !git.valid() ||
			!matchesBranch(git.Branch, fixed.Branch) || git.AuthorName != fixed.AuthorName || git.AuthorEmail != fixed.AuthorEmail {
			return false
		}
	}
	if p.BaseURL != "" {
		u, err := url.Parse(p.BaseURL)
		if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return false
		}
		// Plain HTTP only to this machine or a private-network address, where
		// local model servers live; anything else must be HTTPS.
		if u.Scheme != "https" && !(u.Scheme == "http" && privateHost(u.Hostname())) {
			return false
		}
	}
	return true
}

func runTurn(ctx context.Context, p turnParams, host hostPolicy, factory providerFactory) (res result) {
	res = result{Outcome: "failed", Model: p.Model, Calls: []callReport{}}
	defer func() {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			res.Outcome = "limit"
		} else if ctx.Err() != nil {
			res.Outcome = "cancelled"
		}
	}()
	w, err := openWorkspace(p.Workspace)
	if err != nil {
		return
	}
	defer w.root.Close()
	provider, err := factory(p)
	if err != nil {
		return
	}
	policy, report := w.tools(host, p)
	runtime, err := agent.NewProviderRuntime(provider, report)
	if err != nil {
		return
	}
	r, err := runtime.ProcessTurn(agent.ContextWithToolPolicy(ctx, policy, ""), agent.Turn{
		StaticSystemPrompt: p.Instructions, UserText: p.Input, ToolPolicy: policy,
		ContextWindowTokens:  p.Limits.ContextWindowTokens,
		MaxAgenticIterations: p.Limits.MaxSteps, StopAtAgenticIterationLimit: true, ToolEventSink: report.event,
	})
	res.Text = r.Text
	res.Calls = report.calls
	if r.StopReason == agent.TurnStopReasonToolCompletion && err == nil {
		res.DeclaredOutcome = report.declaredOutcome
	}
	if r.Usage != (agent.TurnUsage{}) {
		res.Usage = &r.Usage
	}
	if r.Accounting != nil && r.Accounting.Model != "" {
		res.Model = r.Accounting.Model
	}
	if err == nil {
		switch r.StopReason {
		case agent.TurnStopReasonMaxIterations, agent.TurnStopReasonForcedSummary, agent.TurnStopReasonLoopBlocked:
			res.Outcome = "limit"
		default:
			res.Outcome = "completed"
		}
	}
	return
}

func main() {
	// Core diagnostics can contain untrusted provider detail. Never emit them.
	log.SetOutput(io.Discard)
	filename := flag.String("policy", "", "host policy JSON file (omitted: deny all tools)")
	flag.Parse()
	var host hostPolicy
	if *filename != "" {
		data, err := os.ReadFile(*filename)
		if err != nil || decode(data, &host) != nil || !host.valid() {
			fmt.Fprintln(os.Stderr, "thete: invalid host policy")
			os.Exit(2)
		}
	}
	if serve(os.Stdin, os.Stdout, host, modelProvider) != nil {
		fmt.Fprintln(os.Stderr, "thete: stdio failure")
		os.Exit(1)
	}
}
