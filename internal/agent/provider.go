package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
	"github.com/openai/openai-go/v3/shared"

	ctxengine "metiq/internal/context"
	"metiq/internal/modelconfig"
)

func init() {
	getEnvFn = os.Getenv
}

type Provider interface {
	Generate(context.Context, Turn) (ProviderResult, error)
}

// ProviderResult carries the result of a provider turn. Providers that drive
// the agentic loop internally populate ToolTraces with the redacted record of
// the calls they executed, so runtime callers do not re-execute them.
type ProviderResult struct {
	Text      string     `json:"text"`
	ToolCalls []ToolCall `json:"tool_calls,omitempty"`
	// ToolTraces records tools executed inside the provider's agentic loop.
	// When set, ToolCalls is empty and the runtime must not execute again.
	ToolTraces []ToolTrace `json:"-"`
	// responseID is provider transport state used for Responses continuation.
	// It intentionally stays internal and is never projected into agent output.
	responseID string
	// Internal handoff from stream decoding to the owning tool loop.
	opaqueBlocks []json.RawMessage
	// Usage reports token consumption, populated by providers that support it.
	Usage      ProviderUsage             `json:"usage,omitempty"`
	Accounting *modelconfig.UsageAttempt `json:"-"`
	// HistoryDelta carries the ordered tool-call/tool-result history from
	// an agentic loop.  Propagated to TurnResult.HistoryDelta.
	HistoryDelta []ConversationMessage `json:"-"`
	// Outcome and StopReason classify the terminal shape of the turn.
	Outcome    TurnOutcome    `json:"outcome,omitempty"`
	StopReason TurnStopReason `json:"stop_reason,omitempty"`
}

// ProviderUsage holds token counts from the provider API response.
type ProviderUsage struct {
	InputTokens  int64 `json:"input_tokens,omitempty"`
	OutputTokens int64 `json:"output_tokens,omitempty"`
	// CacheReadTokens is the number of input tokens served from the provider's
	// prompt cache. Non-zero means a cache hit on some/all of the prompt prefix.
	// Anthropic: usage.cache_read_input_tokens
	// OpenAI:    usage.prompt_tokens_details.cached_tokens
	// Gemini:    usageMetadata.cachedContentTokenCount
	CacheReadTokens int64 `json:"cache_read_tokens,omitempty"`
	// CacheCreationTokens is the number of input tokens written to cache.
	// Only reported by Anthropic (usage.cache_creation_input_tokens).
	// Zero for providers that don't report this separately.
	CacheCreationTokens int64 `json:"cache_creation_tokens,omitempty"`
}

// StreamingProvider extends Provider with incremental text delivery.
//
// Stream generates a response for turn, calling onChunk for each text token (or
// small token group) as it arrives from the LLM.  When generation completes the
// returned ProviderResult holds the full accumulated Text and any ToolCalls that
// were requested by the model.  Callers should not rely on Text in ProviderResult
// from onChunk — use only onChunk for incremental delivery.
type StreamingProvider interface {
	Provider
	Stream(ctx context.Context, turn Turn, onChunk func(text string)) (ProviderResult, error)
}

// StreamingAgenticProvider runs a full agentic tool loop for a turn while
// streaming each round's assistant text via onChunk. ProcessTurnStreaming uses
// it when available so tool-using turns stream and synthesize like the
// non-streaming path, instead of executing one round and dead-ending.
type StreamingAgenticProvider interface {
	Provider
	GenerateStreaming(ctx context.Context, turn Turn, onChunk func(text string)) (ProviderResult, error)
}

type EchoProvider struct{}

func (EchoProvider) Generate(_ context.Context, turn Turn) (ProviderResult, error) {
	return ProviderResult{Text: "ack: " + turn.UserText}, nil
}

// ErrNoProviderConfigured is returned for turns handled before any model
// provider has been configured.
var ErrNoProviderConfigured = errors.New("no model provider is configured: set a model for agent \"main\" in the runtime config (metiq onboard does this), or set METIQ_AGENT_PROVIDER")

// UnconfiguredProvider is the startup default when the environment names no
// provider. Config-declared agents replace it once runtime config loads; until
// then every turn fails with ErrNoProviderConfigured rather than being faked.
type UnconfiguredProvider struct{}

func (UnconfiguredProvider) Generate(context.Context, Turn) (ProviderResult, error) {
	return ProviderResult{}, ErrNoProviderConfigured
}

// IsPlaceholderRuntime reports whether rt is the startup stub (unconfigured
// or explicit echo), looking through wrappers that implement Unwrap. Used
// after config loading to auto-promote a real agent
// as the default runtime.
func IsPlaceholderRuntime(rt Runtime) bool {
	for {
		wrapper, ok := rt.(interface{ Unwrap() Runtime })
		if !ok {
			break
		}
		rt = wrapper.Unwrap()
	}
	pr, ok := rt.(*ProviderRuntime)
	if !ok {
		return false
	}
	switch pr.provider.(type) {
	case EchoProvider, UnconfiguredProvider:
		return true
	}
	return false
}

type HTTPProvider struct {
	URL    string
	APIKey string
	Client *http.Client
}

// httpChatMessage is the wire form of a single conversation message sent to an
// HTTP provider. Carrying tool_calls and tool_call_id lets the provider re-enter
// inference over prior tool results.
type httpChatMessage struct {
	Role       string     `json:"role"`
	Content    string     `json:"content"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
}

// httpChatRequest is the request body for the HTTP chat protocol. Messages
// carries the full conversation (including tool results from prior loop
// iterations) so the provider can reason over tool output instead of receiving a
// single prompt. Prompt and Context are retained for backward compatibility with
// servers that only read the flattened last-user/system fields.
type httpChatRequest struct {
	SessionID string            `json:"session_id,omitempty"`
	Messages  []httpChatMessage `json:"messages"`
	Tools     []ToolDefinition  `json:"tools,omitempty"`
	Prompt    string            `json:"prompt,omitempty"`
	Context   string            `json:"context,omitempty"`
}

type httpResponse struct {
	Text      string     `json:"text"`
	ToolCalls []ToolCall `json:"tool_calls,omitempty"`
}

// Generate drives the HTTP provider through the shared agentic loop so that when
// the provider requests a tool call, the tool result is fed back to the provider
// for a follow-up inference pass. This replaces the previous single-shot
// behavior that executed tools once and fabricated a summary without a
// re-inference step.
func (p *HTTPProvider) Generate(ctx context.Context, turn Turn) (ProviderResult, error) {
	return generateWithAgenticLoop(ctx, p.chatProvider(turn.SessionID), turn, "", "http")
}

func (p *HTTPProvider) chatProvider(sessionID string) *HTTPChatProvider {
	return &HTTPChatProvider{URL: p.URL, APIKey: p.APIKey, Client: p.Client, SessionID: sessionID}
}

// HTTPChatProvider adapts the simple HTTP JSON protocol to the ChatProvider
// interface so HTTPProvider participates in the shared agentic tool loop. Each
// Chat call sends the full message history (including tool results) and the
// available tool definitions, and returns the model's text and/or tool calls.
type HTTPChatProvider struct {
	URL       string
	APIKey    string
	Client    *http.Client
	SessionID string
}

func (p *HTTPChatProvider) Chat(ctx context.Context, messages []LLMMessage, tools []ToolDefinition, _ ChatOptions) (*LLMResponse, error) {
	wireMsgs := make([]httpChatMessage, 0, len(messages))
	var systemBuilder strings.Builder
	var lastUser string
	for _, m := range messages {
		wireMsgs = append(wireMsgs, httpChatMessage{
			Role:       m.Role,
			Content:    m.Content,
			ToolCalls:  m.ToolCalls,
			ToolCallID: m.ToolCallID,
		})
		switch m.Role {
		case "system":
			if strings.TrimSpace(m.Content) != "" {
				if systemBuilder.Len() > 0 {
					systemBuilder.WriteString("\n\n")
				}
				systemBuilder.WriteString(m.Content)
			}
		case "user":
			lastUser = m.Content
		}
	}

	const maxContextBytes = 16 * 1024
	contextText := ctxengine.TruncateUTF8(systemBuilder.String(), maxContextBytes)

	body, err := json.Marshal(httpChatRequest{
		SessionID: p.SessionID,
		Messages:  wireMsgs,
		Tools:     tools,
		Prompt:    lastUser,
		Context:   contextText,
	})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.URL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if strings.TrimSpace(p.APIKey) != "" {
		req.Header.Set("Authorization", "Bearer "+p.APIKey)
	}

	client := p.Client
	if client == nil {
		client = &http.Client{Timeout: 20 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("provider returned %s", resp.Status)
	}
	var out httpResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	if strings.TrimSpace(out.Text) == "" && len(out.ToolCalls) == 0 {
		return nil, fmt.Errorf("provider returned empty response")
	}
	return &LLMResponse{
		Content:          out.Text,
		ToolCalls:        out.ToolCalls,
		NeedsToolResults: len(out.ToolCalls) > 0,
	}, nil
}

func boolEnv(key string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(key))) {
	case "1", "t", "true", "y", "yes", "on":
		return true
	default:
		return false
	}
}

func echoProviderAllowed() bool {
	return boolEnv("METIQ_AGENT_ALLOW_ECHO")
}

func requireEchoProviderOptIn() error {
	if echoProviderAllowed() {
		return nil
	}
	return fmt.Errorf("echo provider requires METIQ_AGENT_ALLOW_ECHO=true for explicit dev/test opt-in; configure METIQ_AGENT_PROVIDER and credentials for real inference")
}

func firstEnv(keys ...string) (value, key string) {
	for _, k := range keys {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return v, k
		}
	}
	return "", ""
}

func requireProviderCredential(providerName, model string, apiKey string, envKeys ...string) (string, error) {
	if key := strings.TrimSpace(apiKey); key != "" {
		return key, nil
	}
	if key, _ := firstEnv(envKeys...); key != "" {
		return key, nil
	}
	return "", fmt.Errorf("%s credential is required for hosted model %q (set %s or configure provider api_key)", providerName, model, strings.Join(envKeys, " or "))
}

func isLocalBaseURL(raw string) bool {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		u, err = url.Parse("http://" + raw)
		if err != nil {
			return false
		}
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && (ip.IsLoopback() || ip.IsPrivate())
}

func requireOpenAICompatibleCredential(providerName, model string, apiKey string, envKey string, baseURL string) (string, error) {
	if key := strings.TrimSpace(apiKey); key != "" {
		return key, nil
	}
	if envKey != "" {
		apiKey = strings.TrimSpace(os.Getenv(envKey))
	}
	if apiKey != "" || isLocalBaseURL(baseURL) {
		return apiKey, nil
	}
	if envKey != "" {
		return "", fmt.Errorf("%s API key is required for hosted model %q (set %s or configure provider api_key)", providerName, model, envKey)
	}
	return "", fmt.Errorf("%s API key is required for non-local base_url %q (configure provider api_key or use a local endpoint)", providerName, baseURL)
}

func NewProviderFromEnv() (Provider, error) {
	mode := strings.ToLower(strings.TrimSpace(os.Getenv("METIQ_AGENT_PROVIDER")))
	switch mode {
	case "":
		// Fall through to key-based auto-detect: if ANTHROPIC_API_KEY is set,
		// use Anthropic as the default provider instead of the echo stub.
		if apiKey := strings.TrimSpace(os.Getenv("ANTHROPIC_API_KEY")); apiKey != "" {
			model := strings.TrimSpace(os.Getenv("METIQ_AGENT_MODEL"))
			if model == "" {
				model = "claude-sonnet-4-5"
			}
			return &AnthropicProvider{Model: model, APIKey: apiKey}, nil
		}
		if echoProviderAllowed() {
			return EchoProvider{}, nil
		}
		// The usual case: providers come from runtime config, applied after
		// it loads. Echo is never chosen without the explicit opt-in.
		return UnconfiguredProvider{}, nil
	case "echo":
		if err := requireEchoProviderOptIn(); err != nil {
			return nil, err
		}
		return EchoProvider{}, nil
	case "anthropic":
		apiKey, err := requireProviderCredential("Anthropic", strings.TrimSpace(os.Getenv("METIQ_AGENT_MODEL")), "", "ANTHROPIC_API_KEY", "ANTHROPIC_OAUTH_TOKEN")
		if err != nil {
			return nil, fmt.Errorf("%w when METIQ_AGENT_PROVIDER=anthropic", err)
		}
		model := strings.TrimSpace(os.Getenv("METIQ_AGENT_MODEL"))
		if model == "" {
			model = "claude-sonnet-4-5"
		}
		log.Printf("agent provider: using Anthropic provider model=%q", model)
		return &AnthropicProvider{Model: model, APIKey: apiKey}, nil
	case "http":
		providerURL := strings.TrimSpace(os.Getenv("METIQ_AGENT_HTTP_URL"))
		if providerURL == "" {
			return nil, fmt.Errorf("METIQ_AGENT_HTTP_URL is required when METIQ_AGENT_PROVIDER=http")
		}
		apiKey := strings.TrimSpace(os.Getenv("METIQ_AGENT_HTTP_API_KEY"))
		if apiKey == "" && !isLocalBaseURL(providerURL) {
			return nil, fmt.Errorf("METIQ_AGENT_HTTP_API_KEY is required for non-local METIQ_AGENT_HTTP_URL %q", providerURL)
		}
		log.Printf("agent provider: using HTTP provider url=%q", providerURL)
		return &HTTPProvider{URL: providerURL, APIKey: apiKey}, nil
	default:
		return nil, fmt.Errorf("unknown METIQ_AGENT_PROVIDER %q", mode)
	}
}

// AnthropicProvider calls the Anthropic Messages API (POST /v1/messages).
// Set ANTHROPIC_API_KEY or ANTHROPIC_OAUTH_TOKEN in the environment, or use
// ProviderOverride.APIKey.
type AnthropicProvider struct {
	oauth        anthropicOAuthState
	APIKey       string
	Model        string
	SystemPrompt string
	Client       *http.Client
	PromptCache  *PromptCacheProfile
}

func (p *AnthropicProvider) PromptCacheProfile() PromptCacheProfile {
	return promptCacheProfileOrDefault(p.PromptCache, PromptCacheProviderAnthropic)
}

func (p *AnthropicProvider) Generate(ctx context.Context, turn Turn) (ProviderResult, error) {
	return generateWithAgenticLoop(ctx, p.chatProvider(), turn, p.SystemPrompt, "anthropic")
}

// GenerateStreaming runs the full agentic loop, streaming each round's text.
func (p *AnthropicProvider) GenerateStreaming(ctx context.Context, turn Turn, onChunk func(string)) (ProviderResult, error) {
	return generateWithAgenticLoopStreaming(ctx, p.chatProvider(), turn, p.SystemPrompt, "anthropic", onChunk)
}

var _ StreamingAgenticProvider = (*AnthropicProvider)(nil)

// isAnthropicAuthError reports whether err indicates an authentication failure.
func isAnthropicAuthError(err error) bool {
	if err == nil {
		return false
	}
	s := err.Error()
	return strings.Contains(s, "401") || strings.Contains(s, "authentication_error") || strings.Contains(s, "permission_error")
}

// OpenAIChatProvider calls the OpenAI Chat Completions API (POST /v1/chat/completions).
// Also compatible with Ollama and other OpenAI-compatible endpoints.
// Set OPENAI_API_KEY (or ANTHROPIC_API_KEY is not used for this provider).
type OpenAIChatProvider struct {
	requireLegacyMaxTokens bool
	BaseURL                string // defaults to https://api.openai.com
	APIKey                 string
	Model                  string
	Client                 *http.Client
	PromptCache            *PromptCacheProfile
	// KeepAlive is an Ollama-specific parameter controlling how long the model
	// stays loaded in memory after a request (e.g. "30m", "1h"). Empty means
	// use the Ollama server default (typically 5m).
	KeepAlive string
	// Store enables OpenAI's stored completions feature (store:true in API).
	// Opt-in via config; stored completions are retained by OpenAI for 30 days.
	// Read from OPENAI_STORE_COMPLETIONS env var if not set explicitly.
	Store                bool
	ToolSchemaNormalizer ToolSchemaNormalizer
}

func (p *OpenAIChatProvider) Generate(ctx context.Context, turn Turn) (ProviderResult, error) {
	return generateWithAgenticLoop(ctx, p.chatProvider(turn), turn, "", "openai")
}

// GenerateStreaming runs the full agentic loop, streaming each round's text.
func (p *OpenAIChatProvider) GenerateStreaming(ctx context.Context, turn Turn, onChunk func(string)) (ProviderResult, error) {
	return generateWithAgenticLoopStreaming(ctx, p.chatProvider(turn), turn, "", "openai", onChunk)
}

var _ StreamingAgenticProvider = (*OpenAIChatProvider)(nil)

// chatProvider builds the per-turn OpenAI-compatible ChatProvider.
func (p *OpenAIChatProvider) chatProvider(turn Turn) *OpenAIChatProviderChat {
	keepAlive := p.KeepAlive
	if keepAlive == "" {
		keepAlive = strings.TrimSpace(os.Getenv("OLLAMA_KEEP_ALIVE"))
	}
	store := p.Store
	if !store && strings.EqualFold(strings.TrimSpace(os.Getenv("OPENAI_STORE_COMPLETIONS")), "true") {
		store = true
	}
	return &OpenAIChatProviderChat{
		BaseURL:                p.BaseURL,
		APIKey:                 p.resolveAPIKey(),
		Model:                  p.resolveModel(),
		Client:                 p.Client,
		ContextWindowTokens:    turn.ContextWindowTokens,
		KeepAlive:              keepAlive,
		Store:                  store,
		ToolSchemaNormalizer:   p.ToolSchemaNormalizer,
		requireLegacyMaxTokens: p.requireLegacyMaxTokens,
		PromptCache:            promptCacheProfilePtr(p.PromptCacheProfile()),
	}
}

func (p *OpenAIChatProvider) PromptCacheProfile() PromptCacheProfile {
	return promptCacheProfileOrDefault(p.PromptCache, PromptCacheProviderOpenAICompatible)
}

// resolveModel returns the effective model name.
func (p *OpenAIChatProvider) resolveModel() string {
	model := strings.TrimSpace(p.Model)
	if model == "" {
		return "gpt-4o"
	}
	return model
}

// resolveAPIKey returns the effective API key.
func (p *OpenAIChatProvider) resolveAPIKey() string {
	apiKey := strings.TrimSpace(p.APIKey)
	if apiKey == "" {
		apiKey = strings.TrimSpace(os.Getenv("OPENAI_API_KEY"))
	}
	return apiKey
}

// Stream implements StreamingProvider for OpenAIChatProvider.
// It uses the openai-go SDK's streaming API to deliver text tokens incrementally
// via onChunk and accumulates any tool_call deltas for return in ProviderResult.
func (p *OpenAIChatProvider) Stream(ctx context.Context, turn Turn, onChunk func(text string)) (ProviderResult, error) {
	model := p.resolveModel()
	apiKey := p.resolveAPIKey()
	baseURL := strings.TrimRight(strings.TrimSpace(p.BaseURL), "/")
	if baseURL == "" {
		baseURL = "https://api.openai.com/v1"
	} else {
		if u, err := url.Parse(baseURL); err == nil {
			host := strings.ToLower(u.Host)
			if host == "api.openai.com" && (u.Path == "" || u.Path == "/") {
				baseURL = strings.TrimRight(baseURL, "/") + "/v1"
			}
		}
	}

	clientOpts := []option.RequestOption{
		option.WithBaseURL(baseURL),
	}
	if apiKey != "" {
		clientOpts = append(clientOpts, option.WithAPIKey(apiKey))
	}
	if p.Client != nil {
		clientOpts = append(clientOpts, option.WithHTTPClient(p.Client))
	}

	client := openai.NewClient(clientOpts...)

	profile := p.PromptCacheProfile()
	// Build messages using the same converter as the ChatProvider.
	llmMsgs := buildLLMMessagesFromTurnWithProfile(turn, "", profile)
	sdkMsgs := openAISDKMessages(llmMsgs)

	params := openai.ChatCompletionNewParams{
		Model:         shared.ChatModel(model),
		Messages:      sdkMsgs,
		StreamOptions: openai.ChatCompletionStreamOptionsParam{IncludeUsage: openai.Bool(true)},
	}
	opts := chatOptionsFromTurn(turn, profile)
	applyRequiredChatMaxTokens(&params, p.requireLegacyMaxTokens, opts.MaxTokens)
	if err := applyOpenAIChatReasoning(baseURL, &params, opts); err != nil {
		return ProviderResult{}, err
	}
	if len(turn.Tools) > 0 {
		params.Tools = translateToolsToOpenAISDK(turn.Tools)
	}

	// Provider-specific extra body params. llama-server accepts cache_prompt;
	// vLLM prefix caching is layout-only and sends no extra request field.
	var streamOpts []option.RequestOption
	if profile.Enabled && profile.SendLlamaCachePrompt {
		streamOpts = append(streamOpts, option.WithJSONSet("cache_prompt", true))
	}

	// Ollama-specific: inject num_ctx and keep_alive via extra body params.
	if isOllamaEndpoint(baseURL) {
		if turn.ContextWindowTokens > 0 {
			streamOpts = append(streamOpts, option.WithJSONSet("options.num_ctx", turn.ContextWindowTokens))
		}
		if p.KeepAlive != "" {
			streamOpts = append(streamOpts, option.WithJSONSet("keep_alive", p.KeepAlive))
		}
	}

	stream := client.Chat.Completions.NewStreaming(ctx, params, streamOpts...)
	defer stream.Close()

	// Accumulate text and tool calls from the stream.
	type toolCallAcc struct {
		ID        string
		Name      string
		Arguments strings.Builder
	}
	toolAcc := map[int]*toolCallAcc{}
	maxToolIndex := -1
	var textBuf strings.Builder
	var usage ProviderUsage

	for stream.Next() {
		chunk := stream.Current()
		if chunk.JSON.Usage.Valid() {
			usage = ProviderUsage{
				InputTokens:     chunk.Usage.PromptTokens,
				OutputTokens:    chunk.Usage.CompletionTokens,
				CacheReadTokens: chunk.Usage.PromptTokensDetails.CachedTokens,
			}
			usage = normalizeOpenAICompatibleUsage(chunk.Usage.RawJSON(), usage)
			emitRuntimeEvent(turn.RuntimeEventSink, RuntimeEvent{Type: RuntimeEventUsage, SessionID: turn.SessionID, TurnID: turn.TurnID, Usage: providerUsageToTurnUsage(usage), Trace: turn.Trace})
		}
		if len(chunk.Choices) == 0 {
			continue
		}
		delta := chunk.Choices[0].Delta
		if thinking := openAICompatibleThinkingDelta(delta.RawJSON()); thinking != "" {
			emitRuntimeEvent(turn.RuntimeEventSink, RuntimeEvent{Type: RuntimeEventThinkingDelta, SessionID: turn.SessionID, TurnID: turn.TurnID, Delta: thinking, Trace: turn.Trace})
		}
		if delta.Content != "" {
			textBuf.WriteString(delta.Content)
			if onChunk != nil {
				onChunk(delta.Content)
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
			emitRuntimeEvent(turn.RuntimeEventSink, RuntimeEvent{
				Type:              RuntimeEventAssistantToolCallDelta,
				SessionID:         turn.SessionID,
				TurnID:            turn.TurnID,
				ContentBlockIndex: idx,
				ToolCallID:        acc.ID,
				ToolName:          acc.Name,
				Delta:             tc.Function.Arguments,
				Trace:             turn.Trace,
			})
		}
	}
	if err := stream.Err(); err != nil {
		return ProviderResult{}, fmt.Errorf("openai stream: %w", err)
	}

	// Assemble tool calls from accumulators.
	var toolCalls []ToolCall
	for idx := 0; idx <= maxToolIndex; idx++ {
		acc, ok := toolAcc[idx]
		if !ok {
			continue
		}
		if strings.TrimSpace(acc.Name) == "" {
			return ProviderResult{}, fmt.Errorf("openai stream: tool call at index %d missing function name", idx)
		}
		var args map[string]any
		if argStr := acc.Arguments.String(); argStr != "" {
			_ = json.Unmarshal([]byte(argStr), &args)
		}
		toolCalls = append(toolCalls, ToolCall{
			ID:   acc.ID,
			Name: acc.Name,
			Args: args,
		})
	}

	return ProviderResult{
		Text:      textBuf.String(),
		ToolCalls: toolCalls,
		Usage:     usage,
	}, nil
}

func openAICompatibleThinkingDelta(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	var delta map[string]any
	if json.Unmarshal([]byte(raw), &delta) != nil {
		return ""
	}
	for _, key := range []string{"reasoning_content", "reasoning", "thinking"} {
		if value, ok := delta[key].(string); ok && value != "" {
			return value
		}
	}
	return ""
}

func normalizeOpenAICompatibleUsage(raw string, usage ProviderUsage) ProviderUsage {
	if strings.TrimSpace(raw) == "" {
		return usage
	}
	var body map[string]any
	if json.Unmarshal([]byte(raw), &body) != nil {
		return usage
	}
	read := func(keys ...string) int64 {
		var current any = body
		for _, key := range keys {
			next, ok := current.(map[string]any)
			if !ok {
				return 0
			}
			current = next[key]
		}
		switch value := current.(type) {
		case float64:
			return int64(value)
		case int64:
			return value
		case json.Number:
			n, _ := value.Int64()
			return n
		}
		return 0
	}
	if usage.InputTokens == 0 {
		usage.InputTokens = read("input_tokens")
		if usage.InputTokens == 0 {
			usage.InputTokens = read("prompt_tokens")
		}
	}
	if usage.OutputTokens == 0 {
		usage.OutputTokens = read("output_tokens")
		if usage.OutputTokens == 0 {
			usage.OutputTokens = read("completion_tokens")
		}
	}
	if usage.CacheReadTokens == 0 {
		usage.CacheReadTokens = read("prompt_tokens_details", "cached_tokens")
		if usage.CacheReadTokens == 0 {
			usage.CacheReadTokens = read("cache_read_input_tokens")
		}
	}
	if usage.CacheCreationTokens == 0 {
		usage.CacheCreationTokens = read("cache_creation_input_tokens")
	}
	return usage
}

// StreamEvents implements provider-neutral structured streaming while preserving
// the battle-tested OpenAI-compatible SSE parser used by hosted and local adapters.
func (p *OpenAIChatProvider) StreamEvents(ctx context.Context, turn Turn, emit ProviderStreamEventSink) (ProviderResult, error) {
	return legacyStreamAsEvents(ctx, turn, emit, p.Stream)
}

var _ EventStreamingProvider = (*OpenAIChatProvider)(nil)

// ─── Google Gemini provider ───────────────────────────────────────────────────

// GoogleGeminiProvider calls the Google AI Gemini API.
// API key is read from GEMINI_API_KEY (or GOOGLE_API_KEY / GOOGLE_GENERATIVE_AI_API_KEY).
// Default model: "gemini-2.0-flash".
type GoogleGeminiProvider struct {
	Model       string
	APIKey      string
	Client      *http.Client
	PromptCache *PromptCacheProfile
}

func (p *GoogleGeminiProvider) PromptCacheProfile() PromptCacheProfile {
	return promptCacheProfileOrDefault(p.PromptCache, PromptCacheProviderGemini)
}

type geminiContent struct {
	Role  string       `json:"role"`
	Parts []geminiPart `json:"parts"`
}

// geminiPart supports text, inline_data (base64 image), file_data (URL image),
// functionCall (tool request), and functionResponse (tool result).
// Fields are omitempty so the JSON output only includes the relevant shape.
type geminiPart struct {
	Text             string                  `json:"text,omitempty"`
	InlineData       *geminiInlineData       `json:"inline_data,omitempty"`
	FileData         *geminiFileData         `json:"file_data,omitempty"`
	FunctionCall     *geminiFunctionCall     `json:"functionCall,omitempty"`
	FunctionResponse *geminiFunctionResponse `json:"functionResponse,omitempty"`
}

// geminiFunctionCall represents a model-requested function call.
type geminiFunctionCall struct {
	Name string         `json:"name"`
	Args map[string]any `json:"args,omitempty"`
}

// geminiFunctionResponse carries a function execution result back to the model.
type geminiFunctionResponse struct {
	Name     string         `json:"name"`
	Response map[string]any `json:"response"`
}

type geminiInlineData struct {
	MimeType string `json:"mime_type"`
	Data     string `json:"data"` // base64
}

type geminiFileData struct {
	MimeType string `json:"mime_type,omitempty"`
	FileURI  string `json:"file_uri"`
}

type geminiRequest struct {
	SystemInstruction *geminiContent     `json:"systemInstruction,omitempty"`
	Contents          []geminiContent    `json:"contents"`
	GenerationConfig  map[string]any     `json:"generationConfig,omitempty"`
	Tools             []geminiToolBundle `json:"tools,omitempty"`
	// CachedContent references a pre-created CachedContent resource by name
	// (e.g. "cachedContents/abc123"). When set, the system instruction and
	// tools from the cached resource are used, and those fields should be
	// omitted from this request to avoid conflicts.
	CachedContent string `json:"cachedContent,omitempty"`
}

// geminiToolBundle wraps a list of function declarations for the Gemini tools field.
type geminiToolBundle struct {
	FunctionDeclarations []geminiFuncDecl `json:"functionDeclarations"`
}

type geminiFuncDecl struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Parameters  map[string]any `json:"parameters,omitempty"`
}

type geminiResponsePart struct {
	Text         string              `json:"text,omitempty"`
	Thought      bool                `json:"thought,omitempty"`
	FunctionCall *geminiFunctionCall `json:"functionCall,omitempty"`
}

type geminiResponse struct {
	Candidates []struct {
		Content struct {
			Parts []geminiResponsePart `json:"parts"`
		} `json:"content"`
	} `json:"candidates"`
	UsageMetadata *geminiUsageMetadata `json:"usageMetadata,omitempty"`
	Error         *struct {
		Message string `json:"message"`
		Code    int    `json:"code"`
	} `json:"error"`
}

// geminiUsageMetadata holds token counts from the Gemini API response.
type geminiUsageMetadata struct {
	PromptTokenCount        int64 `json:"promptTokenCount"`
	CandidatesTokenCount    int64 `json:"candidatesTokenCount"`
	TotalTokenCount         int64 `json:"totalTokenCount"`
	CachedContentTokenCount int64 `json:"cachedContentTokenCount"`
}

// toolDefsToGemini converts ToolDefinition slice to the Gemini functionDeclarations format.
func toolDefsToGemini(defs []ToolDefinition) []geminiToolBundle {
	decls := make([]geminiFuncDecl, 0, len(defs))
	for _, d := range defs {
		effective := sanitizeSchemaMap(toolInputSchemaMap(d), geminiUnsupportedSchemaKeywords())
		params, _ := geminiSchemaMap(effective).(map[string]any)
		decls = append(decls, geminiFuncDecl{
			Name:        d.Name,
			Description: d.Description,
			Parameters:  params,
		})
	}
	if len(decls) == 0 {
		return nil
	}
	return []geminiToolBundle{{FunctionDeclarations: decls}}
}

func geminiSchemaMap(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, val := range t {
			if k == "type" {
				if s, ok := val.(string); ok {
					out[k] = strings.ToUpper(s)
					continue
				}
			}
			out[k] = geminiSchemaMap(val)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, val := range t {
			out[i] = geminiSchemaMap(val)
		}
		return out
	default:
		return v
	}
}

// buildGeminiParts constructs the parts slice for a user turn.
// When images are present they appear before the text part (Gemini multi-modal format).
func buildGeminiParts(text string, images []ImageRef) []geminiPart {
	if len(images) == 0 {
		return []geminiPart{{Text: text}}
	}
	parts := make([]geminiPart, 0, len(images)+1)
	for _, img := range images {
		if img.Base64 != "" {
			mt := img.MimeType
			if mt == "" {
				mt = "image/jpeg"
			}
			parts = append(parts, geminiPart{InlineData: &geminiInlineData{MimeType: mt, Data: img.Base64}})
		} else if img.URL != "" {
			parts = append(parts, geminiPart{FileData: &geminiFileData{MimeType: img.MimeType, FileURI: img.URL}})
		}
	}
	parts = append(parts, geminiPart{Text: text})
	return parts
}

func (p *GoogleGeminiProvider) Generate(ctx context.Context, turn Turn) (ProviderResult, error) {
	chatProvider := &GeminiChatProvider{
		APIKey:      p.APIKey,
		Model:       p.Model,
		Client:      p.Client,
		PromptCache: promptCacheProfilePtr(p.PromptCacheProfile()),
	}
	return generateWithAgenticLoop(ctx, chatProvider, turn, "", "gemini")
}

// GenerateStreaming runs the full agentic loop, streaming each round's text.
func (p *GoogleGeminiProvider) GenerateStreaming(ctx context.Context, turn Turn, onChunk func(string)) (ProviderResult, error) {
	chatProvider := &GeminiChatProvider{
		APIKey:      p.APIKey,
		Model:       p.Model,
		Client:      p.Client,
		PromptCache: promptCacheProfilePtr(p.PromptCacheProfile()),
	}
	return generateWithAgenticLoopStreaming(ctx, chatProvider, turn, "", "gemini", onChunk)
}

var _ StreamingAgenticProvider = (*GoogleGeminiProvider)(nil)

// OpenAI-compatible provider descriptors live in provider_registry.go.
// NewProviderForModel constructs a Provider for the given model identifier.
//
//   - "echo"                              → EchoProvider (explicit dev/test construction)
//   - "http" / "http-default"             → HTTPProvider (METIQ_AGENT_HTTP_URL)
//   - "anthropic" / "claude-*"            → AnthropicProvider (ANTHROPIC_API_KEY or ANTHROPIC_OAUTH_TOKEN)
//   - "openai" / "gpt-*" / "o1-*" …      → OpenAIChatProvider (OPENAI_API_KEY)
//   - "gemini" / "gemini-*"              → GoogleGeminiProvider (GEMINI_API_KEY)
//   - "grok-*" / "xai"                   → OpenAIChatProvider → api.x.ai (XAI_API_KEY)
//   - "groq" / "groq/*"                  → OpenAIChatProvider → api.groq.com (GROQ_API_KEY)
//   - "mistral" / "mistral-*"            → OpenAIChatProvider → api.mistral.ai (MISTRAL_API_KEY)
//   - "together" / "together/*"          → OpenAIChatProvider → api.together.xyz (TOGETHER_API_KEY)
//   - "openrouter" / "openrouter/*"      → OpenAIChatProvider → openrouter.ai (OPENROUTER_API_KEY)
func NewProviderForModel(model string) (Provider, error) {
	norm := strings.ToLower(strings.TrimSpace(model))
	switch {
	case norm == "":
		return nil, fmt.Errorf("model is required; refusing to default to EchoProvider implicitly (use explicit model %q only for dev/test)", "echo")
	case norm == "echo":
		return EchoProvider{}, nil
	case norm == "http" || norm == "http-default":
		providerURL := strings.TrimSpace(os.Getenv("METIQ_AGENT_HTTP_URL"))
		if providerURL == "" {
			return nil, fmt.Errorf("METIQ_AGENT_HTTP_URL is required for http model")
		}
		apiKey := strings.TrimSpace(os.Getenv("METIQ_AGENT_HTTP_API_KEY"))
		if apiKey == "" && !isLocalBaseURL(providerURL) {
			return nil, fmt.Errorf("METIQ_AGENT_HTTP_API_KEY is required for non-local http model URL %q", providerURL)
		}
		return &HTTPProvider{URL: providerURL, APIKey: apiKey}, nil
	case norm == "github-copilot":
		// GitHub Copilot: OpenAI-compatible API with OAuth device-flow auth.
		tok, found, tokErr := FetchOAuthToken(context.Background(), "github-copilot")
		if tokErr != nil {
			return nil, fmt.Errorf("github-copilot OAuth token: %w", tokErr)
		}
		if strings.TrimSpace(tok) == "" {
			if found {
				return nil, fmt.Errorf("github-copilot OAuth token fetcher returned an empty token")
			}
			return nil, fmt.Errorf("github-copilot OAuth token is required")
		}
		return &OpenAIChatProvider{
			BaseURL: "https://api.githubcopilot.com",
			APIKey:  tok,
			Model:   "gpt-4o", // default Copilot model; override via ProviderOverride.Model
		}, nil
	case norm == "copilot-cli" || strings.HasPrefix(norm, "copilot-cli/"):
		// GitHub Copilot CLI SDK: connects to a local Copilot CLI server via JSON-RPC.
		// Model can be specified as "copilot-cli/gpt-4.1" or set via ProviderOverride.
		cliModel := "gpt-4.1"
		if strings.HasPrefix(norm, "copilot-cli/") {
			cliModel = strings.TrimPrefix(norm, "copilot-cli/")
		}
		return &CopilotCLIProvider{
			ChatProvider: &CopilotCLIChatProvider{
				Model:  cliModel,
				CLIURL: strings.TrimSpace(os.Getenv("COPILOT_CLI_URL")),
			},
		}, nil
	case norm == "anthropic" || strings.HasPrefix(norm, "claude-"):
		apiKey, err := requireProviderCredential("Anthropic", strings.TrimSpace(model), "", "ANTHROPIC_API_KEY", "ANTHROPIC_OAUTH_TOKEN")
		if err != nil {
			return nil, err
		}
		return &AnthropicProvider{Model: strings.TrimSpace(model), APIKey: apiKey}, nil
	case norm == "openai" || strings.HasPrefix(norm, "gpt-") || strings.HasPrefix(norm, "o1-") || strings.HasPrefix(norm, "o3-") || strings.HasPrefix(norm, "o4-"):
		apiKey, err := requireOpenAICompatibleCredential("OpenAI", strings.TrimSpace(model), "", "OPENAI_API_KEY", "https://api.openai.com/v1")
		if err != nil {
			return nil, err
		}
		return &OpenAIChatProvider{Model: strings.TrimSpace(model), APIKey: apiKey}, nil
	case norm == "gemini" || strings.HasPrefix(norm, "gemini-"):
		apiKey, err := requireProviderCredential("Gemini", strings.TrimSpace(model), "", "GEMINI_API_KEY", "GOOGLE_API_KEY", "GOOGLE_GENERATIVE_AI_API_KEY")
		if err != nil {
			return nil, err
		}
		return &GoogleGeminiProvider{Model: strings.TrimSpace(model), APIKey: apiKey}, nil
	case norm == "cohere" || strings.HasPrefix(norm, "command-"):
		apiKey, err := requireProviderCredential("Cohere", strings.TrimSpace(model), "", "COHERE_API_KEY")
		if err != nil {
			return nil, err
		}
		return &CohereProvider{Model: strings.TrimSpace(model), APIKey: apiKey}, nil
	}
	// OpenAI-compatible providers by registry descriptor prefix/alias.
	if provider, matched, err := DefaultProviderRegistry().Build(model, ProviderOverride{}); matched {
		return provider, err
	}
	// Provide a targeted hint for local model files (.gguf, .bin, etc.).
	if strings.HasSuffix(norm, ".gguf") || strings.HasSuffix(norm, ".bin") {
		return nil, fmt.Errorf("unsupported model %q — local model files require a provider config entry with base_url (e.g. ollama/%s or add [providers.my-local] with base_url)", model, model)
	}
	return nil, fmt.Errorf("unsupported model %q — try: echo, claude-*, gpt-*, gemini-*, grok-*, groq/*, mistral-*, together/*, openrouter/*, cohere/command-*, ollama/*, lmstudio/*, or http; for custom servers add a provider with base_url", model)
}

// ─── Cohere provider ──────────────────────────────────────────────────────────

// CohereProvider implements Provider using the Cohere Chat API v2.
// Docs: https://docs.cohere.com/reference/chat
// Reads COHERE_API_KEY from the environment at call time.
type CohereProvider struct {
	Model  string
	APIKey string
}

type cohereMessage struct {
	Role    string `json:"role"`    // "user" | "assistant"
	Content string `json:"content"` // plain text
}

type cohereRequest struct {
	Model    string          `json:"model"`
	Messages []cohereMessage `json:"messages"`
	Preamble string          `json:"preamble,omitempty"` // system prompt equivalent
	Stream   bool            `json:"stream"`
}

type cohereResponse struct {
	Message struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	} `json:"message"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

func (p *CohereProvider) Generate(ctx context.Context, turn Turn) (ProviderResult, error) {
	apiKey := strings.TrimSpace(p.APIKey)
	if apiKey == "" {
		apiKey = strings.TrimSpace(os.Getenv("COHERE_API_KEY"))
	}
	if apiKey == "" {
		return ProviderResult{}, fmt.Errorf("COHERE_API_KEY is not set")
	}
	model := strings.TrimSpace(p.Model)
	if model == "" || model == "cohere" {
		model = "command-r-plus"
	}

	req := cohereRequest{
		Model:  model,
		Stream: false,
		Messages: []cohereMessage{
			{Role: "user", Content: strings.TrimSpace(turn.UserText)},
		},
	}
	if preamble := buildPromptAssembly("", turn.StaticSystemPrompt, turn.Context).Combined(); preamble != "" {
		req.Preamble = preamble
	}

	body, err := json.Marshal(req)
	if err != nil {
		return ProviderResult{}, err
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost,
		"https://api.cohere.com/v2/chat", bytes.NewReader(body))
	if err != nil {
		return ProviderResult{}, err
	}
	httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json")

	client := &http.Client{Timeout: 60 * time.Second}
	resp, err := client.Do(httpReq)
	if err != nil {
		return ProviderResult{}, fmt.Errorf("call Cohere API: %w", err)
	}
	defer resp.Body.Close()

	var cohereResp cohereResponse
	if err := json.NewDecoder(resp.Body).Decode(&cohereResp); err != nil {
		return ProviderResult{}, fmt.Errorf("decode Cohere response: %w", err)
	}
	if cohereResp.Error != nil {
		return ProviderResult{}, fmt.Errorf("Cohere API error: %s", cohereResp.Error.Message)
	}
	if resp.StatusCode >= 300 {
		return ProviderResult{}, fmt.Errorf("Cohere API HTTP %d", resp.StatusCode)
	}

	var sb strings.Builder
	for _, block := range cohereResp.Message.Content {
		if block.Type == "text" {
			sb.WriteString(block.Text)
		}
	}
	text := strings.TrimSpace(sb.String())
	if text == "" {
		return ProviderResult{}, fmt.Errorf("Cohere API returned empty response")
	}
	return ProviderResult{Text: text}, nil
}

// BuildRuntimeForModel constructs a Runtime for the given model identifier.
// tools may be nil (tool calls will error gracefully).
func BuildRuntimeForModel(model string, tools ToolExecutor) (Runtime, error) {
	p, err := NewProviderForModel(model)
	if err != nil {
		return nil, err
	}
	return NewProviderRuntime(p, tools)
}

// ProviderOverride carries explicit credentials from the providers config section.
// Either BaseURL or APIKey (or both) can override the env-based defaults.
type ProviderOverride struct {
	BaseURL      string
	APIKey       string
	Model        string
	SystemPrompt string // injected as system context for every turn
	PromptCache  *modelconfig.ProviderPromptCacheConfig
	// KeyRing defers credential selection until each provider request. It is
	// intentionally not serialized and supersedes APIKey when non-empty.
	KeyRing *KeyRing
}

func resolvePromptCacheProfileValue(providerClass PromptCacheProviderClass, cfg *modelconfig.ProviderPromptCacheConfig) (PromptCacheProfile, error) {
	return ResolvePromptCacheProfile(providerClass, cfg)
}

// BuildProviderWithOverride constructs a Provider using explicit provider
// credentials from the providers[] config section, falling back to env vars
// when fields are empty.
func BuildProviderWithOverride(model string, override ProviderOverride) (Provider, error) {
	if override.KeyRing != nil && override.KeyRing.Len() > 0 {
		ring := override.KeyRing
		base := override
		base.KeyRing = nil
		rotating, err := NewRotatingProvider(ring, func(apiKey string) (Provider, error) {
			attempt := base
			attempt.APIKey = apiKey
			return BuildProviderWithOverride(model, attempt)
		})
		if err != nil {
			return nil, err
		}
		rotating.calibrationRoute = model + "\x00" + base.Model + "\x00" + base.BaseURL
		return rotating, nil
	}
	overrideBaseURL := strings.TrimSpace(override.BaseURL)
	overrideAPIKey := strings.TrimSpace(override.APIKey)

	// If no override is specified, delegate to the standard env-based builder.
	if overrideBaseURL == "" && overrideAPIKey == "" && strings.TrimSpace(override.Model) == "" && strings.TrimSpace(override.SystemPrompt) == "" && override.PromptCache == nil {
		return NewProviderForModel(model)
	}

	effectiveModel := strings.TrimSpace(model)
	if effectiveModel == "" {
		effectiveModel = strings.TrimSpace(override.Model)
	}
	norm := strings.ToLower(effectiveModel)

	if norm == "echo" {
		if _, err := ResolvePromptCacheProfile(PromptCacheProviderUnsupported, override.PromptCache); err != nil {
			return nil, err
		}
		return EchoProvider{}, nil
	}

	// GitHub Copilot OAuth: detect via base URL or model prefix.
	isGHCopilot := strings.Contains(strings.ToLower(overrideBaseURL), "githubcopilot.com") || norm == "github-copilot"
	if isGHCopilot {
		apiKey := overrideAPIKey
		if apiKey == "" {
			tok, found, tokErr := FetchOAuthToken(context.Background(), "github-copilot")
			if tokErr != nil {
				return nil, fmt.Errorf("github-copilot OAuth token: %w", tokErr)
			}
			if found {
				apiKey = strings.TrimSpace(tok)
			}
		}
		if apiKey == "" {
			return nil, fmt.Errorf("github-copilot OAuth token is required for hosted model %q", effectiveModel)
		}
		baseURL := overrideBaseURL
		if baseURL == "" {
			baseURL = "https://api.githubcopilot.com"
		}
		profile, err := resolvePromptCacheProfileValue(PromptCacheProviderOpenAICompatible, override.PromptCache)
		if err != nil {
			return nil, err
		}
		return &OpenAIChatProvider{BaseURL: baseURL, APIKey: apiKey, Model: effectiveModel, PromptCache: promptCacheProfilePtr(profile)}, nil
	}

	// Anthropic (claude-* models).
	if norm == "anthropic" || strings.HasPrefix(norm, "claude-") {
		apiKey, err := requireProviderCredential("Anthropic", effectiveModel, overrideAPIKey, "ANTHROPIC_API_KEY", "ANTHROPIC_OAUTH_TOKEN")
		if err != nil {
			return nil, err
		}
		profile, err := resolvePromptCacheProfileValue(PromptCacheProviderAnthropic, override.PromptCache)
		if err != nil {
			return nil, err
		}
		return &AnthropicProvider{Model: effectiveModel, APIKey: apiKey, SystemPrompt: override.SystemPrompt, PromptCache: promptCacheProfilePtr(profile)}, nil
	}

	// Google Gemini.
	if norm == "gemini" || strings.HasPrefix(norm, "gemini-") {
		apiKey, err := requireProviderCredential("Gemini", effectiveModel, overrideAPIKey, "GEMINI_API_KEY", "GOOGLE_API_KEY", "GOOGLE_GENERATIVE_AI_API_KEY")
		if err != nil {
			return nil, err
		}
		profile, err := resolvePromptCacheProfileValue(PromptCacheProviderGemini, override.PromptCache)
		if err != nil {
			return nil, err
		}
		return &GoogleGeminiProvider{Model: effectiveModel, APIKey: apiKey, PromptCache: promptCacheProfilePtr(profile)}, nil
	}

	// Cohere.
	if norm == "cohere" || strings.HasPrefix(norm, "command-") {
		apiKey, err := requireProviderCredential("Cohere", effectiveModel, overrideAPIKey, "COHERE_API_KEY")
		if err != nil {
			return nil, err
		}
		if _, err := ResolvePromptCacheProfile(PromptCacheProviderUnsupported, override.PromptCache); err != nil {
			return nil, err
		}
		return &CohereProvider{Model: effectiveModel, APIKey: apiKey}, nil
	}

	// OpenAI and OpenAI-compatible providers.
	// If an explicit base URL is provided in the override, use it; otherwise
	// look up the default base URL from the model prefix table.
	isOpenAIClass := norm == "openai" || strings.HasPrefix(norm, "gpt-") ||
		strings.HasPrefix(norm, "o1-") || strings.HasPrefix(norm, "o3-") || strings.HasPrefix(norm, "o4-")

	compatDesc, compatMatched := DefaultProviderRegistry().Match(norm)
	if compatMatched {
		return compatDesc.Factory(effectiveModel, override)
	}
	if isOpenAIClass {
		baseURL := overrideBaseURL
		if baseURL == "" {
			baseURL = "https://api.openai.com/v1"
		}
		apiKey, err := requireOpenAICompatibleCredential("OpenAI", effectiveModel, overrideAPIKey, "OPENAI_API_KEY", baseURL)
		if err != nil {
			return nil, err
		}
		profile, err := resolvePromptCacheProfileValue(PromptCacheProviderOpenAICompatible, override.PromptCache)
		if err != nil {
			return nil, err
		}
		return &OpenAIChatProvider{BaseURL: baseURL, APIKey: apiKey, Model: effectiveModel, PromptCache: promptCacheProfilePtr(profile)}, nil
	}

	// An explicit OpenAI-compatible base URL with no recognized hosted model is a
	// custom endpoint.  Permit credentialless use only for local endpoints.
	if overrideBaseURL != "" {
		apiKey, err := requireOpenAICompatibleCredential("custom OpenAI-compatible provider", effectiveModel, overrideAPIKey, "", overrideBaseURL)
		if err != nil {
			return nil, err
		}
		profile, err := resolvePromptCacheProfileValue(PromptCacheProviderOpenAICompatible, override.PromptCache)
		if err != nil {
			return nil, err
		}
		return &OpenAIChatProvider{BaseURL: overrideBaseURL, APIKey: apiKey, Model: effectiveModel, PromptCache: promptCacheProfilePtr(profile)}, nil
	}

	// Generic HTTP-compatible endpoint (Ollama, custom servers, etc.)
	baseURL := overrideBaseURL
	if baseURL == "" {
		baseURL = strings.TrimSpace(os.Getenv("METIQ_AGENT_HTTP_URL"))
	}
	if baseURL == "" {
		return nil, fmt.Errorf("provider base_url is required (set in providers config or METIQ_AGENT_HTTP_URL)")
	}
	apiKey := overrideAPIKey
	if apiKey == "" {
		apiKey = strings.TrimSpace(os.Getenv("METIQ_AGENT_HTTP_API_KEY"))
	}
	if apiKey == "" && !isLocalBaseURL(baseURL) {
		return nil, fmt.Errorf("provider api_key is required for non-local provider base_url %q", baseURL)
	}
	if _, err := ResolvePromptCacheProfile(PromptCacheProviderUnsupported, override.PromptCache); err != nil {
		return nil, err
	}
	return &HTTPProvider{URL: baseURL, APIKey: apiKey}, nil
}

// BuildRuntimeWithOverride constructs a Runtime using explicit provider credentials
// from the providers[] config section, falling back to env vars when fields are empty.
// This enables OpenClaw-compatible provider configuration via config file.
func BuildRuntimeWithOverride(model string, override ProviderOverride, tools ToolExecutor) (Runtime, error) {
	provider, err := BuildProviderWithOverride(model, override)
	if err != nil {
		return nil, err
	}
	return NewProviderRuntime(provider, tools)
}
