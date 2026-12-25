package agent

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strings"
)

// ErrSetupProbeUnsupported means the configured adapter cannot perform a
// bounded, one-shot non-tool completion. Presence is not evidence of access.
var ErrSetupProbeUnsupported = errors.New("provider does not support a setup completion")

// BuildSetupProbe uses the normal model adapter selection, but does not use key
// rotation, OAuth refresh, routing, retries or the agentic loop.
func BuildSetupProbe(model string, override ProviderOverride) (ChatProvider, error) {
	override.KeyRing = nil
	override.SystemPrompt = ""
	override.PromptCache = nil
	if strings.TrimSpace(override.APIKey) == "" {
		return nil, ErrSetupProbeUnsupported
	}
	p, err := BuildProviderWithOverride(model, override)
	if err != nil {
		return nil, err
	}
	noRedirect := func(client *http.Client) *http.Client {
		var out http.Client
		if client != nil {
			out = *client
		}
		out.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		return &out
	}
	switch p := p.(type) {
	case *OpenAIChatProvider:
		cp := p.chatProvider(Turn{})
		cp.Client = noRedirect(cp.Client)
		cp.Store = false
		cp.PromptCache = nil
		return cp, nil
	case *AnthropicProvider:
		if _, _, oauth := ParseAnthropicOAuthCredential(p.APIKey); oauth {
			return nil, ErrSetupProbeUnsupported
		}
		return NewAnthropicChatProvider(p.APIKey, WithModel(p.Model), WithHTTPClient(noRedirect(nil))), nil
	case *GoogleGeminiProvider:
		return &GeminiChatProvider{Model: p.Model, APIKey: p.APIKey, Client: noRedirect(p.Client)}, nil
	default:
		return nil, ErrSetupProbeUnsupported
	}
}

// RunSetupProbe sends only the built-in probe message. Neither provider text
// nor provider errors are returned to the caller. An empty or tool response
// is not a successful completion.
func RunSetupProbe(ctx context.Context, p ChatProvider) string {
	if ctx.Err() != nil {
		return SetupProbeFailureCode(ctx.Err())
	}
	response, err := p.Chat(ctx, []LLMMessage{{Role: "user", Content: "Reply with OK."}}, nil,
		ChatOptions{MaxTokens: 16, setupProbe: true})
	if ctx.Err() != nil {
		return SetupProbeFailureCode(ctx.Err())
	}
	if err != nil {
		return SetupProbeFailureCode(err)
	}
	if response == nil || response.NeedsToolResults || len(response.ToolCalls) != 0 || strings.TrimSpace(response.Content) == "" {
		return "model"
	}
	return ""
}

// SetupProbeFailureCode projects errors to the closed wire vocabulary.
func SetupProbeFailureCode(err error) string {
	if errors.Is(err, context.Canceled) {
		return "cancelled"
	}
	if errors.Is(err, ErrSetupProbeUnsupported) {
		return "unsupported"
	}
	var network net.Error
	if errors.Is(err, context.DeadlineExceeded) || errors.As(err, &network) {
		return "network"
	}
	switch FailoverReason(err) {
	case "auth":
		return "auth"
	case "rate_limit", "billing":
		return "quota"
	case "timeout", "overloaded":
		return "network"
	default:
		return "model"
	}
}
