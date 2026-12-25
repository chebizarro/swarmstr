package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
	"github.com/openai/openai-go/v3/shared"

	"metiq/internal/store/state"
)

// ─── OpenAI ChatProvider ─────────────────────────────────────────────────────
//
// OpenAIChatProviderChat implements ChatProvider for OpenAI and compatible APIs
// using the official openai-go SDK. It handles a single LLM call; the agentic
// tool loop is driven externally by RunAgenticLoop.

// OpenAIChatProviderChat makes a single OpenAI Chat Completions API call.
type OpenAIChatProviderChat struct {
	requireLegacyMaxTokens bool
	BaseURL                string
	APIKey                 string
	Model                  string
	Client                 *http.Client
	PromptCache            *PromptCacheProfile
	// ContextWindowTokens is passed as num_ctx to Ollama-compatible endpoints
	// to override the default 2048 context window. Zero means use provider default.
	ContextWindowTokens int
	// KeepAlive sets how long (in Go duration format, e.g. "30m") Ollama keeps
	// the model loaded in memory after the request. Empty means use server default.
	KeepAlive string
	// Store enables OpenAI's stored completions feature. When true, identical
	// requests may return cached responses. Opt-in because it has data retention
	// implications (stored completions are retained by OpenAI for 30 days).
	Store                bool
	ToolSchemaNormalizer ToolSchemaNormalizer
}

func (p *OpenAIChatProviderChat) NormalizeToolSchema(defs []ToolDefinition) []ToolDefinition {
	if p.ToolSchemaNormalizer != nil {
		return p.ToolSchemaNormalizer(defs)
	}
	return defs
}

func (p *OpenAIChatProviderChat) PromptCacheProfile() PromptCacheProfile {
	return promptCacheProfileOrDefault(p.PromptCache, PromptCacheProviderOpenAICompatible)
}

// Chat implements ChatProvider.
func (p *OpenAIChatProviderChat) Chat(ctx context.Context, messages []LLMMessage, tools []ToolDefinition, opts ChatOptions) (*LLMResponse, error) {
	messages = PrepareTranscriptMessages(messages, ResolveOpenAITranscriptPolicy(p.Model, p.BaseURL))
	model := strings.TrimSpace(p.Model)
	if model == "" {
		model = "gpt-4o"
	}
	baseURL := strings.TrimRight(strings.TrimSpace(p.BaseURL), "/")
	if baseURL == "" {
		baseURL = "https://api.openai.com/v1"
	} else {
		// Only normalize to /v1 for the real OpenAI host when the caller provided
		// a bare origin (e.g. https://api.openai.com). For custom/mock servers,
		// respect the exact base URL provided.
		if u, err := url.Parse(baseURL); err == nil {
			host := strings.ToLower(u.Host)
			if host == "api.openai.com" && (u.Path == "" || u.Path == "/") {
				baseURL = strings.TrimRight(baseURL, "/") + "/v1"
			}
		}
	}

	// Build SDK client options.
	clientOpts := []option.RequestOption{
		option.WithBaseURL(baseURL),
	}
	if p.APIKey != "" {
		clientOpts = append(clientOpts, option.WithAPIKey(p.APIKey))
	}
	if p.Client != nil {
		clientOpts = append(clientOpts, option.WithHTTPClient(p.Client))
	}

	client := openai.NewClient(clientOpts...)

	// Convert LLMMessages to SDK message params.
	sdkMsgs := openAISDKMessages(messages)

	// Build request params.
	params := openai.ChatCompletionNewParams{
		Model:    shared.ChatModel(model),
		Messages: sdkMsgs,
	}
	applyRequiredChatMaxTokens(&params, p.requireLegacyMaxTokens, opts.MaxTokens)
	if opts.setupProbe && !p.requireLegacyMaxTokens {
		if officialOpenAIBase(baseURL) {
			params.MaxCompletionTokens = openai.Int(int64(opts.MaxTokens))
		} else {
			params.MaxTokens = openai.Int(int64(opts.MaxTokens))
		}
	}
	if err := applyOpenAIChatReasoning(baseURL, &params, opts); err != nil {
		return nil, err
	}
	// Enable stored completions for OpenAI response caching when configured.
	if p.Store {
		params.Store = openai.Bool(true)
	}

	// Convert tool definitions.
	if len(tools) > 0 {
		params.Tools = translateToolsToOpenAISDK(p.NormalizeToolSchema(tools))
	}

	// Provider-specific extra body params. llama-server accepts cache_prompt
	// on OpenAI-compatible chat completions; vLLM prefix caching is layout-only
	// and intentionally sends no unsupported request field.
	var extraOpts []option.RequestOption
	if opts.setupProbe {
		extraOpts = append(extraOpts, option.WithMaxRetries(0))
	}
	extraOpts = append(extraOpts, openAIResponseFormatOptions(opts.ResponseFormat)...)
	if profile := p.PromptCacheProfile(); profile.Enabled && profile.SendLlamaCachePrompt {
		extraOpts = append(extraOpts, option.WithJSONSet("cache_prompt", true))
	}

	// Ollama-specific: inject num_ctx and keep_alive via extra body params.
	if isOllamaEndpoint(baseURL) {
		if p.ContextWindowTokens > 0 {
			extraOpts = append(extraOpts, option.WithJSONSet("options.num_ctx", p.ContextWindowTokens))
		}
		if p.KeepAlive != "" {
			extraOpts = append(extraOpts, option.WithJSONSet("keep_alive", p.KeepAlive))
		}
	}

	// Make the API call.
	completion, err := client.Chat.Completions.New(ctx, params, extraOpts...)
	if err != nil {
		return nil, fmt.Errorf("openai: %w", err)
	}

	return parseOpenAISDKResponse(completion), nil
}

// ChatStream implements StreamingChatProvider for the OpenAI-compatible
// ChatProvider. It mirrors OpenAIChatProvider.Stream but operates on the
// provider-agnostic message list the agentic loop maintains.
func (p *OpenAIChatProviderChat) ChatStream(ctx context.Context, messages []LLMMessage, tools []ToolDefinition, opts ChatOptions, onDelta func(text string)) (*LLMResponse, error) {
	messages = PrepareTranscriptMessages(messages, ResolveOpenAITranscriptPolicy(p.Model, p.BaseURL))
	model := strings.TrimSpace(p.Model)
	if model == "" {
		model = "gpt-4o"
	}
	baseURL := strings.TrimRight(strings.TrimSpace(p.BaseURL), "/")
	if baseURL == "" {
		baseURL = "https://api.openai.com/v1"
	} else if u, err := url.Parse(baseURL); err == nil {
		host := strings.ToLower(u.Host)
		if host == "api.openai.com" && (u.Path == "" || u.Path == "/") {
			baseURL = strings.TrimRight(baseURL, "/") + "/v1"
		}
	}

	clientOpts := []option.RequestOption{option.WithBaseURL(baseURL)}
	if p.APIKey != "" {
		clientOpts = append(clientOpts, option.WithAPIKey(p.APIKey))
	}
	if p.Client != nil {
		clientOpts = append(clientOpts, option.WithHTTPClient(p.Client))
	}
	client := openai.NewClient(clientOpts...)

	params := openai.ChatCompletionNewParams{
		Model:         shared.ChatModel(model),
		Messages:      openAISDKMessages(messages),
		StreamOptions: openai.ChatCompletionStreamOptionsParam{IncludeUsage: openai.Bool(true)},
	}
	applyRequiredChatMaxTokens(&params, p.requireLegacyMaxTokens, opts.MaxTokens)
	if err := applyOpenAIChatReasoning(baseURL, &params, opts); err != nil {
		return nil, err
	}
	if p.Store {
		params.Store = openai.Bool(true)
	}
	if len(tools) > 0 {
		params.Tools = translateToolsToOpenAISDK(p.NormalizeToolSchema(tools))
	}

	var extraOpts []option.RequestOption
	extraOpts = append(extraOpts, openAIResponseFormatOptions(opts.ResponseFormat)...)
	if profile := p.PromptCacheProfile(); profile.Enabled && profile.SendLlamaCachePrompt {
		extraOpts = append(extraOpts, option.WithJSONSet("cache_prompt", true))
	}
	if isOllamaEndpoint(baseURL) {
		if p.ContextWindowTokens > 0 {
			extraOpts = append(extraOpts, option.WithJSONSet("options.num_ctx", p.ContextWindowTokens))
		}
		if p.KeepAlive != "" {
			extraOpts = append(extraOpts, option.WithJSONSet("keep_alive", p.KeepAlive))
		}
	}

	stream := client.Chat.Completions.NewStreaming(ctx, params, extraOpts...)
	defer stream.Close()

	type toolCallAcc struct {
		ID        string
		Name      string
		Arguments strings.Builder
	}
	toolAcc := map[int]*toolCallAcc{}
	maxToolIndex := -1
	var textBuf strings.Builder
	var usage ProviderUsage
	var accounting *state.UsageAttempt
	var actualModel string
	finishReason := ""

	for stream.Next() {
		chunk := stream.Current()
		if chunk.Model != "" {
			actualModel = chunk.Model
		}
		if chunk.JSON.Usage.Valid() {
			usage = ProviderUsage{
				InputTokens:     chunk.Usage.PromptTokens,
				OutputTokens:    chunk.Usage.CompletionTokens,
				CacheReadTokens: chunk.Usage.PromptTokensDetails.CachedTokens,
			}
			usage = normalizeOpenAICompatibleUsage(chunk.Usage.RawJSON(), usage)
			accounting = openAIUsageAccounting(actualModel, usage, chunk.Usage)
		}
		if len(chunk.Choices) == 0 {
			continue
		}
		choice := chunk.Choices[0]
		if choice.FinishReason != "" {
			finishReason = choice.FinishReason
		}
		delta := choice.Delta
		if opts.onThinking != nil {
			if thinking := openAICompatibleThinkingDelta(delta.RawJSON()); thinking != "" {
				opts.onThinking(thinking)
			}
		}
		if delta.Content != "" {
			textBuf.WriteString(delta.Content)
			if onDelta != nil {
				onDelta(delta.Content)
			}
		}
		for _, tc := range delta.ToolCalls {
			idx := int(tc.Index)
			if idx > maxToolIndex {
				maxToolIndex = idx
			}
			acc, ok := toolAcc[idx]
			if !ok {
				acc = &toolCallAcc{}
				toolAcc[idx] = acc
			}
			if tc.ID != "" {
				acc.ID = tc.ID
			}
			if tc.Function.Name != "" {
				acc.Name = tc.Function.Name
			}
			if tc.Function.Arguments != "" {
				acc.Arguments.WriteString(tc.Function.Arguments)
			}
		}
	}
	if err := stream.Err(); err != nil {
		return &LLMResponse{Usage: usage, Accounting: accounting}, fmt.Errorf("openai stream: %w", err)
	}

	var toolCalls []ToolCall
	for idx := 0; idx <= maxToolIndex; idx++ {
		acc, ok := toolAcc[idx]
		if !ok {
			continue
		}
		var args map[string]any
		if argStr := acc.Arguments.String(); argStr != "" {
			_ = json.Unmarshal([]byte(argStr), &args)
		}
		toolCalls = append(toolCalls, ToolCall{ID: acc.ID, Name: acc.Name, Args: args})
	}

	return &LLMResponse{
		Content:          textBuf.String(),
		ToolCalls:        toolCalls,
		Usage:            usage,
		Accounting:       accounting,
		NeedsToolResults: finishReason == "tool_calls" || len(toolCalls) > 0,
	}, nil
}

var _ StreamingChatProvider = (*OpenAIChatProviderChat)(nil)

// A few compatible APIs require the legacy max_tokens field even though it is
// optional on other routes. Keep that wire requirement out of generic requests.
func applyRequiredChatMaxTokens(params *openai.ChatCompletionNewParams, required bool, limit int) {
	if required {
		if limit <= 0 {
			limit = 4096
		}
		params.MaxTokens = openai.Int(int64(limit))
	}
}

func applyOpenAIChatReasoning(baseURL string, params *openai.ChatCompletionNewParams, opts ChatOptions) error {
	api := ""
	if officialOpenAIBase(baseURL) {
		api = "openai-chat"
	}
	r, err := resolveReasoning(api, string(params.Model), opts)
	if r.effort != "" {
		params.ReasoningEffort = shared.ReasoningEffort(r.effort)
	}
	return err
}

func officialOpenAIBase(baseURL string) bool {
	switch strings.TrimRight(strings.TrimSpace(baseURL), "/") {
	case "", "https://api.openai.com", "https://api.openai.com/v1":
		return true
	}
	return false
}

func openAIResponseFormatOptions(format *ResponseFormatConfig) []option.RequestOption {
	if format == nil || format.Type == "" || format.Type == ResponseFormatText {
		return nil
	}
	switch format.Type {
	case ResponseFormatJSONObject:
		return []option.RequestOption{option.WithJSONSet("response_format.type", "json_object")}
	case ResponseFormatJSONSchema:
		name := strings.TrimSpace(format.Name)
		if name == "" {
			name = "structured_output"
		}
		return []option.RequestOption{
			option.WithJSONSet("response_format.type", "json_schema"),
			option.WithJSONSet("response_format.json_schema.name", name),
			option.WithJSONSet("response_format.json_schema.schema", cloneJSONMap(format.Schema)),
			option.WithJSONSet("response_format.json_schema.strict", format.Strict),
		}
	default:
		return nil
	}
}

// buildOpenAISDKUserContent converts a user LLMMessage to the SDK format.
// When images are present, it uses multi-modal content parts.
func buildOpenAISDKUserContent(msg LLMMessage) openai.ChatCompletionMessageParamUnion {
	if len(msg.Images) == 0 {
		return openai.UserMessage(msg.Content)
	}

	// Multi-modal: image parts + text part.
	parts := make([]openai.ChatCompletionContentPartUnionParam, 0, len(msg.Images)+1)
	for _, img := range msg.Images {
		var imageURL string
		if img.Base64 != "" {
			mt := img.MimeType
			if mt == "" {
				mt = "image/jpeg"
			}
			imageURL = "data:" + mt + ";base64," + img.Base64
		} else if img.URL != "" {
			imageURL = img.URL
		}
		if imageURL != "" {
			parts = append(parts, openai.ChatCompletionContentPartUnionParam{
				OfImageURL: &openai.ChatCompletionContentPartImageParam{
					ImageURL: openai.ChatCompletionContentPartImageImageURLParam{
						URL: imageURL,
					},
				},
			})
		}
	}
	parts = append(parts, openai.ChatCompletionContentPartUnionParam{
		OfText: &openai.ChatCompletionContentPartTextParam{
			Text: msg.Content,
		},
	})

	return openai.UserMessage(parts)
}

// translateToolsToOpenAISDK converts ToolDefinition to the SDK's tool params.
func translateToolsToOpenAISDK(defs []ToolDefinition) []openai.ChatCompletionToolUnionParam {
	out := make([]openai.ChatCompletionToolUnionParam, 0, len(defs))
	for _, d := range defs {
		params := toolInputSchemaMap(d)

		// Convert params map to shared.FunctionParameters via JSON round-trip.
		paramsJSON, _ := json.Marshal(params)
		var funcParams shared.FunctionParameters
		_ = json.Unmarshal(paramsJSON, &funcParams)

		out = append(out, openai.ChatCompletionFunctionTool(shared.FunctionDefinitionParam{
			Name:        d.Name,
			Description: openai.String(d.Description),
			Parameters:  funcParams,
		}))
	}
	return out
}

// isOllamaEndpoint returns true if the base URL points to an Ollama server.
// Ollama typically runs on localhost:11434, but can be overridden via
// OLLAMA_BASE_URL. We detect it by checking for common Ollama host patterns.
func isOllamaEndpoint(baseURL string) bool {
	u, err := url.Parse(baseURL)
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Host)
	// Default Ollama port.
	if strings.HasSuffix(host, ":11434") {
		return true
	}
	// Also check the hostname-only form (e.g. "ollama" in Docker).
	hostname := strings.ToLower(u.Hostname())
	return hostname == "ollama" || strings.HasPrefix(hostname, "ollama.")
}

// openAISDKMessages converts provider-agnostic LLMMessages to the OpenAI SDK
// message union used by both the Chat and ChatStream paths.
func openAISDKMessages(messages []LLMMessage) []openai.ChatCompletionMessageParamUnion {
	sdkMsgs := make([]openai.ChatCompletionMessageParamUnion, 0, len(messages))
	for _, m := range messages {
		switch m.Role {
		case "system":
			sdkMsgs = append(sdkMsgs, openai.SystemMessage(m.Content))

		case "user":
			sdkMsgs = append(sdkMsgs, buildOpenAISDKUserContent(m))

		case "assistant":
			if len(m.ToolCalls) > 0 {
				tcs := make([]openai.ChatCompletionMessageToolCallUnionParam, 0, len(m.ToolCalls))
				for _, tc := range m.ToolCalls {
					argsJSON, _ := json.Marshal(tc.Args)
					tcs = append(tcs, openai.ChatCompletionMessageToolCallUnionParam{
						OfFunction: &openai.ChatCompletionMessageFunctionToolCallParam{
							ID: tc.ID,
							Function: openai.ChatCompletionMessageFunctionToolCallFunctionParam{
								Name:      tc.Name,
								Arguments: string(argsJSON),
							},
						},
					})
				}
				sdkMsgs = append(sdkMsgs, openai.ChatCompletionMessageParamUnion{
					OfAssistant: &openai.ChatCompletionAssistantMessageParam{
						Content: openai.ChatCompletionAssistantMessageParamContentUnion{
							OfString: openai.String(m.Content),
						},
						ToolCalls: tcs,
					},
				})
			} else {
				sdkMsgs = append(sdkMsgs, openai.AssistantMessage(m.Content))
			}

		case "tool":
			sdkMsgs = append(sdkMsgs, openai.ToolMessage(m.Content, m.ToolCallID))
		}
	}
	return sdkMsgs
}

func openAIUsageAccounting(model string, usage ProviderUsage, raw openai.CompletionUsage) *state.UsageAttempt {
	input := usage.InputTokens
	// OpenAI prompt_tokens already includes cached prompt tokens.
	if raw.JSON.PromptTokens.Valid() && raw.PromptTokensDetails.JSON.CachedTokens.Valid() && raw.PromptTokensDetails.CachedTokens <= input {
		input -= raw.PromptTokensDetails.CachedTokens
	}
	return &state.UsageAttempt{
		Model:               model,
		InputTokens:         reportedCount(input, raw.JSON.PromptTokens.Valid() || usage.InputTokens > 0),
		OutputTokens:        reportedCount(usage.OutputTokens, raw.JSON.CompletionTokens.Valid() || usage.OutputTokens > 0),
		CacheReadTokens:     reportedCount(usage.CacheReadTokens, raw.PromptTokensDetails.JSON.CachedTokens.Valid() || usage.CacheReadTokens > 0),
		CacheCreationTokens: knownPositive(usage.CacheCreationTokens),
	}
}

// parseOpenAISDKResponse converts an SDK ChatCompletion to LLMResponse.
func parseOpenAISDKResponse(resp *openai.ChatCompletion) *LLMResponse {
	usage := normalizeOpenAICompatibleUsage(resp.Usage.RawJSON(), ProviderUsage{
		InputTokens: resp.Usage.PromptTokens, OutputTokens: resp.Usage.CompletionTokens, CacheReadTokens: resp.Usage.PromptTokensDetails.CachedTokens,
	})
	accounting := openAIUsageAccounting(resp.Model, usage, resp.Usage)
	if len(resp.Choices) == 0 {
		return &LLMResponse{Usage: usage, Accounting: accounting}
	}

	choice := resp.Choices[0]
	var toolCalls []ToolCall
	for _, tc := range choice.Message.ToolCalls {
		if tc.Type != "function" {
			continue
		}
		var args map[string]any
		if tc.Function.Arguments != "" {
			_ = json.Unmarshal([]byte(tc.Function.Arguments), &args)
		}
		toolCalls = append(toolCalls, ToolCall{
			ID:   tc.ID,
			Name: tc.Function.Name,
			Args: args,
		})
	}

	return &LLMResponse{
		Content:          strings.TrimSpace(choice.Message.Content),
		ToolCalls:        toolCalls,
		Usage:            usage,
		Accounting:       accounting,
		NeedsToolResults: choice.FinishReason == "tool_calls",
	}
}
