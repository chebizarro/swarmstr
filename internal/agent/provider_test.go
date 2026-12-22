package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func TestHTTPChatProvider_TruncatesContextAtRuneBoundary(t *testing.T) {
	prefix := strings.Repeat("a", 16*1024-1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req httpChatRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode request: %v", err)
		} else if req.Context != prefix {
			t.Errorf("context did not retain exactly the prefix before the partial rune (got %d bytes)", len(req.Context))
		}
		_, _ = fmt.Fprint(w, `{"text":"ok"}`)
	}))
	defer srv.Close()
	provider := &HTTPChatProvider{URL: srv.URL, Client: srv.Client()}
	if _, err := provider.Chat(context.Background(), []LLMMessage{{Role: "system", Content: prefix + "🙂"}}, nil, ChatOptions{}); err != nil {
		t.Fatal(err)
	}
}

func TestHTTPProvider_ToolCallReEntersInference(t *testing.T) {
	var mu sync.Mutex
	var bodies []httpChatRequest
	callCount := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req httpChatRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode request: %v", err)
		}
		mu.Lock()
		bodies = append(bodies, req)
		callCount++
		n := callCount
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			// First inference pass: request a tool call, no final text.
			_ = json.NewEncoder(w).Encode(httpResponse{
				ToolCalls: []ToolCall{{ID: "tc1", Name: "lookup", Args: map[string]any{"q": "weather"}}},
			})
			return
		}
		// Second inference pass: the request must carry the tool result so the
		// provider can reason over it. Return the final answer.
		_ = json.NewEncoder(w).Encode(httpResponse{Text: "It is sunny."})
	}))
	defer srv.Close()

	provider := &HTTPProvider{URL: srv.URL, Client: srv.Client()}
	executor := &mockToolExecutor{results: map[string]string{"lookup": "weather=sunny"}}

	res, err := provider.Generate(context.Background(), Turn{
		SessionID: "sess-1",
		UserText:  "what is the weather?",
		Tools:     []ToolDefinition{{Name: "lookup"}},
		Executor:  executor,
	})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if res.Text != "It is sunny." {
		t.Fatalf("final text = %q, want the summary produced by the second inference pass", res.Text)
	}

	mu.Lock()
	defer mu.Unlock()
	if callCount != 2 {
		t.Fatalf("expected exactly 2 provider inference calls (tool call then re-inference), got %d", callCount)
	}
	// The second request must carry the tool result content, proving the tool
	// output was fed back for a follow-up inference pass rather than summarised
	// locally without re-entering inference.
	second := bodies[1]
	foundToolResult := false
	for _, m := range second.Messages {
		if m.Role == "tool" && strings.Contains(m.Content, "weather=sunny") {
			foundToolResult = true
		}
	}
	if !foundToolResult {
		t.Fatalf("second request did not carry the tool result; messages=%#v", second.Messages)
	}
	// The second request must also re-advertise the tool definitions.
	if len(second.Tools) == 0 || second.Tools[0].Name != "lookup" {
		t.Fatalf("second request missing tool definitions: %#v", second.Tools)
	}
	if got := executor.execCount.Load(); got != 1 {
		t.Fatalf("tool exec count = %d, want 1", got)
	}
}

func TestHTTPProvider_NoToolsSingleCall(t *testing.T) {
	callCount := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callCount++
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(httpResponse{Text: "direct answer"})
	}))
	defer srv.Close()

	provider := &HTTPProvider{URL: srv.URL, Client: srv.Client()}
	res, err := provider.Generate(context.Background(), Turn{SessionID: "s", UserText: "hi"})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if res.Text != "direct answer" {
		t.Fatalf("text = %q, want direct answer", res.Text)
	}
	if callCount != 1 {
		t.Fatalf("expected 1 call for a no-tool turn, got %d", callCount)
	}
}

func TestOpenAIChatProvider_StreamReportsFinalUsage(t *testing.T) {
	var requestedUsage bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			StreamOptions struct {
				IncludeUsage bool `json:"include_usage"`
			} `json:"stream_options"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		requestedUsage = body.StreamOptions.IncludeUsage
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintln(w, `data: {"choices":[{"delta":{"content":"ok"}}]}`)
		_, _ = fmt.Fprintln(w)
		_, _ = fmt.Fprintln(w, `data: {"choices":[],"usage":{"prompt_tokens":7,"completion_tokens":3,"prompt_tokens_details":{"cached_tokens":2}}}`)
		_, _ = fmt.Fprintln(w)
		_, _ = fmt.Fprintln(w, "data: [DONE]")
	}))
	defer srv.Close()

	var usage TurnUsage
	p := &OpenAIChatProvider{BaseURL: srv.URL, Model: "gpt-4o", Client: srv.Client()}
	result, err := p.Stream(context.Background(), Turn{UserText: "hi", RuntimeEventSink: func(event RuntimeEvent) {
		if event.Type == RuntimeEventUsage {
			usage = event.Usage
		}
	}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !requestedUsage || result.Usage.InputTokens != 7 || result.Usage.OutputTokens != 3 || result.Usage.CacheReadTokens != 2 {
		t.Fatalf("requested=%v usage=%#v", requestedUsage, result.Usage)
	}
	if usage.InputTokens != 7 || usage.OutputTokens != 3 || usage.CacheReadTokens != 2 {
		t.Fatalf("runtime usage=%#v", usage)
	}
}

func TestOpenAIChatProvider_Stream_LargeSSEChunk(t *testing.T) {
	longText := strings.Repeat("x", 120*1024)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%q}}]}\n\n", longText)
		_, _ = fmt.Fprintln(w, "data: [DONE]")
	}))
	defer srv.Close()

	p := &OpenAIChatProvider{BaseURL: srv.URL, Model: "gpt-4o", Client: srv.Client()}
	res, err := p.Stream(context.Background(), Turn{UserText: "hi"}, nil)
	if err != nil {
		t.Fatalf("Stream returned error: %v", err)
	}
	if len(res.Text) != len(longText) {
		t.Fatalf("streamed text length=%d want=%d", len(res.Text), len(longText))
	}
}

func TestOpenAIChatProvider_StreamRejectsToolCallWithoutFunctionName(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintln(w, `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call-1","function":{"arguments":"{\"action\":\"inspect\"}"}}]}}]}`)
		_, _ = fmt.Fprintln(w)
		_, _ = fmt.Fprintln(w, "data: [DONE]")
	}))
	defer srv.Close()

	p := &OpenAIChatProvider{BaseURL: srv.URL, Model: "gpt-4o", Client: srv.Client()}
	result, err := p.Stream(context.Background(), Turn{UserText: "inspect the task"}, nil)
	if err == nil || !strings.Contains(err.Error(), "missing function name") {
		t.Fatalf("Stream error = %v, want missing function name", err)
	}
	if result.Text != "" || len(result.ToolCalls) != 0 {
		t.Fatalf("Stream returned partial malformed result: %#v", result)
	}
}
