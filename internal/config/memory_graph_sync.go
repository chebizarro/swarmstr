package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"

	"metiq/internal/store/state"
)

type MemoryGraphSyncConfig struct {
	Enabled       bool     `json:"enabled"`
	Relays        []string `json:"relays"`
	KeyHolder     string   `json:"key_holder"`
	PairingRelays []string `json:"pairing_relays,omitempty"`
}

// MemoryGraphSyncFromConfig reads the opt-in memory-space settings.
func MemoryGraphSyncFromConfig(doc state.ConfigDoc) (MemoryGraphSyncConfig, error) {
	memory, _ := doc.Extra["memory"].(map[string]any)
	raw, exists := memory["graph_sync"]
	if !exists {
		return MemoryGraphSyncConfig{}, nil
	}
	data, err := json.Marshal(raw)
	if err != nil {
		return MemoryGraphSyncConfig{}, fmt.Errorf("memory.graph_sync: %w", err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil || fields == nil {
		return MemoryGraphSyncConfig{}, errors.New("memory.graph_sync must be an object")
	}
	for name, value := range fields {
		if bytes.Equal(value, []byte("null")) {
			return MemoryGraphSyncConfig{}, fmt.Errorf("memory.graph_sync.%s cannot be null", name)
		}
	}
	var cfg MemoryGraphSyncConfig
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return MemoryGraphSyncConfig{}, fmt.Errorf("memory.graph_sync: %w", err)
	}
	if _, ok := fields["key_holder"]; ok && (strings.TrimSpace(cfg.KeyHolder) == "" || strings.TrimSpace(cfg.KeyHolder) != cfg.KeyHolder) {
		return MemoryGraphSyncConfig{}, errors.New("memory.graph_sync.key_holder must name a secret")
	}
	if cfg.PairingRelays != nil && ValidateMemoryPairingRelays(cfg.PairingRelays) != nil {
		return MemoryGraphSyncConfig{}, errors.New("memory.graph_sync.pairing_relays: expected one to three distinct wss URLs")
	}
	if _, err := cfg.Resolve(nil); err != nil {
		return MemoryGraphSyncConfig{}, err
	}
	return cfg, nil
}

// ValidateMemoryPairingRelays validates explicit ceremony choices. Replication
// has a separate policy, including its ws loopback allowance.
func ValidateMemoryPairingRelays(relays []string) error {
	invalid := errors.New("relays must contain one to three distinct wss URLs")
	if len(relays) < 1 || len(relays) > 3 {
		return invalid
	}
	seen := make(map[string]bool, len(relays))
	for _, relay := range relays {
		u, err := url.Parse(relay)
		key := strings.TrimRight(relay, "/")
		if err != nil || u.Scheme != "wss" || u.Hostname() == "" || u.User != nil || strings.Contains(relay, "#") || strings.TrimSpace(relay) != relay || seen[key] {
			return invalid
		}
		seen[key] = true
	}
	return nil
}

type MemoryGraphRelayHealth struct {
	Enabled bool     `json:"enabled"`
	Relays  []string `json:"relays"`
	Reason  string   `json:"reason,omitempty"`
}

// Resolve consumes the agent's already-observed NIP-65 write relays.
// An explicit empty override disables sync rather than widening discovery.
func (c MemoryGraphSyncConfig) Resolve(agentWriteRelays []string) (MemoryGraphRelayHealth, error) {
	relays := agentWriteRelays
	if c.Relays != nil {
		relays = c.Relays
	}
	h := MemoryGraphRelayHealth{Relays: []string{}}
	seen := make(map[string]bool)
	for _, relay := range relays {
		u, err := url.Parse(relay)
		if err != nil || u.Hostname() == "" || u.User != nil || u.Fragment != "" || strings.Contains(relay, "#") || (u.Scheme != "wss" && u.Scheme != "ws") {
			if c.Relays == nil {
				continue
			}
			return h, errors.New("memory.graph_sync: invalid relay URL")
		}
		if u.Scheme == "ws" && !strings.EqualFold(u.Hostname(), "localhost") && !net.ParseIP(u.Hostname()).IsLoopback() {
			if c.Relays == nil {
				continue
			}
			return h, errors.New("memory.graph_sync: ws relay must be loopback")
		}
		if !seen[relay] {
			seen[relay] = true
			h.Relays = append(h.Relays, relay)
		}
	}
	switch {
	case !c.Enabled:
		h.Reason = "disabled"
	case len(h.Relays) == 0:
		h.Reason = "no_memory_relays"
	default:
		h.Enabled = true
		if c.Relays != nil && len(agentWriteRelays) > 0 {
			h.Reason = "no_agent_relay_overlap"
			for _, relay := range agentWriteRelays {
				if seen[relay] {
					h.Reason = ""
					break
				}
			}
		}
	}
	return h, nil
}
