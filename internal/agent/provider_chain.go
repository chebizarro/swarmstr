package agent

import (
	"context"
	"fmt"
	"log"
	"strings"

	"metiq/internal/modelconfig"
)

// ─── Provider-level FallbackChain and ModelRouter wrappers ────────────────────
//
// These allow main.go to build a Provider that internally uses a FallbackChain
// and/or ModelRouter, while presenting the standard Provider.Generate() API.

// BuildChatProviderForModel creates a ChatProvider for the given model string
// and optional credentials. This is the bridge between model names and the
// ChatProvider interface used by the agentic loop and FallbackChain.
func BuildChatProviderForModel(model string, apiKey string, baseURL string, promptCache *modelconfig.ProviderPromptCacheConfig) (ChatProvider, error) {
	norm := strings.ToLower(strings.TrimSpace(model))

	switch {
	case norm == "anthropic" || strings.HasPrefix(norm, "claude-"):
		credential, err := requireProviderCredential("Anthropic", model, apiKey, "ANTHROPIC_API_KEY", "ANTHROPIC_OAUTH_TOKEN")
		if err != nil {
			return nil, err
		}
		profile, err := resolvePromptCacheProfileValue(PromptCacheProviderAnthropic, promptCache)
		if err != nil {
			return nil, err
		}
		anthropicOpts := []AnthropicChatOption{
			WithModel(model),
			WithAnthropicPromptCacheProfile(profile),
		}
		if access, refresh, isOAuth := ParseAnthropicOAuthCredential(credential); isOAuth {
			p := &AnthropicProvider{}
			return newScopedAnthropicOAuth(access, func(ctx context.Context) (string, error) {
				return p.resolveOAuthToken(ctx, access, refresh)
			}, anthropicOpts...), nil
		}
		return NewAnthropicChatProvider(credential, anthropicOpts...), nil

	case norm == "gemini" || strings.HasPrefix(norm, "gemini-"):
		credential, err := requireProviderCredential("Gemini", model, apiKey, "GEMINI_API_KEY", "GOOGLE_API_KEY", "GOOGLE_GENERATIVE_AI_API_KEY")
		if err != nil {
			return nil, err
		}
		profile, err := resolvePromptCacheProfileValue(PromptCacheProviderGemini, promptCache)
		if err != nil {
			return nil, err
		}
		return &GeminiChatProvider{APIKey: credential, Model: model, PromptCache: promptCacheProfilePtr(profile)}, nil

	case norm == "copilot-cli" || strings.HasPrefix(norm, "copilot-cli/"):
		if _, err := ResolvePromptCacheProfile(PromptCacheProviderUnsupported, promptCache); err != nil {
			return nil, err
		}
		cliModel := "gpt-4.1"
		if strings.HasPrefix(norm, "copilot-cli/") {
			cliModel = strings.TrimPrefix(norm, "copilot-cli/")
		}
		return &CopilotCLIChatProvider{Model: cliModel, CLIURL: baseURL}, nil

	case norm == "openai" || strings.HasPrefix(norm, "gpt-") ||
		strings.HasPrefix(norm, "o1-") || strings.HasPrefix(norm, "o3-") || strings.HasPrefix(norm, "o4-"):
		effectiveBase := baseURL
		if effectiveBase == "" {
			effectiveBase = "https://api.openai.com/v1"
		}
		credential, err := requireOpenAICompatibleCredential("OpenAI", model, apiKey, "OPENAI_API_KEY", effectiveBase)
		if err != nil {
			return nil, err
		}
		profile, err := resolvePromptCacheProfileValue(PromptCacheProviderOpenAICompatible, promptCache)
		if err != nil {
			return nil, err
		}
		return &OpenAIChatProviderChat{BaseURL: effectiveBase, APIKey: credential, Model: model, PromptCache: promptCacheProfilePtr(profile)}, nil
	}

	// Try OpenAI-compatible providers by prefix/alias.
	if desc, ok := DefaultProviderRegistry().Match(norm); ok && desc.ID != "openai" && desc.ID != "anthropic" && desc.ID != "gemini" {
		if desc.documentedChatRoute {
			p, err := desc.Factory(model, ProviderOverride{APIKey: apiKey, BaseURL: baseURL, PromptCache: promptCache})
			if err != nil {
				return nil, err
			}
			return p.(*OpenAIChatProvider).chatProvider(Turn{}), nil
		}
		compatBase := desc.resolvedBaseURL()
		effectiveBase := baseURL
		if effectiveBase == "" {
			effectiveBase = compatBase
		}
		credential, err := requireOpenAICompatibleCredential("OpenAI-compatible provider", model, apiKey, desc.APIKeyEnv, effectiveBase)
		if err != nil {
			return nil, err
		}
		profile, err := resolvePromptCacheProfileValue(PromptCacheProviderOpenAICompatible, promptCache)
		if err != nil {
			return nil, err
		}
		return &OpenAIChatProviderChat{BaseURL: effectiveBase, APIKey: credential, Model: model, Client: desc.HTTPClient(nil), PromptCache: promptCacheProfilePtr(profile), ToolSchemaNormalizer: desc.NormalizeToolSchema}, nil
	}

	return nil, fmt.Errorf("cannot create ChatProvider for model %q", model)
}

// FallbackChainProvider implements Provider using a FallbackChain of ChatProviders.
// It drives the agentic loop with the FallbackChain as the underlying ChatProvider,
// giving automatic failover between models/providers on each API call.
type FallbackChainProvider struct {
	chain        *FallbackChain
	systemPrompt string
	logPrefix    string
}

// NewFallbackChainProvider creates a Provider that uses a FallbackChain internally.
// primaryModel and fallbackModels are used to build ChatProviders.
// The returned Provider can be used with NewProviderRuntime.
func NewFallbackChainProvider(
	primaryModel string,
	primaryAPIKey string,
	primaryBaseURL string,
	primaryPromptCache *modelconfig.ProviderPromptCacheConfig,
	fallbackModels []string,
	overrides map[string]ProviderOverride,
	systemPrompt string,
) (*FallbackChainProvider, error) {
	// Build primary candidate.
	primaryCP, err := BuildChatProviderForModel(primaryModel, primaryAPIKey, primaryBaseURL, primaryPromptCache)
	if err != nil {
		return nil, fmt.Errorf("primary model %q: %w", primaryModel, err)
	}

	candidates := []FallbackCandidate{
		{Name: primaryModel, Model: primaryModel, Provider: primaryCP},
	}

	// Build fallback candidates.
	for _, fbModel := range fallbackModels {
		fbModel = strings.TrimSpace(fbModel)
		if fbModel == "" {
			continue
		}
		var fbKey, fbBase string
		var fbPromptCache *modelconfig.ProviderPromptCacheConfig
		if ov, ok := overrides[fbModel]; ok {
			fbKey = ov.APIKey
			fbBase = ov.BaseURL
			fbPromptCache = ov.PromptCache
		}
		fbCP, fbErr := BuildChatProviderForModel(fbModel, fbKey, fbBase, fbPromptCache)
		if fbErr != nil {
			log.Printf("fallback-chain: skipping model %q: %v", fbModel, fbErr)
			continue
		}
		candidates = append(candidates, FallbackCandidate{
			Name: fbModel, Model: fbModel, Provider: fbCP,
		})
	}

	chain := NewFallbackChain(candidates, NewCooldownTracker())

	return &FallbackChainProvider{
		chain:        chain,
		systemPrompt: systemPrompt,
		logPrefix:    "fallback-chain",
	}, nil
}

func (p *FallbackChainProvider) PromptCacheProfile() PromptCacheProfile {
	if p == nil || p.chain == nil {
		return disabledPromptCacheProfile()
	}
	return p.chain.PromptCacheProfile()
}

// Generate implements Provider.
func (p *FallbackChainProvider) Generate(ctx context.Context, turn Turn) (ProviderResult, error) {
	return generateWithAgenticLoop(ctx, p.chain, turn, p.systemPrompt, p.logPrefix)
}

// RoutedProvider wraps a primary Provider and a light-model Provider.
// It uses a ModelRouter to select between them based on message complexity.
type RoutedProvider struct {
	primary      Provider
	light        Provider
	router       *ModelRouter
	primaryModel string
}

// NewRoutedProvider creates a Provider that routes between primary and light models.
// If lightModel is empty or light is nil, routing is disabled and the primary
// provider is used for all requests.
func NewRoutedProvider(primary Provider, primaryModel string, light Provider, lightModel string, threshold float64) *RoutedProvider {
	rp := &RoutedProvider{
		primary:      primary,
		primaryModel: primaryModel,
		light:        light,
	}

	if lightModel == "" || light == nil {
		return rp
	}

	rp.router = NewModelRouter(lightModel, threshold)
	return rp
}

// Generate implements Provider.
func (p *RoutedProvider) Generate(ctx context.Context, turn Turn) (ProviderResult, error) {
	if p.router == nil || p.light == nil {
		return p.primary.Generate(ctx, turn)
	}

	model, usedLight, _ := p.router.SelectTurn(turn, p.primaryModel)
	_ = model // logged by router

	if usedLight {
		return p.light.Generate(ctx, turn)
	}
	return p.primary.Generate(ctx, turn)
}
