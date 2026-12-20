package agent

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

type continuationTransport func(*http.Request) (*http.Response, error)

func (f continuationTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestToolRoundOpaqueReplay(t *testing.T) {
	for _, name := range []string{"anthropic", "anthropic-stream", "responses", "responses-stream", "responses-rejected", "responses-summary"} {
		t.Run(name, func(t *testing.T) {
			const anthropicOutput = `[{"type":"thinking","thinking":"private-plan","signature":"private-signature"},{"type":"text","text":"checking"},{"type":"redacted_thinking","data":"private-redacted"},{"type":"tool_use","id":"call1","name":"lookup","input":{"q":"x"}}]`
			const responsesOutput = `[{"type":"reasoning","id":"rs1","encrypted_content":"private-encrypted","summary":[]},{"type":"message","role":"assistant","content":[{"type":"output_text","text":"checking","annotations":[]}]},{"type":"function_call","call_id":"call1","name":"lookup","arguments":"{\"q\":\"x\"}"}]`
			anthropicAPI := strings.HasPrefix(name, "anthropic")
			streaming := strings.HasSuffix(name, "-stream")
			rejected := strings.HasSuffix(name, "-rejected")
			summary := strings.HasSuffix(name, "-summary")
			secondOutput := strings.NewReplacer("rs1", "rs2", "call1", "call2", `\"x\"`, `\"y\"`).Replace(responsesOutput)
			requests, executed := 0, 0
			var chunks strings.Builder
			c := &http.Client{Transport: continuationTransport(func(req *http.Request) (*http.Response, error) {
				requests++
				b, err := io.ReadAll(req.Body)
				if err != nil {
					return nil, err
				}
				var wire map[string]any
				if err := json.Unmarshal(b, &wire); err != nil {
					t.Fatal(err)
				}
				status := 200
				contentType := "application/json"
				var response string
				if requests == 1 {
					if anthropicAPI {
						response = `{"id":"msg1","type":"message","role":"assistant","content":` + anthropicOutput + `,"model":"claude-sonnet-4-5","stop_reason":"tool_use","usage":{"input_tokens":10,"output_tokens":4}}`
					} else {
						response = `{"output":` + responsesOutput + `}`
						if !strings.Contains(string(b), `"reasoning.encrypted_content"`) || wire["store"] != false {
							t.Fatal("Responses did not request stateless encrypted reasoning")
						}
					}
				} else if requests == 2 {
					if executed != 1 {
						t.Fatalf("executed=%d before continuation", executed)
					}
					if anthropicAPI {
						messages := wire["messages"].([]any)
						assertReplayItems(t, messages[1].(map[string]any)["content"], anthropicOutput)
						if !strings.Contains(string(b), `"tool_use_id":"call1"`) {
							t.Fatal("missing tool result")
						}
						response = `{"id":"msg2","type":"message","role":"assistant","content":[{"type":"text","text":"done"}],"model":"claude-sonnet-4-5","stop_reason":"end_turn","usage":{"input_tokens":10,"output_tokens":1}}`
					} else {
						input := wire["input"].([]any)
						assertReplayItems(t, input[1:4], responsesOutput)
						if input[4].(map[string]any)["type"] != "function_call_output" || wire["previous_response_id"] != nil {
							t.Fatal("invalid stateless tool result")
						}
						response = `{"output_text":"done"}`
					}
					if summary {
						response = `{"output":` + secondOutput + `}`
					}
					if rejected {
						status = 400
						response = `{"error":"rejected private-encrypted"}`
					}
				} else if summary && requests == 3 {
					input := wire["input"].([]any)
					assertReplayItems(t, input[1:4], responsesOutput)
					assertReplayItems(t, input[5:8], secondOutput)
					if executed != 2 || input[8].(map[string]any)["call_id"] != "call2" || wire["tools"] != nil {
						t.Fatal("invalid forced summary tool continuation")
					}
					response = `{"output_text":"done"}`
				} else {
					t.Fatal("unexpected provider retry")
				}
				if streaming {
					contentType = "text/event-stream"
					if anthropicAPI {
						response = anthropicContinuationSSE(requests, anthropicOutput)
					} else {
						if requests == 1 {
							response = `{"type":"response.output_item.done","output_index":2,"item":{"type":"function_call","call_id":"call1","name":"lookup","arguments":"{\"q\":\"x\"}"}}` + "\n" + `{"type":"response.completed","response":{"output":` + responsesOutput + `}}`
						} else {
							response = `{"type":"response.output_text.delta","delta":"done"}` + "\n" + `{"type":"response.completed","response":{}}`
						}
						response = continuationSSE(response)
					}
				}
				return &http.Response{StatusCode: status, Status: http.StatusText(status), Header: http.Header{"Content-Type": {contentType}}, Body: io.NopCloser(strings.NewReader(response))}, nil
			})}
			var p ChatProvider
			if anthropicAPI {
				p = NewAnthropicChatProvider("test", WithHTTPClient(c), WithModel("claude-sonnet-4-5"))
			} else {
				p = &OpenAIResponsesProvider{Model: "gpt-5.2", Client: c, Transport: ResponsesTransportSSE}
			}
			cfg := AgenticLoopConfig{Provider: p, InitialMessages: []LLMMessage{{Role: "user", Content: "hi"}}, Tools: []ToolDefinition{{Name: "lookup"}}, Executor: toolExecutorFunc(func(context.Context, ToolCall) (string, error) { executed++; return "found", nil })}
			wantTools, wantRequests := 1, 2
			if summary {
				cfg.MaxIterations = 1
				cfg.ForceText = true
				wantTools, wantRequests = 2, 3
			}
			if streaming {
				cfg.OnTextDelta = func(s string) { chunks.WriteString(s) }
			}
			result, err := RunAgenticLoop(context.Background(), cfg)
			if rejected {
				if !errors.Is(err, errOpaqueContinuation) || strings.Contains(err.Error(), "private-") || executed != 1 || requests != 2 {
					t.Fatalf("rejection: executed=%d requests=%d error=%v", executed, requests, err)
				}
				return
			}
			if err != nil || result == nil || result.Content != "done" || executed != wantTools || requests != wantRequests {
				t.Fatalf("unexpected completion: executed=%d requests=%d error=%v", executed, requests, err)
			}
			public, _ := json.Marshal(result)
			if strings.Contains(string(public), "private-") || strings.Contains(chunks.String(), "private-") || result.continuation != nil {
				t.Fatal("private continuation escaped turn")
			}
		})
	}
}

func assertReplayItems(t *testing.T, got any, want string) {
	t.Helper()
	var expected any
	if err := json.Unmarshal([]byte(want), &expected); err != nil {
		t.Fatal(err)
	}
	wantJSON, _ := json.Marshal(expected)
	gotJSON, _ := json.Marshal(got)
	if string(wantJSON) != string(gotJSON) {
		t.Fatalf("replayed blocks differ: got %s want %s", gotJSON, wantJSON)
	}
}

func continuationSSE(events string) string {
	var out strings.Builder
	for _, line := range strings.Split(events, "\n") {
		out.WriteString("data: " + line + "\n\n")
	}
	return out.String()
}

func anthropicContinuationSSE(round int, blocks string) string {
	var events []string
	events = append(events, `{"type":"message_start","message":{"type":"message","id":"msg","role":"assistant","content":[],"usage":{"input_tokens":1,"output_tokens":0}}}`)
	if round == 1 {
		var raw []json.RawMessage
		_ = json.Unmarshal([]byte(blocks), &raw)
		events = append(events,
			`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"private-plan"}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"private-signature"}}`,
			`{"type":"content_block_stop","index":0}`,
			`{"type":"content_block_start","index":1,"content_block":`+string(raw[1])+`}`,
			`{"type":"content_block_stop","index":1}`,
			`{"type":"content_block_start","index":2,"content_block":`+string(raw[2])+`}`,
			`{"type":"content_block_stop","index":2}`,
			`{"type":"content_block_start","index":3,"content_block":{"type":"tool_use","id":"call1","name":"lookup","input":{}}}`,
			`{"type":"content_block_delta","index":3,"delta":{"type":"input_json_delta","partial_json":"{\"q\":\"x\"}"}}`,
			`{"type":"content_block_stop","index":3}`,
			`{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":4}}`)
	} else {
		events = append(events, `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"done"}}`,
			`{"type":"content_block_stop","index":0}`,
			`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}`)
	}
	events = append(events, `{"type":"message_stop"}`)
	var sse strings.Builder
	for _, data := range events {
		var event struct {
			Type string `json:"type"`
		}
		_ = json.Unmarshal([]byte(data), &event)
		sse.WriteString("event: " + event.Type + "\ndata: " + data + "\n\n")
	}
	return sse.String()
}

type continuationChatFunc func() (*LLMResponse, error)

func (f continuationChatFunc) Chat(context.Context, []LLMMessage, []ToolDefinition, ChatOptions) (*LLMResponse, error) {
	return f()
}

func TestFallbackDoesNotReplayExecutedTool(t *testing.T) {
	primaryCalls, fallbackCalls, executed := 0, 0, 0
	primary := continuationChatFunc(func() (*LLMResponse, error) {
		primaryCalls++
		if primaryCalls == 1 {
			return &LLMResponse{ToolCalls: []ToolCall{{ID: "call1", Name: "lookup"}}, NeedsToolResults: true}, nil
		}
		return nil, errors.New("503 service overloaded")
	})
	fallback := continuationChatFunc(func() (*LLMResponse, error) { fallbackCalls++; return &LLMResponse{Content: "unsafe fallback"}, nil })
	chain := NewFallbackChain([]FallbackCandidate{{Name: "primary", Provider: primary}, {Name: "fallback", Provider: fallback}}, NewCooldownTracker())
	_, err := RunAgenticLoop(context.Background(), AgenticLoopConfig{Provider: chain, Tools: []ToolDefinition{{Name: "lookup"}}, Executor: toolExecutorFunc(func(context.Context, ToolCall) (string, error) { executed++; return "ok", nil })})
	if err == nil || primaryCalls != 2 || fallbackCalls != 0 || executed != 1 {
		t.Fatalf("error=%v primary=%d fallback=%d tools=%d", err, primaryCalls, fallbackCalls, executed)
	}
}
