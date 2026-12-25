package main

import (
	"sync/atomic"

	"metiq/internal/agent"
	"metiq/internal/secrets"
)

// Startup builds providers before daemonServices is installed. Both startup
// and later runtime rebuilds use the same protected store.
var providerCredentialStore atomic.Pointer[secrets.Store]

func resolveProviderCredential(override agent.ProviderOverride) (agent.ProviderOverride, error) {
	name, stored := secrets.StoredCredentialName(override.APIKey)
	if !stored {
		return override, nil
	}
	value, err := providerCredentialStore.Load().ResolveStoredCredential(name)
	if err != nil {
		return agent.ProviderOverride{}, err
	}
	override.APIKey = value
	override.KeyRing = nil
	return override, nil
}

func buildConfiguredFallbackChain(model string, primary agent.ProviderOverride, models []string, overrides map[string]agent.ProviderOverride) (agent.Provider, error) {
	primary, err := resolveProviderCredential(primary)
	if err != nil {
		return nil, err
	}
	for model, override := range overrides {
		resolved, err := resolveProviderCredential(override)
		if err != nil {
			return nil, err
		}
		overrides[model] = resolved
	}
	return agent.NewFallbackChainProvider(model, primary.APIKey, primary.BaseURL, primary.PromptCache, models, overrides, primary.SystemPrompt)
}
