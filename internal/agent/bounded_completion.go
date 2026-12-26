package agent

import (
	"context"
	"encoding/json"
	"net/http"
)

// SingleCompletionFromRuntime extracts the primary provider's bounded chat
// adapter, not its session, fallback, routing or agentic tool loop. Adapters
// that cannot enforce a single request and a native token cap are not used.
func SingleCompletionFromRuntime(rt Runtime) ChatProvider {
	for {
		wrapped, ok := rt.(interface{ Unwrap() Runtime })
		if !ok {
			break
		}
		rt = wrapped.Unwrap()
	}
	runtime, ok := rt.(*ProviderRuntime)
	if !ok {
		return nil
	}
	return singleCompletionProvider(runtime.provider)
}

func singleCompletionProvider(p Provider) ChatProvider {
	switch v := p.(type) {
	case *RoutedProvider:
		return singleCompletionProvider(v.primary)
	case *FallbackChainProvider:
		if v.chain != nil && len(v.chain.candidates) > 0 {
			return isolatedChatCompletion(v.chain.candidates[0].Provider)
		}
		return nil
	case *OpenAIChatProvider:
		return isolatedChatCompletion(v.chatProvider(Turn{}))
	case *AnthropicProvider:
		if _, _, oauth := ParseAnthropicOAuthCredential(v.APIKey); oauth {
			return nil
		}
		return NewAnthropicChatProvider(v.APIKey, WithModel(v.Model), WithHTTPClient(singleCompletionHTTPClient(v.Client)))
	case *GoogleGeminiProvider:
		return isolatedChatCompletion(&GeminiChatProvider{Model: v.Model, APIKey: v.APIKey, Client: v.Client})
	default:
		return nil
	}
}

func isolatedChatCompletion(p ChatProvider) ChatProvider {
	disabled := disabledPromptCacheProfile()
	switch v := p.(type) {
	case *OpenAIChatProviderChat:
		c := *v
		c.Client = singleCompletionHTTPClient(v.Client)
		c.Store = false
		c.PromptCache = &disabled
		return &c
	case *GeminiChatProvider:
		c := *v
		c.Client = singleCompletionHTTPClient(v.Client)
		c.PromptCache = &disabled
		return &c
	}
	return nil
}

func singleCompletionHTTPClient(client *http.Client) *http.Client {
	var c http.Client
	if client != nil {
		c = *client
	}
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &c
}

// SingleCompletion invokes one bounded, tool-free provider request.
func SingleCompletion(ctx context.Context, p ChatProvider, content string, n int, format *ResponseFormatConfig) (*LLMResponse, error) {
	if _, anthropic := p.(*AnthropicChatProvider); anthropic && format != nil {
		// The generic Anthropic adapter implements response formats with a
		// synthetic tool. This lane must not declare any tools, even synthetic.
		schema, err := json.Marshal(format.Schema)
		if err != nil {
			return nil, err
		}
		content += "\nReturn only JSON satisfying this schema: " + string(schema)
		format = nil
	}
	return p.Chat(ctx, []LLMMessage{{Role: "user", Content: content}}, nil, ChatOptions{MaxTokens: n, ResponseFormat: format, setupProbe: true})
}
