package methods

import (
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"strings"

	"metiq/internal/secrets"
	"metiq/internal/store/state"
)

type DesktopSetCredentialRequest struct {
	BaseHash   string `json:"baseHash"`
	Kind       string `json:"kind"`
	Target     string `json:"target"`
	SecretName string `json:"secretName"`
	Restart    string `json:"restart"`
}

var desktopCredentialTarget = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

func DecodeDesktopSetCredentialParams(raw json.RawMessage) (DesktopSetCredentialRequest, error) {
	var req DesktopSetCredentialRequest
	if _, ok := decodeExactConfigObject(raw, "baseHash", "kind", "target", "secretName", "restart"); !ok || json.Unmarshal(raw, &req) != nil {
		return req, fmt.Errorf("desktop credential association requires baseHash, kind, target, secretName and restart")
	}
	if !validDesktopConfigHash(req.BaseHash) || !desktopCredentialTarget.MatchString(req.Target) || req.SecretName != strings.TrimSpace(req.SecretName) || secrets.ValidateStoredSecretName(req.SecretName, false) != nil {
		return req, fmt.Errorf("invalid desktop credential association selector")
	}
	switch req.Kind {
	case "provider", "channel", "mcp":
	default:
		return req, fmt.Errorf("unsupported desktop credential kind")
	}
	if req.Restart != "defer" && req.Restart != "schedule" {
		return req, fmt.Errorf("restart must be defer or schedule")
	}
	return req, nil
}

// AssociateDesktopCredential changes exactly one verified credential field on
// an existing target. The caller validates the stored secret and the revision.
// Maps along the edited path are copied before any write.
func AssociateDesktopCredential(cfg state.ConfigDoc, req DesktopSetCredentialRequest) (state.ConfigDoc, error) {
	switch req.Kind {
	case "provider":
		entry, ok := cfg.Providers[req.Target]
		if !ok || req.Target != "openai" || (entry.ProviderID != "" && entry.ProviderID != "openai") || len(entry.APIKeys) != 0 {
			return cfg, fmt.Errorf("provider does not support this credential association")
		}
		if desktopConfigPathManaged(cfg, "providers.openai.api_key") {
			return cfg, fmt.Errorf("provider credential is managed")
		}
		entry.APIKey = secrets.StoredCredentialRef(req.SecretName)
		cfg.Providers = maps.Clone(cfg.Providers)
		cfg.Providers[req.Target] = entry
	case "channel":
		entry, ok := cfg.NostrChannels[req.Target]
		if !ok {
			return cfg, fmt.Errorf("channel account not configured")
		}
		switch entry.Kind {
		case "slack", "discord", "mattermost":
		default:
			return cfg, fmt.Errorf("channel adapter does not support this credential association")
		}
		if desktopConfigPathManaged(cfg, "nostr_channels."+req.Target+".config.bot_token") {
			return cfg, fmt.Errorf("channel credential is managed")
		}
		entry.Config = maps.Clone(entry.Config)
		if entry.Config == nil {
			entry.Config = make(map[string]any)
		}
		ref := secrets.StoredSecretRef(req.SecretName)
		entry.Config["bot_token"] = map[string]any{"source": string(ref.Source), "provider": ref.Provider, "id": ref.ID}
		cfg.NostrChannels = maps.Clone(cfg.NostrChannels)
		cfg.NostrChannels[req.Target] = entry
	case "mcp":
		mcp, _ := cfg.Extra["mcp"].(map[string]any)
		servers, _ := mcp["servers"].(map[string]any)
		server, _ := servers[req.Target].(map[string]any)
		oauth, _ := server["oauth"].(map[string]any)
		enabled, _ := oauth["enabled"].(bool)
		transport, _ := server["type"].(string)
		endpoint, _ := server["url"].(string)
		switch strings.ToLower(strings.TrimSpace(transport)) {
		case "", "http", "sse", "sse-legacy":
		default:
			return cfg, fmt.Errorf("MCP target has no configured OAuth capability")
		}
		if !enabled || strings.TrimSpace(endpoint) == "" {
			return cfg, fmt.Errorf("MCP target has no configured OAuth capability")
		}
		path := "mcp.servers." + req.Target + ".oauth.client_secret_ref"
		if desktopConfigPathManaged(cfg, "extra."+path) {
			return cfg, fmt.Errorf("MCP credential is managed")
		}
		cfg.Extra, mcp, servers, server, oauth = maps.Clone(cfg.Extra), maps.Clone(mcp), maps.Clone(servers), maps.Clone(server), maps.Clone(oauth)
		cfg.Extra["mcp"], mcp["servers"], servers[req.Target], server["oauth"] = mcp, servers, server, oauth
		return ApplyConfigSet(cfg, path, secrets.StoredCredentialRef(req.SecretName))
	default:
		return cfg, fmt.Errorf("unsupported desktop credential kind")
	}
	return cfg, nil
}
