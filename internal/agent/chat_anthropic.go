package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
	"github.com/anthropics/anthropic-sdk-go/packages/param"

	"metiq/internal/store/state"
)

// ─── Anthropic ChatProvider (using official SDK) ─────────────────────────────
//
// AnthropicChatProvider implements ChatProvider using the official anthropic-sdk-go.
// It handles a single LLM call; the agentic tool loop is driven externally
// by RunAgenticLoop.

// AnthropicChatProvider makes a single Anthropic Messages API call.
type AnthropicChatProvider struct {
	client      *anthropic.Client
	model       string                                // model name from config, e.g. "claude-haiku-4-5"
	tokenSource func(context.Context) (string, error) // for OAuth; nil for API key auth
	httpClient  *http.Client                          // optional custom HTTP client (for testing)
	baseURL     string                                // optional custom base URL (for testing)
	promptCache *PromptCacheProfile
}

func (p *AnthropicChatProvider) PromptCacheProfile() PromptCacheProfile {
	return promptCacheProfileOrDefault(p.promptCache, PromptCacheProviderAnthropic)
}

// NewAnthropicChatProvider creates a ChatProvider for Anthropic using an API key.
func NewAnthropicChatProvider(apiKey string, opts ...AnthropicChatOption) *AnthropicChatProvider {
	p := &AnthropicChatProvider{}
	for _, o := range opts {
		o(p)
	}

	clientOpts := []option.RequestOption{option.WithAPIKey(apiKey)}
	if p.httpClient != nil {
		clientOpts = append(clientOpts, option.WithHTTPClient(p.httpClient))
	}
	if p.baseURL != "" {
		clientOpts = append(clientOpts, option.WithBaseURL(p.baseURL))
	}
	client := anthropic.NewClient(clientOpts...)
	p.client = &client
	return p
}

// modelOrDefault returns the configured model, falling back to claude-haiku-4-5.
func (p *AnthropicChatProvider) modelOrDefault() string {
	if p.model != "" {
		return p.model
	}
	return "claude-haiku-4-5"
}

// AnthropicChatOption configures an AnthropicChatProvider.
type AnthropicChatOption func(*AnthropicChatProvider)

// WithHTTPClient sets a custom HTTP client (useful for testing).
func WithHTTPClient(c *http.Client) AnthropicChatOption {
	return func(p *AnthropicChatProvider) { p.httpClient = c }
}

// WithBaseURL sets a custom base URL (useful for testing).
func WithBaseURL(url string) AnthropicChatOption {
	return func(p *AnthropicChatProvider) { p.baseURL = url }
}

// WithModel sets the model for this provider.
func WithModel(model string) AnthropicChatOption {
	return func(p *AnthropicChatProvider) { p.model = model }
}

// WithAnthropicPromptCacheProfile sets the resolved prompt-cache policy.
func WithAnthropicPromptCacheProfile(profile PromptCacheProfile) AnthropicChatOption {
	return func(p *AnthropicChatProvider) { p.promptCache = promptCacheProfilePtr(profile) }
}

// NewAnthropicChatProviderOAuth creates a ChatProvider for Anthropic using OAuth.
// tokenSource is called before each request to get a fresh access token.
func NewAnthropicChatProviderOAuth(initialToken string, tokenSource func() (string, error), opts ...AnthropicChatOption) *AnthropicChatProvider {
	var source func(context.Context) (string, error)
	if tokenSource != nil {
		source = func(context.Context) (string, error) { return tokenSource() }
	}
	return newScopedAnthropicOAuth(initialToken, source, opts...)
}

func newScopedAnthropicOAuth(initialToken string, tokenSource func(context.Context) (string, error), opts ...AnthropicChatOption) *AnthropicChatProvider {
	p := &AnthropicChatProvider{tokenSource: tokenSource}
	for _, o := range opts {
		o(p)
	}

	clientOpts := []option.RequestOption{option.WithAPIKey(initialToken)}
	if p.httpClient != nil {
		clientOpts = append(clientOpts, option.WithHTTPClient(p.httpClient))
	}
	if p.baseURL != "" {
		clientOpts = append(clientOpts, option.WithBaseURL(p.baseURL))
	}
	client := anthropic.NewClient(clientOpts...)
	p.client = &client
	return p
}

const anthropicStructuredOutputToolName = "structured_output"

// Chat implements ChatProvider. It converts LLMMessage to the Anthropic format,
// makes a single API call, and converts the response back.
func (p *AnthropicChatProvider) Chat(ctx context.Context, messages []LLMMessage, tools []ToolDefinition, opts ChatOptions) (*LLMResponse, error) {
	messages = PrepareTranscriptMessages(messages, ResolveAnthropicTranscriptPolicy(p.modelOrDefault()))
	replay, err := continuationBlocks(ctx, p, messages)
	if err != nil {
		return nil, err
	}
	var system []anthropic.TextBlockParam
	var anthropicMessages []anthropic.MessageParam

	for i, msg := range messages {
		switch msg.Role {
		case "system":
			if len(msg.SystemParts) > 0 && opts.CacheSystem {
				for _, part := range msg.SystemParts {
					block := anthropic.TextBlockParam{Text: part.Text}
					if part.CacheControl != nil && part.CacheControl.Type == "ephemeral" {
						block.CacheControl = anthropic.NewCacheControlEphemeralParam()
					}
					system = append(system, block)
				}
			} else if msg.Content != "" {
				block := anthropic.TextBlockParam{Text: msg.Content}
				if opts.CacheSystem {
					block.CacheControl = anthropic.NewCacheControlEphemeralParam()
				}
				system = append(system, block)
			}

		case "user":
			content := buildAnthropicSDKUserContent(msg)
			anthropicMessages = append(anthropicMessages, anthropic.NewUserMessage(content...))

		case "assistant":
			blocks := buildAnthropicSDKAssistantContent(msg)
			if blocksRaw := replay[i]; len(blocksRaw) != 0 {
				blocks = anthropicReplayBlocks(blocksRaw)
			}
			anthropicMessages = append(anthropicMessages, anthropic.NewAssistantMessage(blocks...))

		case "tool":
			anthropicMessages = append(anthropicMessages,
				anthropic.NewUserMessage(
					anthropic.NewToolResultBlock(msg.ToolCallID, msg.Content, false),
				),
			)
		}
	}

	// Build request params.
	maxTokens := int64(opts.MaxTokens)
	if maxTokens <= 0 {
		maxTokens = 4096
	}

	params := anthropic.MessageNewParams{
		Model:     anthropic.Model(p.modelOrDefault()),
		Messages:  anthropicMessages,
		MaxTokens: maxTokens,
	}

	if len(system) > 0 {
		params.System = system
	}

	// Tools
	if opts.ResponseFormat != nil && opts.ResponseFormat.Type != "" && opts.ResponseFormat.Type != ResponseFormatText && len(tools) == 0 {
		params.Tools = translateToolsToSDK([]ToolDefinition{anthropicStructuredOutputTool(opts.ResponseFormat)}, opts.CacheTools)
		params.ToolChoice = anthropic.ToolChoiceUnionParam{OfTool: &anthropic.ToolChoiceToolParam{Name: anthropicStructuredOutputToolName}}
	} else if len(tools) > 0 {
		// Do not force the synthetic structured-output tool while real tools are
		// available; the agentic loop must be able to execute those tools first.
		params.Tools = translateToolsToSDK(tools, opts.CacheTools)
	}

	if err := applyAnthropicReasoning(&params, &opts); err != nil {
		return nil, err
	}

	// Build request options.
	reqOpts, err := p.requestOptions(ctx, opts)
	if err != nil {
		return nil, err
	}

	if opts.setupProbe {
		reqOpts = append(reqOpts, option.WithMaxRetries(0))
	}
	// Make the API call.
	resp, err := p.client.Messages.New(ctx, params, reqOpts...)
	if err != nil {
		var apierr *anthropic.Error
		if errors.As(err, &apierr) {
			log.Printf("anthropic: API request failed (HTTP status=%d)", apierr.StatusCode)
		}
		if len(replay) != 0 && ctx.Err() == nil {
			return nil, errOpaqueContinuation
		}
		return nil, fmt.Errorf("anthropic API: %w", err)
	}

	result := parseAnthropicSDKResponseWithOptions(resp, opts)
	if toolRound(ctx) != nil && result.NeedsToolResults {
		if blocks := anthropicOpaqueBlocks(resp); len(blocks) != 0 {
			result.continuation = &opaqueContinuation{p, blocks}
		}
	}
	return result, nil
}

func (p *AnthropicChatProvider) requestOptions(ctx context.Context, opts ChatOptions) ([]option.RequestOption, error) {
	if p.tokenSource != nil {
		// OAuth path: use Bearer token auth and include the full set of beta
		// flags required for Claude Code OAuth sessions.
		tok, err := p.tokenSource(ctx)
		if err != nil {
			return nil, fmt.Errorf("anthropic oauth: refreshing token: %w", err)
		}
		return []option.RequestOption{
			option.WithAuthToken(tok),
			option.WithHeader("anthropic-beta", anthropicOAuthBeta+","+buildAnthropicBetaHeader(opts)),
			option.WithHeader("x-app", "cli"),
			option.WithHeader("user-agent", anthropicOAuthUserAgent),
		}, nil
	}
	// API-key path: standard beta header only.
	return []option.RequestOption{option.WithHeader("anthropic-beta", buildAnthropicBetaHeader(opts))}, nil
}

// StreamMessages streams a single Anthropic Messages request. It is intentionally
// separate from the agentic loop; callers execute any streamed tool calls from
// the returned ProviderResult.
func (p *AnthropicChatProvider) StreamMessages(ctx context.Context, messages []LLMMessage, tools []ToolDefinition, opts ChatOptions, sessionID, turnID string, sink RuntimeEventSink, onChunk func(string)) (ProviderResult, error) {
	messages = PrepareTranscriptMessages(messages, ResolveAnthropicTranscriptPolicy(p.modelOrDefault()))
	replay, err := continuationBlocks(ctx, p, messages)
	if err != nil {
		return ProviderResult{}, err
	}
	var system []anthropic.TextBlockParam
	var anthropicMessages []anthropic.MessageParam
	for i, msg := range messages {
		switch msg.Role {
		case "system":
			if len(msg.SystemParts) > 0 && opts.CacheSystem {
				for _, part := range msg.SystemParts {
					block := anthropic.TextBlockParam{Text: part.Text}
					if part.CacheControl != nil && part.CacheControl.Type == "ephemeral" {
						block.CacheControl = anthropic.NewCacheControlEphemeralParam()
					}
					system = append(system, block)
				}
			} else if msg.Content != "" {
				block := anthropic.TextBlockParam{Text: msg.Content}
				if opts.CacheSystem {
					block.CacheControl = anthropic.NewCacheControlEphemeralParam()
				}
				system = append(system, block)
			}
		case "user":
			anthropicMessages = append(anthropicMessages, anthropic.NewUserMessage(buildAnthropicSDKUserContent(msg)...))
		case "assistant":
			anthropicMessages = append(anthropicMessages, anthropic.NewAssistantMessage(anthropicAssistantBlocks(msg, replay[i])...))
		case "tool":
			anthropicMessages = append(anthropicMessages, anthropic.NewUserMessage(anthropic.NewToolResultBlock(msg.ToolCallID, msg.Content, false)))
		}
	}

	maxTokens := int64(opts.MaxTokens)
	if maxTokens <= 0 {
		maxTokens = 4096
	}
	params := anthropic.MessageNewParams{Model: anthropic.Model(p.modelOrDefault()), Messages: anthropicMessages, MaxTokens: maxTokens}
	if len(system) > 0 {
		params.System = system
	}
	if opts.ResponseFormat != nil && opts.ResponseFormat.Type != "" && opts.ResponseFormat.Type != ResponseFormatText && len(tools) == 0 {
		params.Tools = translateToolsToSDK([]ToolDefinition{anthropicStructuredOutputTool(opts.ResponseFormat)}, opts.CacheTools)
		params.ToolChoice = anthropic.ToolChoiceUnionParam{OfTool: &anthropic.ToolChoiceToolParam{Name: anthropicStructuredOutputToolName}}
	} else if len(tools) > 0 {
		params.Tools = translateToolsToSDK(tools, opts.CacheTools)
	}
	if err := applyAnthropicReasoning(&params, &opts); err != nil {
		return ProviderResult{}, err
	}
	reqOpts, err := p.requestOptions(ctx, opts)
	if err != nil {
		return ProviderResult{}, err
	}

	stream := p.client.Messages.NewStreaming(ctx, params, reqOpts...)
	defer stream.Close()

	type toolCallAcc struct {
		ID        string
		Name      string
		Arguments strings.Builder
	}
	blockTypes := map[int64]string{}
	toolAcc := map[int64]*toolCallAcc{}
	var maxToolIndex int64 = -1
	var textBuf strings.Builder
	var usage ProviderUsage
	var accounting state.UsageAttempt

	var accumulated anthropic.Message
	var originalBlocks []json.RawMessage
	for stream.Next() {
		evt := stream.Current()
		if toolRound(ctx) != nil {
			if err := accumulated.Accumulate(evt); err != nil {
				return ProviderResult{}, errOpaqueContinuation
			}
		}
		switch evt.Type {
		case "message_start":
			message := evt.AsMessageStart().Message
			accounting = anthropicUsageAccounting(message)
			// The start frame does not know the eventual output count.
			accounting.OutputTokens = nil
			usage.InputTokens = message.Usage.InputTokens
			usage.CacheReadTokens = message.Usage.CacheReadInputTokens
			usage.CacheCreationTokens = message.Usage.CacheCreationInputTokens
		case "content_block_start":
			start := evt.AsContentBlockStart()
			if toolRound(ctx) != nil {
				originalBlocks = append(originalBlocks, json.RawMessage(start.ContentBlock.RawJSON()))
			}
			blockTypes[start.Index] = start.ContentBlock.Type
			if start.ContentBlock.Type == "tool_use" {
				toolAcc[start.Index] = &toolCallAcc{ID: start.ContentBlock.ID, Name: start.ContentBlock.Name}
				if start.Index > maxToolIndex {
					maxToolIndex = start.Index
				}
			}
		case "content_block_delta":
			delta := evt.AsContentBlockDelta()
			switch delta.Delta.Type {
			case "text_delta":
				if delta.Delta.Text != "" {
					textBuf.WriteString(delta.Delta.Text)
					if onChunk != nil {
						onChunk(delta.Delta.Text)
					}
				}
			case "input_json_delta":
				if blockTypes[delta.Index] == "tool_use" {
					acc := toolAcc[delta.Index]
					if acc == nil {
						acc = &toolCallAcc{}
						toolAcc[delta.Index] = acc
					}
					acc.Arguments.WriteString(delta.Delta.PartialJSON)
					if delta.Index > maxToolIndex {
						maxToolIndex = delta.Index
					}
					emitRuntimeEvent(sink, RuntimeEvent{Type: RuntimeEventAssistantToolCallDelta, SessionID: sessionID, TurnID: turnID, ContentBlockIndex: int(delta.Index), ToolCallID: acc.ID, ToolName: acc.Name, Delta: delta.Delta.PartialJSON})
				}
			}
		case "message_delta":
			md := evt.AsMessageDelta()
			usage.OutputTokens = int64(md.Usage.OutputTokens)
			if md.Usage.JSON.OutputTokens.Valid() {
				accounting.OutputTokens = reportedCount(usage.OutputTokens, true)
			}
			emitRuntimeEvent(sink, RuntimeEvent{Type: RuntimeEventUsage, SessionID: sessionID, TurnID: turnID, Usage: TurnUsage{OutputTokens: usage.OutputTokens}})
		}
	}
	if err := stream.Err(); err != nil {
		if len(replay) != 0 && ctx.Err() == nil {
			return ProviderResult{Usage: usage, Accounting: &accounting}, errOpaqueContinuation
		}
		return ProviderResult{Usage: usage, Accounting: &accounting}, fmt.Errorf("anthropic stream: %w", err)
	}

	var toolCalls []ToolCall
	for idx := int64(0); idx <= maxToolIndex; idx++ {
		acc := toolAcc[idx]
		if acc == nil || acc.Name == "" {
			continue
		}
		var args map[string]any
		if raw := acc.Arguments.String(); raw != "" {
			_ = json.Unmarshal([]byte(raw), &args)
		}
		toolCalls = append(toolCalls, ToolCall{ID: acc.ID, Name: acc.Name, Args: args})
	}
	result := ProviderResult{Text: textBuf.String(), ToolCalls: toolCalls, Usage: usage, Accounting: &accounting}
	if len(toolCalls) != 0 {
		if blocks := anthropicOpaqueBlocks(&accumulated); len(blocks) != 0 {
			var err error
			result.opaqueBlocks, err = anthropicStreamReplayBlocks(originalBlocks, accumulated.Content)
			if err != nil {
				return result, err
			}
		}
	}
	return result, nil
}

// ChatStream implements StreamingChatProvider for the Anthropic ChatProvider.
func (p *AnthropicChatProvider) ChatStream(ctx context.Context, messages []LLMMessage, tools []ToolDefinition, opts ChatOptions, onDelta func(text string)) (*LLMResponse, error) {
	res, err := p.StreamMessages(ctx, messages, tools, opts, "", "", nil, onDelta)
	if err != nil {
		return providerResultToLLMResponse(res), err
	}
	result := providerResultToLLMResponse(res)
	if len(res.opaqueBlocks) != 0 {
		result.continuation = &opaqueContinuation{p, res.opaqueBlocks}
	}
	return result, nil
}

var _ StreamingChatProvider = (*AnthropicChatProvider)(nil)

// ─── SDK format converters ───────────────────────────────────────────────────

// buildAnthropicSDKUserContent converts user message content to SDK blocks.
func buildAnthropicSDKUserContent(msg LLMMessage) []anthropic.ContentBlockParamUnion {
	if len(msg.Images) == 0 {
		return []anthropic.ContentBlockParamUnion{anthropic.NewTextBlock(msg.Content)}
	}

	blocks := make([]anthropic.ContentBlockParamUnion, 0, len(msg.Images)+1)
	for _, img := range msg.Images {
		if img.Base64 != "" {
			mt := img.MimeType
			if mt == "" {
				mt = "image/jpeg"
			}
			blocks = append(blocks, anthropic.NewImageBlockBase64(mt, img.Base64))
		} else if img.URL != "" {
			blocks = append(blocks, anthropic.NewImageBlock(anthropic.URLImageSourceParam{URL: img.URL}))
		}
	}
	blocks = append(blocks, anthropic.NewTextBlock(msg.Content))
	return blocks
}

// buildAnthropicSDKAssistantContent converts assistant message to SDK blocks.
func anthropicOpaqueBlocks(msg *anthropic.Message) []json.RawMessage {
	private := false
	for _, block := range msg.Content {
		if block.Type == "thinking" || block.Type == "redacted_thinking" {
			private = true
			break
		}
	}
	if !private {
		return nil
	}
	blocks := make([]json.RawMessage, 0, len(msg.Content))
	for _, block := range msg.Content {
		blocks = append(blocks, json.RawMessage(block.RawJSON()))
	}
	return blocks
}

// Merge deltas into the original wire variant. Marshaling the SDK's flattened
// response union would otherwise inject zero fields belonging to other variants.
func anthropicStreamReplayBlocks(original []json.RawMessage, content []anthropic.ContentBlockUnion) ([]json.RawMessage, error) {
	if len(original) != len(content) {
		return nil, errOpaqueContinuation
	}
	for i, block := range content {
		var wire map[string]any
		if json.Unmarshal(original[i], &wire) != nil {
			return nil, errOpaqueContinuation
		}
		switch block.Type {
		case "thinking":
			wire["thinking"], wire["signature"] = block.Thinking, block.Signature
		case "text":
			wire["text"] = block.Text
		case "tool_use":
			wire["input"] = block.Input
		}
		raw, err := json.Marshal(wire)
		if err != nil {
			return nil, errOpaqueContinuation
		}
		original[i] = raw
	}
	return original, nil
}

func anthropicReplayBlocks(raw []json.RawMessage) []anthropic.ContentBlockParamUnion {
	blocks := make([]anthropic.ContentBlockParamUnion, 0, len(raw))
	for _, block := range raw {
		blocks = append(blocks, param.Override[anthropic.ContentBlockParamUnion](block))
	}
	return blocks
}

func anthropicAssistantBlocks(msg LLMMessage, replay []json.RawMessage) []anthropic.ContentBlockParamUnion {
	if len(replay) != 0 {
		return anthropicReplayBlocks(replay)
	}
	return buildAnthropicSDKAssistantContent(msg)
}

func buildAnthropicSDKAssistantContent(msg LLMMessage) []anthropic.ContentBlockParamUnion {
	var blocks []anthropic.ContentBlockParamUnion
	if msg.Content != "" {
		blocks = append(blocks, anthropic.NewTextBlock(msg.Content))
	}
	for _, tc := range msg.ToolCalls {
		args := tc.Args
		if args == nil {
			args = map[string]any{}
		}
		blocks = append(blocks, anthropic.NewToolUseBlock(tc.ID, args, tc.Name))
	}
	if len(blocks) == 0 {
		// Anthropic requires at least one content block.
		blocks = append(blocks, anthropic.NewTextBlock(""))
	}
	return blocks
}

// translateToolsToSDK converts ToolDefinition to the SDK's tool format.
// When cacheLastTool is true, the last tool gets cache_control for prompt caching.
func translateToolsToSDK(defs []ToolDefinition, cacheLastTool bool) []anthropic.ToolUnionParam {
	result := make([]anthropic.ToolUnionParam, 0, len(defs))
	for i, d := range defs {
		tool := anthropic.ToolParam{
			Name:        d.Name,
			InputSchema: buildSDKInputSchema(d),
		}
		if d.Description != "" {
			tool.Description = anthropic.String(d.Description)
		}
		// Mark the last tool for caching.
		if cacheLastTool && i == len(defs)-1 {
			tool.CacheControl = anthropic.NewCacheControlEphemeralParam()
		}
		result = append(result, anthropic.ToolUnionParam{OfTool: &tool})
	}
	return result
}

func anthropicStructuredOutputTool(format *ResponseFormatConfig) ToolDefinition {
	schema := cloneJSONMap(format.Schema)
	if len(schema) == 0 || format.Type == ResponseFormatJSONObject {
		schema = map[string]any{"type": "object", "additionalProperties": true}
	}
	return ToolDefinition{
		Name:            anthropicStructuredOutputToolName,
		Description:     "Return the final answer as JSON matching the requested response format.",
		InputJSONSchema: schema,
	}
}

// buildSDKInputSchema converts ToolParameters to the SDK's input schema format.
//
// NOTE: Properties is always set (even as an empty map) to ensure the returned
// ToolInputSchemaParam is never the zero value.  The SDK tags InputSchema with
// `json:"input_schema,omitzero"`, so a fully-zero struct would be silently
// dropped from the JSON payload, causing Anthropic to return 400
// "input_schema: Field required" for tools that take no parameters.
func buildSDKInputSchema(d ToolDefinition) anthropic.ToolInputSchemaParam {
	schemaMap := toolInputSchemaMap(d)
	if _, ok := schemaMap["properties"]; !ok {
		schemaMap["properties"] = map[string]any{}
	}
	b, _ := json.Marshal(schemaMap)
	var schema anthropic.ToolInputSchemaParam
	_ = json.Unmarshal(b, &schema)
	if schema.Properties == nil {
		schema.Properties = map[string]any{}
	}
	return schema
}

// buildAnthropicBetaHeader returns the beta features header value.
func applyAnthropicReasoning(params *anthropic.MessageNewParams, opts *ChatOptions) error {
	r, err := resolveReasoning("anthropic", string(params.Model), *opts)
	if err != nil {
		return err
	}
	opts.ThinkingBudget = r.budget
	switch {
	case r.adaptive:
		params.Thinking.OfAdaptive = &anthropic.ThinkingConfigAdaptiveParam{}
		params.OutputConfig.Effort = anthropic.OutputConfigEffort(r.effort)
	case r.budgetSet:
		params.Thinking = anthropic.ThinkingConfigParamOfEnabled(int64(r.budget))
	}
	return nil
}

func buildAnthropicBetaHeader(opts ChatOptions) string {
	headers := []string{"prompt-caching-2024-07-31"}
	if opts.ThinkingBudget > 0 {
		headers = append(headers, "interleaved-thinking-2025-05-14")
	}
	return strings.Join(headers, ",")
}

func anthropicUsageAccounting(message anthropic.Message) state.UsageAttempt {
	u := message.Usage
	return state.UsageAttempt{
		Model:               string(message.Model),
		InputTokens:         reportedCount(u.InputTokens, u.JSON.InputTokens.Valid()),
		OutputTokens:        reportedCount(u.OutputTokens, u.JSON.OutputTokens.Valid()),
		CacheReadTokens:     reportedCount(u.CacheReadInputTokens, u.JSON.CacheReadInputTokens.Valid()),
		CacheCreationTokens: reportedCount(u.CacheCreationInputTokens, u.JSON.CacheCreationInputTokens.Valid()),
	}
}

// parseAnthropicSDKResponse converts an SDK response to an LLMResponse.
func parseAnthropicSDKResponse(resp *anthropic.Message) *LLMResponse {
	return parseAnthropicSDKResponseWithOptions(resp, ChatOptions{})
}

func parseAnthropicSDKResponseWithOptions(resp *anthropic.Message, opts ChatOptions) *LLMResponse {
	var content strings.Builder
	var toolCalls []ToolCall
	structuredOutput := opts.ResponseFormat != nil && opts.ResponseFormat.Type != "" && opts.ResponseFormat.Type != ResponseFormatText

	for _, block := range resp.Content {
		switch block.Type {
		case "thinking":
			// Extended-thinking internal reasoning — intentionally skipped in non-streaming responses.
		case "text":
			tb := block.AsText()
			content.WriteString(tb.Text)
		case "tool_use":
			tu := block.AsToolUse()
			if structuredOutput && tu.Name == anthropicStructuredOutputToolName {
				content.WriteString(string(tu.Input))
				continue
			}
			var args map[string]any
			if err := json.Unmarshal(tu.Input, &args); err != nil {
				log.Printf("anthropic: failed to decode tool input for %q: %v", tu.Name, err)
				args = map[string]any{"raw": string(tu.Input)}
			}
			toolCalls = append(toolCalls, ToolCall{
				ID:   tu.ID,
				Name: tu.Name,
				Args: args,
			})
		}
	}

	needsToolResults := resp.StopReason == anthropic.StopReasonToolUse && !(structuredOutput && len(toolCalls) == 0 && content.Len() > 0)

	var usage ProviderUsage
	usage.InputTokens = int64(resp.Usage.InputTokens)
	usage.OutputTokens = int64(resp.Usage.OutputTokens)
	usage.CacheReadTokens = int64(resp.Usage.CacheReadInputTokens)
	usage.CacheCreationTokens = int64(resp.Usage.CacheCreationInputTokens)

	accounting := anthropicUsageAccounting(*resp)
	return &LLMResponse{
		Accounting:       &accounting,
		Content:          content.String(),
		ToolCalls:        toolCalls,
		Usage:            usage,
		NeedsToolResults: needsToolResults,
	}
}

// ─── AnthropicProvider integration ───────────────────────────────────────────
//
// These methods add ChatProvider support to the existing AnthropicProvider,
// allowing it to use the shared agentic loop while keeping the Provider
// interface backwards-compatible.

// Stream implements StreamingProvider for Anthropic. It emits user-visible text
// through onChunk; extended-thinking blocks are private to tool replay.
func (p *AnthropicProvider) Stream(ctx context.Context, turn Turn, onChunk func(text string)) (ProviderResult, error) {
	chat, ok := p.chatProvider().(*AnthropicChatProvider)
	if !ok || chat == nil {
		return ProviderResult{}, fmt.Errorf("anthropic stream: chat provider unavailable")
	}
	if len(turn.Tools) != 0 && turn.Executor != nil {
		return generateWithAgenticLoopStreaming(ctx, chat, turn, p.SystemPrompt, "anthropic", onChunk)
	}
	profile := p.PromptCacheProfile()
	messages := buildLLMMessagesFromTurnWithProfile(turn, p.SystemPrompt, profile)
	opts := chatOptionsFromTurn(turn, profile)
	return chat.StreamMessages(ctx, messages, turn.Tools, opts, turn.SessionID, turn.TurnID, turn.RuntimeEventSink, onChunk)
}

// StreamEvents exposes Anthropic text, tool-call, usage, and terminal
// events through the provider-neutral stream contract.
func (p *AnthropicProvider) StreamEvents(ctx context.Context, turn Turn, emit ProviderStreamEventSink) (ProviderResult, error) {
	return legacyStreamAsEvents(ctx, turn, emit, p.Stream)
}

var _ EventStreamingProvider = (*AnthropicProvider)(nil)

// chatProvider returns a ChatProvider for this AnthropicProvider.
// It handles both API-key and OAuth authentication.
func (p *AnthropicProvider) chatProvider() ChatProvider {
	apiKey := strings.TrimSpace(p.APIKey)
	if apiKey == "" {
		apiKey = strings.TrimSpace(getEnvFn("ANTHROPIC_API_KEY"))
	}
	if apiKey == "" {
		apiKey = strings.TrimSpace(getEnvFn("ANTHROPIC_OAUTH_TOKEN"))
	}

	// Build options (e.g. custom HTTP client for testing).
	var opts []AnthropicChatOption
	if p.Client != nil {
		opts = append(opts, WithHTTPClient(p.Client))
	}
	// Pass model from config; falls back to "claude-haiku-4-5" if empty.
	if m := strings.TrimSpace(p.Model); m != "" {
		opts = append(opts, WithModel(m))
	}
	opts = append(opts, WithAnthropicPromptCacheProfile(p.PromptCacheProfile()))

	// Check for OAuth credentials.
	if access, refresh, isOAuth := ParseAnthropicOAuthCredential(apiKey); isOAuth {
		return newScopedAnthropicOAuth(access, func(ctx context.Context) (string, error) {
			return p.resolveOAuthToken(ctx, access, refresh)
		}, opts...)
	}

	return NewAnthropicChatProvider(apiKey, opts...)
}

// resolveOAuthToken returns a valid access token, refreshing if needed.
func (p *AnthropicProvider) resolveOAuthToken(ctx context.Context, access, refresh string) (string, error) {
	cache := &p.oauth
	if scoped := credentialStateFrom(ctx, p.APIKey); scoped != nil {
		cache = &scoped.oauth
	}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if cache.access != "" && time.Now().Before(cache.expiry) {
		return cache.access, nil
	}
	if cache.refresh != "" {
		refresh = cache.refresh
	}
	if refresh == "" {
		return access, nil
	}
	newAccess, newRefresh, err := AnthropicOAuthRefresh(ctx, refresh)
	if err != nil {
		return access, nil
	}
	cache.access, cache.refresh, cache.expiry = newAccess, newRefresh, time.Now().Add(55*time.Minute)
	return newAccess, nil
}

// getEnvFn is a package-level function for reading environment variables.
// Assigned in provider.go init to os.Getenv.
var getEnvFn = func(key string) string { return "" }
