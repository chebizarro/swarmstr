package main

import (
	"context"
	"fmt"
	"strings"

	"metiq/internal/agent"
	"metiq/internal/secrets"
	"metiq/internal/store/state"
)

type sessionProfileCredentials struct {
	rings   *agent.ProviderKeyRingRegistry
	secrets *secrets.Store
}

func sessionReasoningPolicy(cfg state.ConfigDoc, agentID string, entry state.SessionEntry) agent.ReasoningPolicy {
	level := cfg.Agent.Thinking
	if ag, ok := resolveAgentConfigByID(cfg, agentID); ok && strings.TrimSpace(ag.ThinkingLevel) != "" {
		level = ag.ThinkingLevel
	}
	return agent.ReasoningPolicy{SessionLevel: entry.ThinkingLevel, AgentLevel: level}
}

func sessionRuntimeSettings(store *state.SessionStore, sessionID string) state.SessionEntry {
	if store != nil {
		entry, _ := store.Get(sessionID)
		return entry
	}
	return state.SessionEntry{}
}

func (c sessionProfileCredentials) pinnedProvider(cfg state.ConfigDoc, agentID string, pin state.SessionRuntimeMetadata) (agent.Provider, string, error) {
	agCfg, ok := resolveAgentConfigByID(cfg, agentID)
	if !ok {
		agCfg, _ = resolveAgentConfigByID(cfg, "main")
	}
	model := pin.ModelOverride
	if pin.ProviderProfileID == "" {
		p, err := buildProviderForAgentModel(cfg, agCfg, model)
		return p, model, err
	}
	profile, ok := cfg.Providers[pin.ProviderProfileID]
	if !ok {
		return nil, "", fmt.Errorf("provider profile %q not configured", pin.ProviderProfileID)
	}
	if model == "" {
		model = strings.TrimSpace(profile.Model)
	}
	if model == "" {
		model = strings.TrimSpace(agCfg.Model)
	}
	if model == "" {
		model = strings.TrimSpace(cfg.Agent.DefaultModel)
	}
	adapter := strings.ToLower(strings.TrimSpace(profile.ProviderID))
	if adapter == "" {
		adapter = strings.ToLower(pin.ProviderProfileID)
	}
	desc, matched := agent.DefaultProviderRegistry().Match(model)
	if !matched || desc.ID != adapter {
		return nil, "", fmt.Errorf("model %q does not match provider profile %q (%s)", model, pin.ProviderProfileID, adapter)
	}
	if (adapter == "anthropic" || adapter == "gemini") && strings.TrimSpace(profile.BaseURL) != "" {
		return nil, "", fmt.Errorf("provider profile %q cannot override the %s endpoint", pin.ProviderProfileID, adapter)
	}
	if c.rings == nil {
		return nil, "", fmt.Errorf("provider profile key rings not configured")
	}
	refs := append([]string(nil), profile.APIKeys...)
	refs = append(refs, profile.APIKey)
	resolver := c.secrets
	if resolver == nil {
		resolver = &secrets.Store{}
	}
	keys := make([]string, 0, len(refs))
	for _, ref := range refs {
		if ref = strings.TrimSpace(ref); ref == "" {
			continue
		}
		var value string
		var ok bool
		if name, stored := secrets.StoredCredentialName(ref); stored {
			var err error
			value, err = resolver.ResolveStoredCredential(name)
			ok = err == nil
		} else {
			value, ok = resolver.Resolve(ref)
		}
		if !ok || strings.TrimSpace(value) == "" {
			return nil, "", fmt.Errorf("unresolved credential for provider profile %q", pin.ProviderProfileID)
		}
		keys = append(keys, strings.TrimSpace(value))
	}
	ring := c.rings.ConfigureProfile(pin.ProviderProfileID, keys)
	if ring == nil {
		return nil, "", fmt.Errorf("provider profile %q has no credentials", pin.ProviderProfileID)
	}
	override := agent.ProviderOverride{BaseURL: profile.BaseURL, Model: model, SystemPrompt: agCfg.SystemPrompt, PromptCache: profile.PromptCache, KeyRing: ring}
	p, err := agent.BuildProviderWithOverride(model, override)
	return p, model, err
}

func (c sessionProfileCredentials) withPin(rt agent.Runtime, cfg state.ConfigDoc, agentID string, entry state.SessionEntry) (agent.Runtime, string, error) {
	pin := entry.RuntimeMetadata()
	if !pin.Pinned() {
		return rt, "", nil
	}
	p, model, err := c.pinnedProvider(cfg, agentID, pin)
	if err != nil {
		return nil, "", err
	}
	pinned, err := pinRuntimeProvider(rt, p)
	return pinned, model, err
}

// Replace only the provider, not tool policy or suspend admission. Unknown
// runtime implementations cannot safely be pinned and must fail closed.
func pinRuntimeProvider(rt agent.Runtime, p agent.Provider) (agent.Runtime, error) {
	switch r := rt.(type) {
	case *agent.ProviderRuntime:
		return r.WithProvider(p), nil
	case *suspendAdmissionRuntime:
		base, err := pinRuntimeProvider(r.base, p)
		if err != nil {
			return nil, err
		}
		return wrapRuntimeForSuspend(base, r.coordinator), nil
	default:
		return nil, fmt.Errorf("session pinning is not supported by runtime %T", rt)
	}
}

type sessionPinErrorRuntime struct{ err error }

func (r sessionPinErrorRuntime) ProcessTurn(context.Context, agent.Turn) (agent.TurnResult, error) {
	return agent.TurnResult{}, r.err
}
