package mcp

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"metiq/internal/agent"
)

type testCallbackUI struct {
	elicit  func(context.Context, CallbackIdentity, *sdk.ElicitParams) (*sdk.ElicitResult, error)
	approve bool
	release bool
}

func (ui testCallbackUI) Elicit(ctx context.Context, id CallbackIdentity, p *sdk.ElicitParams) (*sdk.ElicitResult, error) {
	return ui.elicit(ctx, id, p)
}
func (ui testCallbackUI) ConfirmSampling(context.Context, CallbackIdentity, string, []agent.LLMMessage, int) (bool, error) {
	return ui.approve, nil
}
func (ui testCallbackUI) ConfirmSamplingResult(context.Context, CallbackIdentity, string) (bool, error) {
	return ui.release, nil
}

type testSampler func(context.Context, []agent.LLMMessage, []agent.ToolDefinition, agent.ChatOptions) (*agent.LLMResponse, error)

func (s testSampler) Chat(ctx context.Context, m []agent.LLMMessage, tools []agent.ToolDefinition, o agent.ChatOptions) (*agent.LLMResponse, error) {
	return s(ctx, m, tools, o)
}

func TestMCPElicitationCancel(t *testing.T) {
	clientWire, serverWire := net.Pipe()
	defer clientWire.Close()
	defer serverWire.Close()
	deadline, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ctx, finish := context.WithCancel(deadline)
	defer finish()
	server := sdk.NewServer(&sdk.Implementation{Name: "eliciting", Version: "1"}, nil)
	sdk.AddTool(server, &sdk.Tool{Name: "ask"}, func(ctx context.Context, req *sdk.CallToolRequest, _ struct{}) (*sdk.CallToolResult, any, error) {
		_, err := req.Session.Elicit(ctx, &sdk.ElicitParams{Message: "continue?", Mode: "url", URL: "https://example.org/confirm", ElicitationID: "test"})
		return nil, nil, err
	})
	ss, err := server.Connect(deadline, &sdk.IOTransport{Reader: serverWire, Writer: serverWire}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { serverWire.Close(); _ = ss.Close() }()
	started := make(chan struct{})
	exited := make(chan struct{})
	ui := testCallbackUI{elicit: func(ctx context.Context, _ CallbackIdentity, _ *sdk.ElicitParams) (*sdk.ElicitResult, error) {
		close(started)
		<-ctx.Done()
		close(exited)
		return nil, ctx.Err()
	}}
	lease := callbackLease{ctx: ctx, opts: CallbackOptions{Identity: CallbackIdentity{Tool: "ask"}, UI: ui}}
	client := sdk.NewClient(&sdk.Implementation{Name: "attended", Version: "1"}, lease.clientOptions())
	cs, err := client.Connect(ctx, &sdk.IOTransport{Reader: clientWire, Writer: clientWire}, nil)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := lease.call(cs, nil, finish); done <- err }()
	select {
	case <-started:
	case <-deadline.Done():
		t.Fatal("elicitation not delivered")
	}
	_ = serverWire.Close()
	select {
	case <-exited:
	case <-deadline.Done():
		t.Fatal("disconnect did not cancel the callback")
	}
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("disconnected call succeeded")
		}
	case <-deadline.Done():
		t.Fatal("call did not close")
	}
}

func TestMCPAttendedCallbackModesAndSampling(t *testing.T) {
	s := sdk.NewServer(&sdk.Implementation{Name: "callbacks", Version: "1"}, nil)
	sdk.AddTool(s, &sdk.Tool{Name: "ask"}, func(ctx context.Context, req *sdk.CallToolRequest, _ struct{}) (*sdk.CallToolResult, any, error) {
		form, err := req.Session.Elicit(ctx, &sdk.ElicitParams{Message: "label?", RequestedSchema: map[string]any{"type": "object", "properties": map[string]any{"label": map[string]any{"type": "string"}}, "required": []string{"label"}}})
		if err != nil || form.Action != "accept" || form.Content["label"] != "demo" {
			return nil, nil, fmt.Errorf("unexpected form: %v %w", form, err)
		}
		url, err := req.Session.Elicit(ctx, &sdk.ElicitParams{Mode: "url", URL: "https://example.org/action", Message: "open?", ElicitationID: "test"})
		if err != nil || url.Action != "decline" || url.Content != nil {
			return nil, nil, fmt.Errorf("unexpected URL answer: %v %w", url, err)
		}
		sample, err := req.Session.CreateMessage(ctx, &sdk.CreateMessageParams{MaxTokens: 9999, Messages: []*sdk.SamplingMessage{{Role: "user", Content: &sdk.TextContent{Text: "prompt"}}}})
		if err != nil || sample.Content.(*sdk.TextContent).Text != "sampled" {
			return nil, nil, fmt.Errorf("unexpected sampling result: %v %w", sample, err)
		}
		return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: "done"}}}, nil, nil
	})
	httpServer := httptest.NewServer(sdk.NewSSEHandler(func(*http.Request) *sdk.Server { return s }, nil))
	defer httpServer.Close()
	opts := CallbackOptions{Identity: CallbackIdentity{Principal: "test-local", Workspace: t.TempDir(), Server: httpServer.URL, Tool: "ask"}, Model: "host-model", MaxTokens: 32}
	opts.UI = testCallbackUI{approve: true, release: true, elicit: func(_ context.Context, id CallbackIdentity, p *sdk.ElicitParams) (*sdk.ElicitResult, error) {
		if id.Principal != opts.Identity.Principal || id.Tool != "ask" || id.Workspace == "" {
			return nil, fmt.Errorf("missing callback scope")
		}
		if p.Mode == "url" {
			return &sdk.ElicitResult{Action: "decline"}, nil
		}
		return &sdk.ElicitResult{Action: "accept", Content: map[string]any{"label": "demo"}}, nil
	}}
	opts.Sampler = testSampler(func(_ context.Context, m []agent.LLMMessage, tools []agent.ToolDefinition, o agent.ChatOptions) (*agent.LLMResponse, error) {
		if len(m) != 1 || m[0].Content != "prompt" || len(tools) != 0 || o.MaxTokens != 32 {
			return nil, fmt.Errorf("sampling exceeded scope")
		}
		return &agent.LLMResponse{Content: "sampled"}, nil
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	result, err := CallAttended(ctx, ServerConfig{Type: "sse-legacy", URL: httpServer.URL}, nil, opts)
	if err != nil || result.IsError {
		t.Fatalf("attended call failed: %+v %v", result, err)
	}
}
