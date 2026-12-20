package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

type OpenAIResponsesProvider struct {
	BaseURL, APIKey, Model string
	Client                 *http.Client
	Transport              ResponsesTransportPolicy
	transportState         responsesTransportState
}

type responsesRequest struct {
	Model              string           `json:"model"`
	Input              []map[string]any `json:"input"`
	Tools              []map[string]any `json:"tools,omitempty"`
	MaxOutputTokens    int              `json:"max_output_tokens,omitempty"`
	Reasoning          map[string]any   `json:"reasoning,omitempty"`
	Stream             bool             `json:"stream,omitempty"`
	Store              bool             `json:"store"`
	Include            []string         `json:"include,omitempty"`
	privateReplay      bool
	PreviousResponseID string `json:"previous_response_id,omitempty"`
}

type responsesHTTPConfig struct {
	Endpoint    string
	Client      *http.Client
	ErrorPrefix string
	ApplyAuth   func(*http.Request)
}

func executeResponsesRequest(ctx context.Context, body responsesRequest, cfg responsesHTTPConfig) (*http.Response, error) {
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("%s request encode: %w", cfg.ErrorPrefix, err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.Endpoint, bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if body.Stream {
		req.Header.Set("Accept", "text/event-stream")
	}
	if cfg.ApplyAuth != nil {
		cfg.ApplyAuth(req)
	}
	client := cfg.Client
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 300 {
		return resp, nil
	}
	defer resp.Body.Close()
	errBody, readErr := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if readErr != nil {
		return nil, fmt.Errorf("%s: %s (read error: %v)", cfg.ErrorPrefix, resp.Status, readErr)
	}
	return nil, fmt.Errorf("%s: %s: %s", cfg.ErrorPrefix, resp.Status, strings.TrimSpace(string(errBody)))
}

func (p *OpenAIResponsesProvider) endpoint() string {
	base := strings.TrimRight(strings.TrimSpace(p.BaseURL), "/")
	if base == "" {
		base = "https://api.openai.com/v1"
	}
	return base + "/responses"
}

func (p *OpenAIResponsesProvider) requestConfig() responsesHTTPConfig {
	return responsesHTTPConfig{
		Endpoint: p.endpoint(), Client: p.Client, ErrorPrefix: "openai responses",
		ApplyAuth: func(req *http.Request) {
			if p.APIKey != "" {
				req.Header.Set("Authorization", "Bearer "+p.APIKey)
			}
		},
	}
}

func (p *OpenAIResponsesProvider) Generate(ctx context.Context, turn Turn) (ProviderResult, error) {
	if len(turn.Tools) != 0 && turn.Executor != nil {
		return generateWithAgenticLoop(ctx, p, turn, "", "openai responses")
	}
	request := preflightTurnRequest(turn, buildLLMMessagesFromTurn(turn, ""), turn.Tools)
	r, err := p.Chat(ctx, request.Messages, request.Tools, chatOptionsFromTurn(turn, disabledPromptCacheProfile()))
	if err == nil && r != nil {
		turn.contextCalibration.observe(comparableInputEstimate(request.Messages, request.Tools), r.Usage.InputTokens, r.Usage.OutputTokens)
	}
	if r == nil {
		return ProviderResult{}, err
	}
	return llmResponseToProviderResult(r), err
}

func (p *OpenAIResponsesProvider) Chat(ctx context.Context, messages []LLMMessage, tools []ToolDefinition, opts ChatOptions) (*LLMResponse, error) {
	request, err := p.buildRequestWithReplay(ctx, messages, tools, opts)
	if err != nil {
		return nil, err
	}
	resp, err := executeResponsesRequest(ctx, request, p.requestConfig())
	if err != nil {
		return nil, responsesReplayError(ctx, request, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, fmt.Errorf("openai responses read: %w", err)
	}
	result, err := parseResponsesAPI(body)
	if err != nil {
		return nil, responsesReplayError(ctx, request, err)
	}
	if toolRound(ctx) != nil && result.NeedsToolResults {
		var wire struct {
			Output []json.RawMessage `json:"output"`
		}
		if err := json.Unmarshal(body, &wire); err != nil {
			return nil, errOpaqueContinuation
		}
		if blocks := responsesOpaqueBlocks(wire.Output); len(blocks) != 0 {
			result.continuation = &opaqueContinuation{p, blocks}
		}
	}
	return result, nil
}

func (p *OpenAIResponsesProvider) Stream(ctx context.Context, turn Turn, onChunk func(string)) (ProviderResult, error) {
	return streamEventsAsLegacy(ctx, turn, onChunk, p)
}

func (p *OpenAIResponsesProvider) StreamEvents(ctx context.Context, turn Turn, emit ProviderStreamEventSink) (ProviderResult, error) {
	return runProviderEventStream(emit, func(emit ProviderStreamEventSink) (ProviderResult, error) {
		if len(turn.Tools) != 0 && turn.Executor != nil {
			return generateWithAgenticLoopStreaming(ctx, p, turn, "", "openai responses", func(text string) {
				if emit != nil {
					emit(ProviderStreamEvent{Type: ProviderStreamTextDelta, TextDelta: text})
				}
			})
		}
		preflight := preflightTurnRequest(turn, buildLLMMessagesFromTurn(turn, ""), turn.Tools)
		request, err := p.buildRequest(
			preflight.Messages,
			preflight.Tools,
			chatOptionsFromTurn(turn, disabledPromptCacheProfile()),
		)
		if err != nil {
			return ProviderResult{}, err
		}
		policy := p.Transport
		if strings.TrimSpace(string(policy)) == "" {
			policy = ResponsesTransportPolicy(strings.TrimSpace(getEnvFn("OPENAI_RESPONSES_TRANSPORT")))
		}
		result, err := streamResponsesRequest(ctx, turn, request, p.requestConfig(), policy, true, true, &p.transportState, emit, func(usage ProviderUsage) {
			turn.contextCalibration.observe(comparableInputEstimate(preflight.Messages, preflight.Tools), usage.InputTokens, usage.OutputTokens)
		})
		result.opaqueBlocks = nil
		return result, err
	})
}

func (p *OpenAIResponsesProvider) buildRequest(messages []LLMMessage, tools []ToolDefinition, opts ChatOptions) (responsesRequest, error) {
	model := strings.TrimSpace(p.Model)
	if model == "" {
		model = "gpt-4.1"
	}
	in := make([]map[string]any, 0, len(messages))
	for _, m := range messages {
		in = append(in, responsesVisibleInput(m)...)
	}
	r := responsesRequest{Model: model, Input: in}
	if len(tools) > 0 {
		r.Tools = toolsToResponses(tools)
	}
	if opts.MaxTokens > 0 {
		r.MaxOutputTokens = opts.MaxTokens
	}
	api := ""
	if officialOpenAIBase(p.BaseURL) {
		api = "openai-responses"
	}
	reasoning, err := resolveReasoning(api, model, opts)
	if err != nil {
		return responsesRequest{}, err
	}
	if reasoning.effort != "" {
		r.Reasoning = map[string]any{"effort": reasoning.effort}
	}
	return r, nil
}

func (p *OpenAIResponsesProvider) ChatStream(ctx context.Context, messages []LLMMessage, tools []ToolDefinition, opts ChatOptions, onDelta func(string)) (*LLMResponse, error) {
	request, err := p.buildRequestWithReplay(ctx, messages, tools, opts)
	if err != nil {
		return nil, err
	}
	policy := p.Transport
	if policy == "" {
		policy = ResponsesTransportPolicy(strings.TrimSpace(getEnvFn("OPENAI_RESPONSES_TRANSPORT")))
	}
	// Tool rounds use explicit input, not a stored response ID. Keep the
	// negotiated transports but don't share their state across turns.
	result, err := streamResponsesRequest(ctx, Turn{}, request, p.requestConfig(), policy, true, false, &responsesTransportState{}, func(e ProviderStreamEvent) {
		if onDelta != nil && e.Type == ProviderStreamTextDelta {
			onDelta(e.TextDelta)
		}
	})
	if err != nil {
		return nil, responsesReplayError(ctx, request, err)
	}
	response := providerResultToLLMResponse(result)
	if response.NeedsToolResults && len(result.opaqueBlocks) != 0 {
		response.continuation = &opaqueContinuation{p, result.opaqueBlocks}
	}
	return response, nil
}

func responsesReplayError(ctx context.Context, request responsesRequest, err error) error {
	if !request.privateReplay {
		return err
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return errOpaqueContinuation // provider errors can echo private input
}

func responsesVisibleInput(m LLMMessage) []map[string]any {
	if m.Role == "tool" {
		return []map[string]any{{"type": "function_call_output", "call_id": m.ToolCallID, "output": m.Content}}
	}
	var items []map[string]any
	if m.Content != "" || len(m.ToolCalls) == 0 {
		items = append(items, map[string]any{"role": m.Role, "content": m.Content})
	}
	for _, tc := range m.ToolCalls {
		args, _ := json.Marshal(tc.Args)
		items = append(items, map[string]any{"type": "function_call", "call_id": tc.ID, "name": tc.Name, "arguments": string(args)})
	}
	return items
}

func responsesOpaqueBlocks(output []json.RawMessage) []json.RawMessage {
	for _, raw := range output {
		var item struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(raw, &item) == nil && item.Type == "reasoning" {
			return output
		}
	}
	return nil
}

func (p *OpenAIResponsesProvider) buildRequestWithReplay(ctx context.Context, messages []LLMMessage, tools []ToolDefinition, opts ChatOptions) (responsesRequest, error) {
	request, err := p.buildRequest(messages, tools, opts)
	if err != nil {
		return request, err
	}
	replay, err := continuationBlocks(ctx, p, messages)
	if err != nil {
		return responsesRequest{}, err
	}
	if toolRound(ctx) != nil && officialOpenAIBase(p.BaseURL) {
		if _, ok := reasoningCatalog["openai-responses"][request.Model]; ok {
			request.Include = []string{"reasoning.encrypted_content"}
		}
	}
	if len(replay) == 0 {
		return request, nil
	}
	request.privateReplay = true
	request.Input = nil
	for i, msg := range messages {
		if len(replay[i]) == 0 {
			request.Input = append(request.Input, responsesVisibleInput(msg)...)
			continue
		}
		var calls []string
		for _, raw := range replay[i] {
			var item map[string]any
			if json.Unmarshal(raw, &item) != nil {
				return responsesRequest{}, errOpaqueContinuation
			}
			switch item["type"] {
			case "reasoning":
				encrypted, _ := item["encrypted_content"].(string)
				if encrypted == "" {
					return responsesRequest{}, errOpaqueContinuation
				}
			case "function_call":
				id, _ := item["call_id"].(string)
				calls = append(calls, id)
			case "message":
			default:
				return responsesRequest{}, errOpaqueContinuation
			}
			request.Input = append(request.Input, item)
		}
		if len(calls) != len(msg.ToolCalls) {
			return responsesRequest{}, errOpaqueContinuation
		}
		for j, id := range calls {
			if id != msg.ToolCalls[j].ID {
				return responsesRequest{}, errOpaqueContinuation
			}
		}
	}
	return request, nil
}
