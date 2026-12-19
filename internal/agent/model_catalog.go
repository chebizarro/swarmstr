package agent

import (
	"encoding/json"
	"fmt"
	"strings"
)

type ModelCompatibility struct {
	RequiresMistralToolIDs bool `json:"requires_mistral_tool_ids,omitempty"`
	SupportsResponsesAPI   bool `json:"supports_responses_api,omitempty"`
	SupportsThinking       bool `json:"supports_thinking,omitempty"`
}
type CatalogModelRow struct {
	ID, ProviderID, Name string
	Aliases              []string
	ContextWindowTokens  int
	Capabilities         ProviderCapabilities
	Compatibility        ModelCompatibility
}

var builtinModelCatalogRows = []CatalogModelRow{
	{ID: "mistral-large-latest", ProviderID: "mistral", Name: "Mistral Large", Aliases: []string{"mistral-large"}, ContextWindowTokens: 128000, Capabilities: ProviderCapabilities{SupportsTools: true, SupportsStreaming: true, ContextWindowTokens: 128000, InputModalities: "text", OutputModalities: "text", Transport: "mistral-sse", TokenAccounting: "provider_usage"}, Compatibility: ModelCompatibility{RequiresMistralToolIDs: true}},
	{ID: "kimi-k2-0711-preview", ProviderID: "moonshot", Name: "Kimi K2", Aliases: []string{"kimi-k2", "moonshot/kimi-k2"}, ContextWindowTokens: 128000, Capabilities: ProviderCapabilities{SupportsTools: true, SupportsStreaming: true, SupportsThinking: true, ContextWindowTokens: 128000, InputModalities: "text", OutputModalities: "text", Transport: "openai-chat-sse", TokenAccounting: "provider_usage"}, Compatibility: ModelCompatibility{SupportsThinking: true}},
	{ID: "gpt-4.1", ProviderID: "openai-responses", Name: "GPT-4.1", Aliases: []string{"openai-responses/gpt-4.1", "responses/gpt-4.1"}, ContextWindowTokens: 1047576, Capabilities: ProviderCapabilities{SupportsTools: true, SupportsStreaming: true, SupportsVision: true, SupportsThinking: true, ContextWindowTokens: 1047576, InputModalities: "text,image", OutputModalities: "text", Transport: "responses-auto", TokenAccounting: "provider_usage", SupportsWebSocket: true, SupportsContinuation: true}, Compatibility: ModelCompatibility{SupportsResponsesAPI: true, SupportsThinking: true}},
	{ID: "gpt-4.1", ProviderID: "azure-responses", Name: "Azure GPT-4.1", Aliases: []string{"azure/gpt-4.1", "azure-responses/gpt-4.1"}, ContextWindowTokens: 1047576, Capabilities: ProviderCapabilities{SupportsTools: true, SupportsStreaming: true, SupportsVision: true, SupportsThinking: true, SupportsContinuation: true, ContextWindowTokens: 1047576, InputModalities: "text,image", OutputModalities: "text", Transport: "responses-sse", TokenAccounting: "provider_usage"}, Compatibility: ModelCompatibility{SupportsResponsesAPI: true, SupportsThinking: true}},
	{ID: "gemini-2.5-flash", ProviderID: "vertex", Name: "Vertex Gemini 2.5 Flash", Aliases: []string{"vertex/gemini-2.5-flash"}, ContextWindowTokens: 1000000, Capabilities: ProviderCapabilities{SupportsTools: true, SupportsStreaming: true, SupportsVision: true, SupportsThinking: true, ContextWindowTokens: 1000000, InputModalities: "text,image", OutputModalities: "text", Transport: "vertex-sse", TokenAccounting: "provider_usage"}},
	{ID: "deepseek-v4-flash", ProviderID: "deepseek", Name: "DeepSeek V4 Flash", Aliases: []string{"deepseek/deepseek-v4-flash"}, ContextWindowTokens: 128000, Capabilities: ProviderCapabilities{SupportsTools: true, SupportsStreaming: true, SupportsThinking: true, ContextWindowTokens: 128000, InputModalities: "text", OutputModalities: "text", Transport: "openai-chat-sse", TokenAccounting: "provider_usage"}, Compatibility: ModelCompatibility{SupportsThinking: true}},
	{ID: "deepseek-chat", ProviderID: "deepseek", Name: "DeepSeek Chat", Aliases: []string{"deepseek/deepseek-chat"}, ContextWindowTokens: 128000, Capabilities: ProviderCapabilities{SupportsTools: true, SupportsStreaming: true, ContextWindowTokens: 128000, InputModalities: "text", OutputModalities: "text", Transport: "openai-chat-sse", TokenAccounting: "provider_usage"}},
	{ID: "glm-5.2", ProviderID: "zai", Name: "GLM 5.2", Aliases: []string{"zai/glm-5.2", "glm/glm-5.2"}, ContextWindowTokens: 202752, Capabilities: ProviderCapabilities{SupportsTools: true, SupportsStreaming: true, SupportsThinking: true, ContextWindowTokens: 202752, InputModalities: "text", OutputModalities: "text", Transport: "openai-chat-sse", TokenAccounting: "provider_usage"}, Compatibility: ModelCompatibility{SupportsThinking: true}},
	{ID: "glm-5.3", ProviderID: "zai", Name: "GLM 5.3 Coding", Aliases: []string{"zai/glm-5.3"}, ContextWindowTokens: 202752, Capabilities: ProviderCapabilities{SupportsTools: true, SupportsStreaming: true, SupportsThinking: true, ContextWindowTokens: 202752, InputModalities: "text", OutputModalities: "text", Transport: "openai-chat-sse", TokenAccounting: "provider_usage"}, Compatibility: ModelCompatibility{SupportsThinking: true}},
	{ID: "qwen3.7-plus", ProviderID: "qwen", Name: "Qwen 3.7 Plus", Aliases: []string{"qwen/qwen3.7-plus"}, ContextWindowTokens: 262144, Capabilities: ProviderCapabilities{SupportsTools: true, SupportsStreaming: true, SupportsVision: true, SupportsThinking: true, ContextWindowTokens: 262144, InputModalities: "text,image,video", OutputModalities: "text", Transport: "openai-chat-sse", TokenAccounting: "provider_usage"}, Compatibility: ModelCompatibility{SupportsThinking: true}},
	{ID: "qwen3.6-plus", ProviderID: "qwen", Name: "Qwen 3.6 Plus", Aliases: []string{"qwen/qwen3.6-plus"}, ContextWindowTokens: 262144, Capabilities: ProviderCapabilities{SupportsTools: true, SupportsStreaming: true, SupportsVision: true, SupportsThinking: true, ContextWindowTokens: 262144, InputModalities: "text,image,video", OutputModalities: "text", Transport: "openai-chat-sse", TokenAccounting: "provider_usage"}, Compatibility: ModelCompatibility{SupportsThinking: true}},
	{ID: "gpt-oss-120b", ProviderID: "cerebras", Name: "GPT OSS 120B", Aliases: []string{"cerebras/gpt-oss-120b"}, ContextWindowTokens: 131072, Capabilities: ProviderCapabilities{SupportsTools: true, SupportsStreaming: true, SupportsThinking: true, ContextWindowTokens: 131072, InputModalities: "text", OutputModalities: "text", Transport: "openai-chat-sse", TokenAccounting: "provider_usage"}, Compatibility: ModelCompatibility{SupportsThinking: true}},
	{ID: "gemma-4-31b", ProviderID: "cerebras", Name: "Gemma 4 31B", Aliases: []string{"cerebras/gemma-4-31b"}, ContextWindowTokens: 131072, Capabilities: ProviderCapabilities{SupportsTools: true, SupportsStreaming: true, SupportsVision: true, ContextWindowTokens: 131072, InputModalities: "text,image", OutputModalities: "text", Transport: "openai-chat-sse", TokenAccounting: "provider_usage"}},
	{ID: "command-a-plus-05-2026", ProviderID: "cohere", Name: "Command A Plus", Aliases: []string{"cohere/command-a-plus-05-2026"}, ContextWindowTokens: 128000, Capabilities: ProviderCapabilities{SupportsTools: true, SupportsStreaming: true, ContextWindowTokens: 128000, InputModalities: "text", OutputModalities: "text", Transport: "openai-chat-sse", TokenAccounting: "provider_usage"}},
	{ID: "anthropic/claude-opus-4.6", ProviderID: "vercel-ai-gateway", Name: "Claude Opus 4.6 via Vercel", Aliases: []string{"vercel-ai-gateway/anthropic/claude-opus-4.6"}, ContextWindowTokens: 200000, Capabilities: ProviderCapabilities{SupportsTools: true, SupportsStreaming: true, SupportsVision: true, SupportsThinking: true, ContextWindowTokens: 200000, InputModalities: "text,image", OutputModalities: "text", Transport: "openai-chat-sse", TokenAccounting: "provider_usage"}, Compatibility: ModelCompatibility{SupportsThinking: true}},
	{ID: "moonshotai/kimi-k2.6", ProviderID: "vercel-ai-gateway", Name: "Kimi K2.6 via Vercel", Aliases: []string{"vercel-ai-gateway/moonshotai/kimi-k2.6"}, ContextWindowTokens: 262144, Capabilities: ProviderCapabilities{SupportsTools: true, SupportsStreaming: true, SupportsThinking: true, ContextWindowTokens: 262144, InputModalities: "text", OutputModalities: "text", Transport: "openai-chat-sse", TokenAccounting: "provider_usage"}, Compatibility: ModelCompatibility{SupportsThinking: true}},
}

// API-specific allowlist: model branding alone does not verify a wire contract.
var reasoningCatalog = func() map[string]map[string]reasoningModel {
	fixed := reasoningModel{minBudget: 1024, maxBudget: 32768, budgets: map[string]int{"minimal": 1024, "low": 2048, "medium": 8192, "high": 16384, "xhigh": 24576, "max": 32768}}
	opus := reasoningModel{adaptive: true, efforts: map[string]string{"low": "low", "medium": "medium", "high": "high", "max": "max"}}
	sonnet := reasoningModel{adaptive: true, efforts: map[string]string{"low": "low", "medium": "medium", "high": "high"}}
	gpt52 := reasoningModel{efforts: map[string]string{"off": "none", "low": "low", "medium": "medium", "high": "high", "xhigh": "xhigh"}}
	openai := map[string]reasoningModel{"gpt-5.2": gpt52, "gpt-5.2-2025-12-11": gpt52}
	flash := reasoningModel{maxBudget: 24576, budgets: map[string]int{"off": 0, "minimal": 512, "low": 1024, "medium": 8192, "high": 16384, "xhigh": 20480, "max": 24576}}
	return map[string]map[string]reasoningModel{
		"anthropic":   {"claude-sonnet-4-20250514": fixed, "claude-sonnet-4-5": fixed, "claude-sonnet-4-5-20250929": fixed, "claude-sonnet-4-6": sonnet, "claude-opus-4-6": opus},
		"openai-chat": openai, "openai-responses": openai,
		"gemini": {"gemini-2.5-flash": flash},
	}
}()

func normalizeModelRef(ref string) (providerID, modelID string) {
	s := strings.TrimSpace(ref)
	low := strings.ToLower(s)
	if strings.HasPrefix(low, "kimi/") || strings.HasPrefix(low, "moonshot/") || strings.HasPrefix(low, "kimicode/") {
		return "moonshot", normalizeKimiModelID(s)
	}
	if i := strings.Index(s, "/"); i > 0 {
		return strings.ToLower(s[:i]), s[i+1:]
	}
	return "", s
}
func resolveCatalogModelRef(ref string) (CatalogModelRow, bool) {
	p, m := normalizeModelRef(ref)
	for _, r := range builtinModelCatalogRows {
		if (p == "" || p == r.ProviderID) && strings.EqualFold(m, r.ID) {
			return r, true
		}
		for _, a := range r.Aliases {
			ap, am := normalizeModelRef(a)
			if strings.EqualFold(ref, a) || ((p == "" || p == ap) && strings.EqualFold(m, am)) {
				return r, true
			}
		}
	}
	return CatalogModelRow{}, false
}
func catalogRowsForProvider(providerID string, caps ProviderCapabilities) []ModelInfo {
	var out []ModelInfo
	for _, r := range builtinModelCatalogRows {
		if r.ProviderID != providerID {
			continue
		}
		c := r.Capabilities
		if c == (ProviderCapabilities{}) {
			c = caps
		}
		out = append(out, ModelInfo{ID: r.ID, Name: r.Name, ProviderID: r.ProviderID, ContextWindowTokens: r.ContextWindowTokens, Capabilities: c, Metadata: map[string]any{"aliases": r.Aliases, "compatibility": r.Compatibility}})
	}
	return out
}

func toolsToGenericOpenAI(defs []ToolDefinition) []map[string]any {
	out := make([]map[string]any, 0, len(defs))
	for _, d := range defs {
		out = append(out, map[string]any{"type": "function", "function": map[string]any{"name": d.Name, "description": d.Description, "parameters": toolInputSchemaMap(d)}})
	}
	return out
}
func toolsToResponses(defs []ToolDefinition) []map[string]any {
	out := make([]map[string]any, 0, len(defs))
	for _, d := range defs {
		out = append(out, map[string]any{"type": "function", "name": d.Name, "description": d.Description, "parameters": toolInputSchemaMap(d)})
	}
	return out
}

func parseGenericChatCompletion(body []byte) (*LLMResponse, error) {
	var r struct {
		Choices []struct {
			Message struct {
				Content   string `json:"content"`
				ToolCalls []struct {
					ID       string `json:"id"`
					Type     string `json:"type"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage struct {
			PromptTokens       int64 `json:"prompt_tokens"`
			CompletionTokens   int64 `json:"completion_tokens"`
			PromptTokenDetails struct {
				CachedTokens int64 `json:"cached_tokens"`
			} `json:"prompt_tokens_details"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, err
	}
	if len(r.Choices) == 0 {
		return &LLMResponse{}, nil
	}
	ch := r.Choices[0]
	var tcs []ToolCall
	for _, tc := range ch.Message.ToolCalls {
		var args map[string]any
		_ = json.Unmarshal([]byte(tc.Function.Arguments), &args)
		tcs = append(tcs, ToolCall{ID: tc.ID, Name: tc.Function.Name, Args: args})
	}
	return &LLMResponse{Content: strings.TrimSpace(ch.Message.Content), ToolCalls: tcs, Usage: ProviderUsage{InputTokens: r.Usage.PromptTokens, OutputTokens: r.Usage.CompletionTokens, CacheReadTokens: r.Usage.PromptTokenDetails.CachedTokens}, NeedsToolResults: ch.FinishReason == "tool_calls"}, nil
}
func parseResponsesAPI(body []byte) (*LLMResponse, error) {
	var r struct {
		OutputText string `json:"output_text"`
		Output     []struct {
			Type      string `json:"type"`
			Name      string `json:"name"`
			CallID    string `json:"call_id"`
			ID        string `json:"id"`
			Arguments string `json:"arguments"`
			Content   []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"output"`
		Usage responsesUsage `json:"usage"`
	}
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, err
	}
	content := r.OutputText
	var tcs []ToolCall
	for _, o := range r.Output {
		if o.Type == "message" && content == "" {
			for _, part := range o.Content {
				if part.Type == "output_text" || part.Type == "text" {
					content += part.Text
				}
			}
		}
		if o.Type == "function_call" {
			args := map[string]any{}
			if strings.TrimSpace(o.Arguments) != "" {
				if err := json.Unmarshal([]byte(o.Arguments), &args); err != nil {
					return nil, fmt.Errorf("responses tool %q arguments: %w", o.Name, err)
				}
			}
			tcs = append(tcs, ToolCall{ID: firstNonEmptyString(o.CallID, o.ID), Name: o.Name, Args: args})
		}
	}
	return &LLMResponse{Content: strings.TrimSpace(content), ToolCalls: tcs, NeedsToolResults: len(tcs) > 0, Usage: providerUsageFromResponses(r.Usage)}, nil
}
func parseGeminiLikeResponse(body []byte) (*LLMResponse, error) {
	var r geminiResponse
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, err
	}
	if len(r.Candidates) == 0 {
		return &LLMResponse{}, nil
	}
	var content string
	var tcs []ToolCall
	for _, p := range r.Candidates[0].Content.Parts {
		content += p.Text
		if p.FunctionCall.Name != "" {
			tcs = append(tcs, ToolCall{Name: p.FunctionCall.Name, Args: p.FunctionCall.Args})
		}
	}
	return &LLMResponse{Content: strings.TrimSpace(content), ToolCalls: tcs, NeedsToolResults: len(tcs) > 0, Usage: ProviderUsage{InputTokens: r.UsageMetadata.PromptTokenCount, OutputTokens: r.UsageMetadata.CandidatesTokenCount}}, nil
}
