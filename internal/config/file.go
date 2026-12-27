// Package config provides config file I/O for Metiq.
// It supports reading OpenClaw-compatible JSON5/YAML config files
// and mapping them to the Metiq ConfigDoc format.
package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/tailscale/hujson"
	"gopkg.in/yaml.v3"
	"metiq/internal/store/state"
)

var supportedConfigExtensions = map[string]struct{}{
	".json":  {},
	".json5": {},
	".yaml":  {},
	".yml":   {},
}

// ValidateConfigFilePath normalizes and validates a config file path used by
// import/load/reload/sync flows.
func ValidateConfigFilePath(path string) (string, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return "", fmt.Errorf("config file path is required")
	}
	path = filepath.Clean(path)
	if info, err := os.Stat(path); err == nil && info.IsDir() {
		return "", fmt.Errorf("config file path must be a file")
	}
	return path, nil
}

// ValidateConfigWritePath validates a config file path intended as a write
// target. New config files must use a supported extension so the parser mode is
// explicit on subsequent reload/sync operations.
func ValidateConfigWritePath(path string) (string, error) {
	path, err := ValidateConfigFilePath(path)
	if err != nil {
		return "", err
	}
	ext := strings.ToLower(filepath.Ext(path))
	if _, ok := supportedConfigExtensions[ext]; !ok {
		return "", fmt.Errorf("config file path must end in .json, .json5, .yaml, or .yml")
	}
	return path, nil
}

// LoadConfigFile reads a JSON5 (or plain JSON) or YAML config file
// and returns a ConfigDoc. OpenClaw config fields are mapped automatically.
func LoadConfigFile(path string) (state.ConfigDoc, error) {
	doc, _, err := LoadConfigRevision(path)
	return doc, err
}

const projectionKey = "_metiq_projection"

// DirectorySyncError means the rename published the new file, but its
// survival across power loss could not be confirmed.
type DirectorySyncError struct{ Err error }

func (e *DirectorySyncError) Error() string { return "sync destination directory: " + e.Err.Error() }
func (e *DirectorySyncError) Unwrap() error { return e.Err }

// Projection is local commit metadata, excluded from ConfigDoc and relay envelopes.
type Projection struct {
	Owner     string `json:"owner,omitempty"`
	Revision  string `json:"revision"`
	Hash      string `json:"hash"`
	EventID   string `json:"projected_event_id,omitempty"`
	State     string `json:"state"`
	CreatedAt int64  `json:"created_at,omitempty"`
}

func LoadConfigRevision(path string) (state.ConfigDoc, Projection, error) {
	var err error
	path, err = ValidateConfigFilePath(path)
	if err != nil {
		return state.ConfigDoc{}, Projection{}, err
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return state.ConfigDoc{}, Projection{}, fmt.Errorf("read config file: %w", err)
	}
	return ParseConfigRevision(raw, path)
}

// ParseConfigRevision preserves the native writer's exact typed representation;
// externally edited or OpenClaw-compatible files use the existing strict mapper.
func ParseConfigRevision(raw []byte, path string) (state.ConfigDoc, Projection, error) {
	if native, ok := decodeConfigRevision(raw); ok {
		if _, err := MemoryTeamsFromConfig(native.ConfigDoc); err != nil {
			return state.ConfigDoc{}, Projection{}, err
		}
		if _, err := MemoryGraphSyncFromConfig(native.ConfigDoc); err != nil {
			return state.ConfigDoc{}, Projection{}, err
		}
		return native.ConfigDoc, native.Projection, nil
	}
	var obj map[string]any
	ext := strings.ToLower(filepath.Ext(path))
	switch ext {
	case ".yaml", ".yml":
		if err := yaml.Unmarshal(raw, &obj); err != nil {
			return state.ConfigDoc{}, Projection{}, fmt.Errorf("parse YAML config: %w", err)
		}
	default:
		// JSON5 / HuJSON: standardise to plain JSON first.
		standardised, err := hujson.Standardize(raw)
		if err != nil {
			return state.ConfigDoc{}, Projection{}, fmt.Errorf("parse JSON5 config: %w", err)
		}
		if err := json.Unmarshal(standardised, &obj); err != nil {
			return state.ConfigDoc{}, Projection{}, fmt.Errorf("parse JSON config: %w", err)
		}
	}
	if obj == nil {
		return state.ConfigDoc{}, Projection{}, fmt.Errorf("config file is empty or null")
	}
	doc, err := parseRawConfigMap(obj)
	return doc, Projection{}, err
}

type nativeConfigRevision struct {
	state.ConfigDoc
	Projection Projection `json:"_metiq_projection"`
}

func decodeConfigRevision(raw []byte) (nativeConfigRevision, bool) {
	var native nativeConfigRevision
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if dec.Decode(&native) != nil || dec.Decode(new(any)) != io.EOF || native.Projection.Revision == "" ||
		native.Projection.Hash == "" || native.Projection.Hash != native.ConfigDoc.Hash() ||
		validateConcordChannelConfigs(native.NostrChannels) != nil {
		return nativeConfigRevision{}, false
	}
	return native, true
}

// WriteConfigFile serialises a ConfigDoc to a JSON file at path.
// Parent directories are created as needed.
func WriteConfigFile(path string, doc state.ConfigDoc) error {
	return writeConfigFile(path, doc)
}

// WriteConfigRevision atomically replaces the configuration and its projection
// metadata together. A separate metadata file would permit an ABA match after
// a crash between replacing the two files.
func WriteConfigRevision(path string, doc state.ConfigDoc, projection Projection) error {
	raw, err := ConfigRevisionBytes(doc, projection)
	if err != nil {
		return err
	}
	return writeConfigFileBytes(path, raw, createConfigTemp, ReplaceSyncedFile)
}

// ConfigRevisionBytes returns the exact bytes used by the atomic writer.
func ConfigRevisionBytes(doc state.ConfigDoc, projection Projection) ([]byte, error) {
	raw, err := json.MarshalIndent(nativeConfigRevision{doc, projection}, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshal config revision: %w", err)
	}
	if _, ok := decodeConfigRevision(raw); !ok {
		return nil, fmt.Errorf("config revision cannot be reopened losslessly")
	}
	return append(raw, '\n'), nil
}

type configTempFile interface {
	Name() string
	Write([]byte) (int, error)
	Sync() error
	Close() error
}

func createConfigTemp(dir, pattern string) (configTempFile, error) {
	return os.CreateTemp(dir, pattern)
}

func writeConfigFile(path string, doc any) error {
	return writeConfigFileWith(path, doc, createConfigTemp, ReplaceSyncedFile)
}

func writeConfigFileWith(path string, doc any, create func(string, string) (configTempFile, error), replace func(string, string) error) error {
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal config: %w", err)
	}
	return writeConfigFileBytes(path, append(data, '\n'), create, replace)
}

func writeConfigFileBytes(path string, data []byte, create func(string, string) (configTempFile, error), replace func(string, string) error) error {
	path, err := ValidateConfigWritePath(path)
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("mkdir for config file: %w", err)
	}
	tmp, err := create(dir, filepath.Base(path)+".*.tmp")
	if err != nil {
		return fmt.Errorf("create config temp file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write config temp file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync config temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close config temp file: %w", err)
	}
	if err := replace(tmpPath, path); err != nil {
		return fmt.Errorf("commit config file: %w", err)
	}
	cleanup = false
	return nil
}

// ParseConfigBytes parses raw bytes (JSON5, plain JSON, or YAML if ext hint
// contains ".yaml"/".yml") and returns a ConfigDoc.  ext is optional; an
// empty string defaults to JSON5 parsing.
func ParseConfigBytes(raw []byte, extHint string) (state.ConfigDoc, error) {
	if native, ok := decodeConfigRevision(raw); ok {
		if _, err := MemoryTeamsFromConfig(native.ConfigDoc); err != nil {
			return state.ConfigDoc{}, err
		}
		if _, err := MemoryGraphSyncFromConfig(native.ConfigDoc); err != nil {
			return state.ConfigDoc{}, err
		}
		return native.ConfigDoc, nil
	}
	extHint = strings.ToLower(strings.TrimSpace(extHint))
	ext := filepath.Ext(extHint)
	var obj map[string]any
	switch ext {
	case ".yaml", ".yml":
		if err := yaml.Unmarshal(raw, &obj); err != nil {
			return state.ConfigDoc{}, fmt.Errorf("parse YAML config: %w", err)
		}
	default:
		standardised, err := hujson.Standardize(raw)
		if err != nil {
			return state.ConfigDoc{}, fmt.Errorf("parse JSON5 config: %w", err)
		}
		if err := json.Unmarshal(standardised, &obj); err != nil {
			return state.ConfigDoc{}, fmt.Errorf("parse JSON config: %w", err)
		}
	}
	if obj == nil {
		return state.ConfigDoc{}, fmt.Errorf("config is empty or null")
	}
	return parseRawConfigMap(obj)
}

// DefaultConfigPath returns ~/.metiq/config.json.
func DefaultConfigPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".metiq", "config.json"), nil
}

// ConfigFileExists returns true when a readable config file exists at path.
func ConfigFileExists(path string) bool {
	info, err := os.Stat(strings.TrimSpace(path))
	return err == nil && !info.IsDir()
}

// ConfigFileModTime returns the modification time of path, or zero on error.
func ConfigFileModTime(path string) time.Time {
	info, err := os.Stat(strings.TrimSpace(path))
	if err != nil {
		return time.Time{}
	}
	return info.ModTime()
}

func parseConfigDurationMS(raw any) (int, bool) {
	switch v := raw.(type) {
	case float64:
		return int(v), true
	case int:
		return v, true
	case int64:
		return int(v), true
	case string:
		s := strings.TrimSpace(v)
		if s == "" {
			return 0, false
		}
		d, err := time.ParseDuration(s)
		if err != nil {
			return 0, false
		}
		return int(d / time.Millisecond), true
	default:
		return 0, false
	}
}

// ──────────────────────────────────────────────────────────────────────────────
// OpenClaw → ConfigDoc field mapping
// ──────────────────────────────────────────────────────────────────────────────

// mapRawToConfigDoc converts a raw parsed map (from JSON5 or YAML) to a
// ConfigDoc, mapping known OpenClaw config fields to their Metiq equivalents.
// Unknown top-level sections are preserved in ConfigDoc.Extra.
func mapRawToConfigDoc(raw map[string]any) state.ConfigDoc {
	doc := state.ConfigDoc{Version: 1}
	if doc.Extra == nil {
		doc.Extra = map[string]any{}
	}
	if v, ok := toInt(raw["version"]); ok && v > 0 {
		doc.Version = v
	}

	// ── relays ────────────────────────────────────────────────────────────────
	if relaysRaw, ok := raw["relays"]; ok {
		if rm, ok := relaysRaw.(map[string]any); ok {
			doc.Relays.Read = toStringSlice(rm["read"])
			doc.Relays.Write = toStringSlice(rm["write"])
		}
	}

	// ── native Metiq DM policy (written by WriteConfigFile) ───────────────
	// When the file was produced by WriteConfigFile it has a top-level "dm"
	// key that maps directly onto DMPolicy's JSON fields.
	if dmRaw, ok := raw["dm"].(map[string]any); ok {
		if policy, ok := dmRaw["policy"].(string); ok && strings.TrimSpace(policy) != "" {
			doc.DM.Policy = strings.TrimSpace(policy)
		}
		if replyScheme, ok := dmRaw["reply_scheme"].(string); ok && strings.TrimSpace(replyScheme) != "" {
			doc.DM.ReplyScheme = strings.TrimSpace(replyScheme)
		}
		if doc.DM.AllowFrom == nil {
			doc.DM.AllowFrom = toStringSlice(dmRaw["allow_from"])
		}
		// allow_from_lists: NIP-51 kind:30000 list references for dynamic allowlist.
		if listsRaw, ok := dmRaw["allow_from_lists"].([]any); ok {
			for _, item := range listsRaw {
				if m, ok := item.(map[string]any); ok {
					ref := state.AllowFromListRef{}
					if v, ok := m["pubkey"].(string); ok {
						ref.Pubkey = strings.TrimSpace(v)
					}
					if v, ok := m["d"].(string); ok {
						ref.D = strings.TrimSpace(v)
					}
					if v, ok := m["relay"].(string); ok {
						ref.Relay = strings.TrimSpace(v)
					}
					if ref.Pubkey != "" && ref.D != "" {
						doc.DM.AllowFromLists = append(doc.DM.AllowFromLists, ref)
					}
				}
			}
		}
	}

	// ── agent_list (NIP-51 kind:30000 agent list sync) ────────────────────────
	if alRaw, ok := raw["agent_list"].(map[string]any); ok {
		al := &state.AgentListConfig{}
		if v, ok := alRaw["d"].(string); ok {
			al.DTag = strings.TrimSpace(v)
		}
		if v, ok := alRaw["relay"].(string); ok {
			al.Relay = strings.TrimSpace(v)
		}
		if v, ok := alRaw["auto_sync"].(bool); ok {
			al.AutoSync = v
		}
		if al.DTag != "" {
			doc.AgentList = al
		}
	}

	// ── fleet_tasks (NIP-CAS-0006 peer task state) ───────────────────────
	if fleetRaw, ok := raw["fleet_tasks"].(map[string]any); ok {
		var fleet state.FleetTasksConfig
		if decodeMapIntoStruct(fleetRaw, &fleet) {
			doc.FleetTasks = fleet
		}
	}

	// ── native Metiq agent policy ──────────────────────────────────────────
	if agentRaw, ok := raw["agent"].(map[string]any); ok {
		if model, ok := agentRaw["default_model"].(string); ok && model != "" {
			if doc.Agent.DefaultModel == "" {
				doc.Agent.DefaultModel = strings.TrimSpace(model)
			}
		}
		if v, ok := agentRaw["thinking"].(string); ok {
			doc.Agent.Thinking = strings.TrimSpace(v)
		}
		if v, ok := agentRaw["verbose"].(string); ok {
			doc.Agent.Verbose = strings.TrimSpace(v)
		}
		if v, ok := agentRaw["default_autonomy"].(string); ok {
			doc.Agent.DefaultAutonomy = state.AutonomyMode(strings.TrimSpace(v))
		}
		if authRaw, ok := agentRaw["default_authority"].(map[string]any); ok {
			var auth state.TaskAuthority
			if decodeMapIntoStruct(authRaw, &auth) {
				doc.Agent.DefaultAuthority = &auth
			}
		}
	}

	// ── control (typed) ───────────────────────────────────────────────────────
	if controlRaw, ok := raw["control"].(map[string]any); ok {
		control := state.ControlPolicy{}
		control.EnforceUserRoles, _ = controlRaw["enforce_user_roles"].(bool)
		if v, ok := controlRaw["require_auth"].(bool); ok {
			control.RequireAuth = v
		}
		if v, ok := controlRaw["legacy_token_fallback"].(bool); ok {
			control.LegacyTokenFallback = v
		}
		control.AllowUnauthMethods = toStringSlice(controlRaw["allow_unauth_methods"])
		if adminsRaw, ok := controlRaw["admins"].([]any); ok {
			control.Admins = make([]state.ControlAdmin, 0, len(adminsRaw))
			for _, item := range adminsRaw {
				adminMap, ok := item.(map[string]any)
				if !ok {
					continue
				}
				admin := state.ControlAdmin{}
				if v, ok := adminMap["pubkey"].(string); ok {
					admin.PubKey = strings.TrimSpace(v)
				}
				if v, ok := adminMap["device_id"].(string); ok {
					admin.DeviceID = strings.TrimSpace(v)
				}
				admin.Methods = toStringSlice(adminMap["methods"])
				control.Admins = append(control.Admins, admin)
			}
		}
		doc.Control = control
	}

	// ── native extra pass-through ─────────────────────────────────────────────
	if extraRaw, ok := raw["extra"].(map[string]any); ok {
		for k, v := range extraRaw {
			if _, exists := doc.Extra[k]; !exists {
				doc.Extra[k] = v
			}
		}
	}

	// ── DM policy (OpenClaw: channels.web.dm) ────────────────────────────────
	if channelsRaw, ok := raw["channels"].(map[string]any); ok {
		if webRaw, ok := channelsRaw["web"].(map[string]any); ok {
			if dmRaw, ok := webRaw["dm"].(map[string]any); ok {
				if policy, ok := dmRaw["policy"].(string); ok {
					doc.DM.Policy = strings.TrimSpace(policy)
				}
				if replyScheme, ok := dmRaw["reply_scheme"].(string); ok && strings.TrimSpace(replyScheme) != "" {
					doc.DM.ReplyScheme = strings.TrimSpace(replyScheme)
				}
				doc.DM.AllowFrom = toStringSlice(dmRaw["allow_from"])
				if doc.DM.AllowFrom == nil {
					doc.DM.AllowFrom = toStringSlice(dmRaw["allowFrom"])
				}
			}
		}
		// Preserve full channels map for Nostr channel configs (NIP-17/NIP-29 etc).
		doc.Extra["channels"] = channelsRaw
	}

	// ── agent / provider defaults ─────────────────────────────────────────────
	switch agentsRaw := raw["agents"].(type) {
	case map[string]any:
		// OpenClaw schema: {"agents": {"defaults": {"model": "..."}, "list": [...]}}
		if defaults, ok := agentsRaw["defaults"].(map[string]any); ok {
			if model, ok := defaults["model"].(string); ok {
				doc.Agent.DefaultModel = strings.TrimSpace(model)
			}
			if hbDefaults, ok := defaults["heartbeat"].(map[string]any); ok {
				if intervalMS, ok := parseConfigDurationMS(hbDefaults["every"]); ok {
					doc.Heartbeat.IntervalMS = intervalMS
					doc.Heartbeat.Enabled = intervalMS > 0
				}
			}
		}
		// Parse typed agent list if present under "list" key.
		if list, ok := agentsRaw["list"].([]any); ok {
			doc.Agents = parseAgentConfigList(list)
		}
		doc.Extra["agents"] = agentsRaw
	case []any:
		// Metiq-native typed format: agents is directly an array.
		doc.Agents = parseAgentConfigList(agentsRaw)
	}

	// ── plugins (map to extensions in extra, matching existing Metiq key) ──
	if pluginsRaw, ok := raw["plugins"]; ok {
		doc.Extra["extensions"] = pluginsRaw
	}

	// ── grpc (typed by internal/config/grpc.go, preserved in Extra for now) ──
	if grpcRaw, ok := raw["grpc"]; ok {
		doc.Extra["grpc"] = grpcRaw
	}

	// ── providers (typed) ────────────────────────────────────────────────────
	if providersRaw, ok := raw["providers"].(map[string]any); ok {
		doc.Providers = make(state.ProvidersConfig, len(providersRaw))
		for name, val := range providersRaw {
			if pm, ok := val.(map[string]any); ok {
				entry := state.ProviderEntry{}
				if v, ok := pm["enabled"].(bool); ok {
					entry.Enabled = v
				}
				if v, ok := pm["api_key"].(string); ok {
					entry.APIKey = strings.TrimSpace(v)
				} else if v, ok := pm["apiKey"].(string); ok {
					entry.APIKey = strings.TrimSpace(v)
				}
				if providerID, ok := pm["provider_id"].(string); ok {
					entry.ProviderID = strings.TrimSpace(providerID)
				}
				if keys := toStringSlice(pm["api_keys"]); len(keys) > 0 {
					entry.APIKeys = keys
				} else if keys := toStringSlice(pm["apiKeys"]); len(keys) > 0 {
					entry.APIKeys = keys
				}
				if v, ok := pm["base_url"].(string); ok {
					entry.BaseURL = strings.TrimSpace(v)
				} else if v, ok := pm["baseUrl"].(string); ok {
					entry.BaseURL = strings.TrimSpace(v)
				}
				if v, ok := pm["model"].(string); ok {
					entry.Model = strings.TrimSpace(v)
				}
				if promptCacheRaw, ok := pm["prompt_cache"].(map[string]any); ok {
					var promptCache state.ProviderPromptCacheConfig
					if v, ok := promptCacheRaw["enabled"].(bool); ok {
						promptCache.Enabled = state.BoolPtr(v)
					}
					if v, ok := promptCacheRaw["backend"].(string); ok {
						promptCache.Backend = strings.TrimSpace(v)
					}
					if v, ok := promptCacheRaw["dynamic_context_placement"].(string); ok {
						promptCache.DynamicContextPlacement = strings.TrimSpace(v)
					}
					entry.PromptCache = &promptCache
				}
				if extraRaw, ok := pm["extra"].(map[string]any); ok {
					entry.Extra = make(map[string]any, len(extraRaw))
					for key, value := range extraRaw {
						entry.Extra[key] = value
					}
				}
				for key, value := range pm {
					switch key {
					case "enabled", "provider_id", "api_key", "apiKey", "api_keys", "apiKeys", "base_url", "baseUrl", "model", "prompt_cache", "extra":
						continue
					}
					if entry.Extra == nil {
						entry.Extra = map[string]any{}
					}
					entry.Extra[key] = value
				}
				doc.Providers[name] = entry
			}
		}
	}

	// ── nostr_channels (typed) ───────────────────────────────────────────────
	if ncRaw, ok := raw["nostr_channels"].(map[string]any); ok {
		doc.NostrChannels = make(state.NostrChannelsConfig, len(ncRaw))
		for name, val := range ncRaw {
			if cm, ok := val.(map[string]any); ok {
				ch := state.NostrChannelConfig{}
				if v, ok := cm["kind"].(string); ok {
					ch.Kind = strings.TrimSpace(v)
				}
				if v, ok := cm["enabled"].(bool); ok {
					ch.Enabled = v
				}
				if v, ok := cm["group_address"].(string); ok {
					ch.GroupAddress = strings.TrimSpace(v)
				}
				if v, ok := cm["community_address"].(string); ok {
					ch.CommunityAddress = strings.TrimSpace(v)
				}
				if v, ok := cm["community_id"].(string); ok {
					ch.CommunityID = strings.TrimSpace(v)
				}
				if v, ok := cm["keys"].(string); ok {
					ch.Keys = strings.TrimSpace(v)
				}
				if v, ok := cm["channel"].(string); ok {
					ch.Channel = strings.TrimSpace(v)
				}
				if v, ok := cm["channel_id"].(string); ok {
					ch.ChannelID = strings.TrimSpace(v)
				}
				if v, ok := cm["relays"]; ok {
					ch.Relays = toStringSlice(v)
				}
				if v, ok := cm["agent_id"].(string); ok {
					ch.AgentID = strings.TrimSpace(v)
				}
				if tags, ok := cm["tags"].(map[string]any); ok {
					ch.Tags = make(map[string][]string, len(tags))
					for k, tv := range tags {
						ch.Tags[k] = toStringSlice(tv)
					}
				}
				if cfgMap, ok := cm["config"].(map[string]any); ok {
					ch.Config = cloneAnyMap(cfgMap)
				}
				if v := toStringSlice(cm["allow_from"]); len(v) > 0 {
					ch.AllowFrom = v
				}
				doc.NostrChannels[name] = ch
			}
		}
	}

	// ── acp (typed) ───────────────────────────────────────────────────────────
	if acpRaw, ok := raw["acp"].(map[string]any); ok {
		acp := state.ACPConfig{}
		if v, ok := acpRaw["transport"].(string); ok {
			acp.Transport = strings.TrimSpace(v)
		}
		if peersRaw, ok := acpRaw["peers"].([]any); ok {
			for _, item := range peersRaw {
				peerMap, ok := item.(map[string]any)
				if !ok {
					continue
				}
				peer := state.ACPPeerConfig{}
				if v, ok := peerMap["pubkey"].(string); ok {
					peer.PubKey = strings.TrimSpace(v)
				}
				if v, ok := peerMap["alias"].(string); ok {
					peer.Alias = strings.TrimSpace(v)
				}
				if tagsRaw, ok := peerMap["tags"].(map[string]any); ok {
					peer.Tags = make(map[string]string, len(tagsRaw))
					for key, value := range tagsRaw {
						if s, ok := value.(string); ok {
							peer.Tags[key] = strings.TrimSpace(s)
						}
					}
				}
				if peer.PubKey != "" {
					acp.Peers = append(acp.Peers, peer)
				}
			}
		}
		doc.ACP = acp
	}

	// ── fips (typed) ──────────────────────────────────────────────────────────
	if fipsRaw, ok := raw["fips"].(map[string]any); ok {
		fips := state.FIPSConfig{}
		fips.GatewayEnabled, _ = fipsRaw["gateway_enabled"].(bool)
		fips.GatewayAllowedPeers = toStringSlice(fipsRaw["gateway_allowed_peers"])
		if v, ok := fipsRaw["enabled"].(bool); ok {
			fips.Enabled = v
		}
		if v, ok := fipsRaw["control_socket"].(string); ok {
			fips.ControlSocket = strings.TrimSpace(v)
		}
		if v, ok := fipsRaw["ipv6_control_socket"].(string); ok {
			fips.IPv6ControlSocket = strings.TrimSpace(v)
		}
		if v, ok := fipsRaw["agent_port"].(float64); ok {
			fips.AgentPort = int(v)
		}
		if v, ok := fipsRaw["control_port"].(float64); ok {
			fips.ControlPort = int(v)
		}
		if v, ok := fipsRaw["transport_pref"].(string); ok {
			fips.TransportPref = strings.TrimSpace(v)
		}
		if v, ok := fipsRaw["peers"].([]any); ok {
			for _, p := range v {
				if s, ok := p.(string); ok {
					if trimmed := strings.TrimSpace(s); trimmed != "" {
						fips.Peers = append(fips.Peers, trimmed)
					}
				}
			}
		}
		if v, ok := fipsRaw["conn_timeout"].(string); ok {
			fips.ConnTimeout = strings.TrimSpace(v)
		}
		if v, ok := fipsRaw["reach_cache_ttl"].(string); ok {
			fips.ReachCacheTTL = strings.TrimSpace(v)
		}
		doc.FIPS = fips
	}

	// ── session (typed) ───────────────────────────────────────────────────────
	if sessionRaw, ok := raw["session"].(map[string]any); ok {
		sess := state.SessionConfig{}
		if v, ok := sessionRaw["ttl_seconds"].(float64); ok {
			sess.TTLSeconds = int(v)
		}
		if v, ok := toInt(sessionRaw["prune_after_days"]); ok {
			sess.PruneAfterDays = v
		}
		if v, ok := toInt(sessionRaw["prune_idle_after_days"]); ok {
			sess.PruneIdleAfterDays = v
		}
		if v, ok := sessionRaw["prune_on_boot"].(bool); ok {
			sess.PruneOnBoot = v
		}
		doc.Session = sess
	}

	// ── storage (typed) ───────────────────────────────────────────────────────
	if storageRaw, ok := raw["storage"].(map[string]any); ok {
		storage := state.StorageConfig{}
		if v, ok := storageRaw["encrypt"].(bool); ok {
			storage.Encrypt = state.BoolPtr(v)
		}
		doc.Storage = storage
	}

	// ── heartbeat (typed) ─────────────────────────────────────────────────────
	if hbRaw, ok := raw["heartbeat"].(map[string]any); ok {
		hb := state.HeartbeatConfig{}
		if v, ok := hbRaw["enabled"].(bool); ok {
			hb.Enabled = v
		}
		if v, ok := hbRaw["interval_ms"].(float64); ok {
			hb.IntervalMS = int(v)
		}
		doc.Heartbeat = hb
	}

	// ── tts (typed) ───────────────────────────────────────────────────────────
	if ttsRaw, ok := raw["tts"].(map[string]any); ok {
		tts := state.TTSConfig{}
		if v, ok := ttsRaw["enabled"].(bool); ok {
			tts.Enabled = v
		}
		if v, ok := ttsRaw["provider"].(string); ok {
			tts.Provider = strings.TrimSpace(v)
		}
		if v, ok := ttsRaw["voice"].(string); ok {
			tts.Voice = strings.TrimSpace(v)
		}
		doc.TTS = tts
	}

	// ── secrets (typed) ───────────────────────────────────────────────────────
	if secretsRaw, ok := raw["secrets"].(map[string]any); ok {
		doc.Secrets = make(state.SecretsConfig, len(secretsRaw))
		for k, v := range secretsRaw {
			if s, ok := v.(string); ok {
				doc.Secrets[k] = s
			}
		}
	}

	// ── cron (typed) ──────────────────────────────────────────────────────────
	if cronRaw, ok := raw["cron"].(map[string]any); ok {
		cron := state.CronConfig{}
		if v, ok := cronRaw["enabled"].(bool); ok {
			cron.Enabled = v
		}
		if v, ok := toInt(cronRaw["job_timeout_secs"]); ok {
			cron.JobTimeoutSecs = v
		}
		doc.CronCfg = cron
	}

	// ── hooks (typed) ─────────────────────────────────────────────────────────
	if hooksRaw, ok := raw["hooks"].(map[string]any); ok {
		var hooks state.HooksConfig
		if decodeMapIntoStruct(hooksRaw, &hooks) {
			doc.Hooks = hooks
		}
	}

	// ── timeouts (typed) ──────────────────────────────────────────────────────
	if timeoutsRaw, ok := raw["timeouts"].(map[string]any); ok {
		var cfg state.TimeoutsConfig
		if decodeMapIntoStruct(timeoutsRaw, &cfg) {
			doc.Timeouts = cfg
		}
	}

	// ── permissions (typed) ───────────────────────────────────────────────────
	if permRaw, ok := raw["permissions"].(map[string]any); ok {
		perm := state.PermissionsConfig{}
		if v, ok := permRaw["default_behavior"].(string); ok {
			perm.DefaultBehavior = strings.TrimSpace(v)
		}
		if v, ok := permRaw["audit_enabled"].(bool); ok {
			perm.AuditEnabled = &v
		}
		if agentsRaw, ok := permRaw["agents"].(map[string]any); ok {
			perm.Agents = make(map[string]state.AgentPermissions)
			for agentID, agentVal := range agentsRaw {
				if am, ok := agentVal.(map[string]any); ok {
					ap := state.AgentPermissions{}
					if v, ok := am["behavior"].(string); ok {
						ap.Behavior = strings.TrimSpace(v)
					}
					ap.AllowedTools = toStringSlice(am["allowed_tools"])
					ap.AllowCategories = toStringSlice(am["allow_categories"])
					ap.DenyPatterns = toStringSlice(am["deny_patterns"])
					ap.AskPatterns = toStringSlice(am["ask_patterns"])
					perm.Agents[agentID] = ap
				}
			}
		}
		if rulesRaw, ok := permRaw["rules"].([]any); ok {
			for _, ruleVal := range rulesRaw {
				if rm, ok := ruleVal.(map[string]any); ok {
					rule := state.PermissionRule{}
					if v, ok := rm["id"].(string); ok {
						rule.ID = strings.TrimSpace(v)
					}
					if v, ok := rm["behavior"].(string); ok {
						rule.Behavior = strings.TrimSpace(v)
					}
					if v, ok := rm["tool"].(string); ok {
						rule.Tool = strings.TrimSpace(v)
					}
					if v, ok := rm["content"].(string); ok {
						rule.Content = strings.TrimSpace(v)
					}
					if v, ok := rm["category"].(string); ok {
						rule.Category = strings.TrimSpace(v)
					}
					if v, ok := rm["origin"].(string); ok {
						rule.Origin = strings.TrimSpace(v)
					}
					if v, ok := rm["origin_name"].(string); ok {
						rule.OriginName = strings.TrimSpace(v)
					}
					if v, ok := rm["originName"].(string); ok && rule.OriginName == "" {
						rule.OriginName = strings.TrimSpace(v)
					}
					if v, ok := rm["agent"].(string); ok {
						rule.Agent = strings.TrimSpace(v)
					}
					if v, ok := rm["description"].(string); ok {
						rule.Description = strings.TrimSpace(v)
					}
					if rule.ID != "" && rule.Behavior != "" && rule.Tool != "" {
						perm.Rules = append(perm.Rules, rule)
					}
				}
			}
		}
		doc.Permissions = perm
	}

	// ── pass-through sections (unknown / rarely accessed as typed) ────────────
	passThrough := []string{
		"skills", "memory", "update", "wizard", "pairing", "logging", "managed_settings",
	}
	for _, key := range passThrough {
		if v, ok := raw[key]; ok {
			doc.Extra[key] = v
		}
	}

	// Clean up empty extras.
	if len(doc.Extra) == 0 {
		doc.Extra = nil
	}
	return doc
}

// ──────────────────────────────────────────────────────────────────────────────
// helpers
// ──────────────────────────────────────────────────────────────────────────────

// parseAgentConfigList converts a []any (from JSON unmarshalling) into a typed
// AgentsConfig slice.  Unknown fields are silently ignored to stay forward-compatible.
func parseAgentConfigList(list []any) state.AgentsConfig {
	out := make(state.AgentsConfig, 0, len(list))
	for _, item := range list {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		ac := state.AgentConfig{}
		if v, ok := m["id"].(string); ok {
			ac.ID = strings.TrimSpace(v)
		}
		if v, ok := m["name"].(string); ok {
			ac.Name = strings.TrimSpace(v)
		}
		if v, ok := m["memory_profile"].(string); ok {
			ac.MemoryProfile = v
		}
		if v, ok := m["model"].(string); ok {
			ac.Model = strings.TrimSpace(v)
		}
		if v, ok := m["workspace_dir"].(string); ok {
			ac.WorkspaceDir = strings.TrimSpace(v)
		} else if v, ok := m["workspaceDir"].(string); ok {
			ac.WorkspaceDir = strings.TrimSpace(v)
		} else if v, ok := m["workspace"].(string); ok {
			ac.WorkspaceDir = strings.TrimSpace(v)
		}
		if v, ok := m["tool_profile"].(string); ok {
			ac.ToolProfile = strings.TrimSpace(v)
		} else if v, ok := m["toolProfile"].(string); ok {
			ac.ToolProfile = strings.TrimSpace(v)
		}
		if v, ok := m["provider"].(string); ok {
			ac.Provider = strings.TrimSpace(v)
		}
		if v, ok := m["system_prompt"].(string); ok {
			ac.SystemPrompt = strings.TrimSpace(v)
		} else if v, ok := m["systemPrompt"].(string); ok {
			ac.SystemPrompt = strings.TrimSpace(v)
		}
		if v, ok := m["memory_scope"].(string); ok {
			ac.MemoryScope = state.AgentMemoryScope(strings.TrimSpace(v))
		} else if v, ok := m["memoryScope"].(string); ok {
			ac.MemoryScope = state.AgentMemoryScope(strings.TrimSpace(v))
		}
		if v, ok := m["enabled_tools"].([]any); ok {
			for _, t := range v {
				if s, ok := t.(string); ok && strings.TrimSpace(s) != "" {
					ac.EnabledTools = append(ac.EnabledTools, strings.TrimSpace(s))
				}
			}
		}
		// fallback_models: ordered list of fallback model identifiers.
		if v, ok := m["fallback_models"].([]any); ok {
			for _, fm := range v {
				if s, ok := fm.(string); ok && strings.TrimSpace(s) != "" {
					ac.FallbackModels = append(ac.FallbackModels, strings.TrimSpace(s))
				}
			}
		} else if v, ok := m["fallbackModels"].([]any); ok {
			for _, fm := range v {
				if s, ok := fm.(string); ok && strings.TrimSpace(s) != "" {
					ac.FallbackModels = append(ac.FallbackModels, strings.TrimSpace(s))
				}
			}
		}
		// light_model: cheaper model for simple messages.
		if v, ok := m["light_model"].(string); ok {
			ac.LightModel = strings.TrimSpace(v)
		} else if v, ok := m["lightModel"].(string); ok {
			ac.LightModel = strings.TrimSpace(v)
		}
		// light_model_threshold: complexity score threshold for light model routing.
		if v, ok := toFloat64(m["light_model_threshold"]); ok {
			ac.LightModelThreshold = v
		} else if v, ok := toFloat64(m["lightModelThreshold"]); ok {
			ac.LightModelThreshold = v
		}
		if hb, ok := m["heartbeat"].(map[string]any); ok {
			if v, ok := hb["model"].(string); ok {
				ac.Heartbeat.Model = strings.TrimSpace(v)
			}
		}
		if v, ok := toInt(m["context_window"]); ok {
			ac.ContextWindow = v
		} else if v, ok := toInt(m["contextWindow"]); ok {
			ac.ContextWindow = v
		}
		if v, ok := toInt(m["max_context_tokens"]); ok {
			ac.MaxContextTokens = v
		} else if v, ok := toInt(m["maxContextTokens"]); ok {
			ac.MaxContextTokens = v
		}
		if v, ok := m["thinking_level"].(string); ok {
			ac.ThinkingLevel = strings.TrimSpace(v)
		} else if v, ok := m["thinkingLevel"].(string); ok {
			ac.ThinkingLevel = strings.TrimSpace(v)
		}
		if v, ok := toInt(m["turn_timeout_secs"]); ok {
			ac.TurnTimeoutSecs = v
		} else if v, ok := toInt(m["turnTimeoutSecs"]); ok {
			ac.TurnTimeoutSecs = v
		}
		if v, ok := toInt(m["max_agentic_iterations"]); ok {
			ac.MaxAgenticIterations = v
		} else if v, ok := toInt(m["maxAgenticIterations"]); ok {
			ac.MaxAgenticIterations = v
		}
		// OpenClaw compatibility: context_pruning (preserved as-is)
		if v, ok := m["context_pruning"].(map[string]any); ok {
			ac.ContextPruning = cloneAnyMap(v)
		} else if v, ok := m["contextPruning"].(map[string]any); ok {
			ac.ContextPruning = cloneAnyMap(v)
		}
		// OpenClaw compatibility: max_concurrent (preserved but not enforced)
		if v, ok := toInt(m["max_concurrent"]); ok {
			ac.MaxConcurrent = v
		} else if v, ok := toInt(m["maxConcurrent"]); ok {
			ac.MaxConcurrent = v
		}
		// dm_peers: list of Nostr pubkeys routed to this agent for DMs.
		if v, ok := m["dm_peers"].([]any); ok {
			for _, peer := range v {
				if s, ok := peer.(string); ok && strings.TrimSpace(s) != "" {
					ac.DmPeers = append(ac.DmPeers, strings.TrimSpace(s))
				}
			}
		} else if v, ok := m["dmPeers"].([]any); ok {
			for _, peer := range v {
				if s, ok := peer.(string); ok && strings.TrimSpace(s) != "" {
					ac.DmPeers = append(ac.DmPeers, strings.TrimSpace(s))
				}
			}
		}
		out = append(out, ac)
	}
	return out
}

func parseRawConfigMap(raw map[string]any) (state.ConfigDoc, error) {
	delete(raw, projectionKey)
	if errs := detectUnknownConfigKeys(raw); len(errs) > 0 {
		return state.ConfigDoc{}, fmt.Errorf("unsupported config fields:\n  - %s", strings.Join(errs, "\n  - "))
	}
	if fips, ok := raw["fips"].(map[string]any); ok {
		if enable, present := fips["gateway_enabled"]; present {
			if _, ok := enable.(bool); !ok {
				return state.ConfigDoc{}, fmt.Errorf("fips.gateway_enabled must be a boolean")
			}
		}
		if rawPeers, present := fips["gateway_allowed_peers"]; present {
			peers, ok := rawPeers.([]any)
			if !ok {
				return state.ConfigDoc{}, fmt.Errorf("fips.gateway_allowed_peers must be a list of public keys")
			}
			for i, peer := range peers {
				if key, ok := peer.(string); !ok || strings.TrimSpace(key) == "" {
					return state.ConfigDoc{}, fmt.Errorf("fips.gateway_allowed_peers[%d] must be a public key", i)
				}
			}
		}
	}
	if control, ok := raw["control"].(map[string]any); ok {
		if enabled, present := control["enforce_user_roles"]; present {
			if _, ok := enabled.(bool); !ok {
				return state.ConfigDoc{}, fmt.Errorf("control.enforce_user_roles must be bool")
			}
		}
	}
	doc := mapRawToConfigDoc(raw)
	if err := validateConcordChannelConfigs(doc.NostrChannels); err != nil {
		return state.ConfigDoc{}, err
	}
	if _, err := MemoryTeamsFromConfig(doc); err != nil {
		return state.ConfigDoc{}, err
	}
	if _, err := MemoryGraphSyncFromConfig(doc); err != nil {
		return state.ConfigDoc{}, err
	}
	return doc, nil
}

func validateConcordChannelConfigs(configs state.NostrChannelsConfig) error {
	for name, channel := range configs {
		path := "nostr_channels." + name
		if channel.Kind == state.NostrChannelKindConcord {
			if !lowerHex64(channel.CommunityID) {
				return fmt.Errorf("%s.community_id must be 64-character lowercase hex", path)
			}
			if channel.GroupAddress != "" || channel.CommunityAddress != "" {
				return fmt.Errorf("%s concord channels use community_id, not group_address/community_address", path)
			}
			if channel.ChannelID != "" && !lowerHex64(channel.ChannelID) {
				return fmt.Errorf("%s.channel_id must be 64-character lowercase hex", path)
			}
			if channel.Keys != "" && !(strings.HasPrefix(channel.Keys, "$") || strings.HasPrefix(channel.Keys, "env:") || strings.HasPrefix(channel.Keys, "secret:")) {
				return fmt.Errorf("%s.keys must be an env/secret reference", path)
			}
			continue
		}
		if channel.CommunityID != "" || channel.Keys != "" || channel.Channel != "" {
			return fmt.Errorf("%s community_id, keys, and channel are only valid for concord", path)
		}
	}
	return nil
}

func lowerHex64(value string) bool {
	if len(value) != 64 {
		return false
	}
	for _, ch := range value {
		if (ch < '0' || ch > '9') && (ch < 'a' || ch > 'f') {
			return false
		}
	}
	return true
}

func decodeMapIntoStruct(raw map[string]any, out any) bool {
	encoded, err := json.Marshal(raw)
	if err != nil {
		return false
	}
	return json.Unmarshal(encoded, out) == nil
}

func cloneAnyMap(in map[string]any) map[string]any {
	if in == nil {
		return nil
	}
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func detectUnknownConfigKeys(raw map[string]any) []string {
	var errs []string
	allowedTop := []string{
		"version", "dm", "relays", "agent", "control", "acp", "agents", "nostr_channels",
		"providers", "session", "storage", "heartbeat", "tts", "secrets", "cron",
		"hooks", "timeouts", "agent_list", "fleet_tasks", "fips", "extra", "channels", "plugins", "grpc",
		"skills", "memory", "update", "wizard", "pairing", "logging", "permissions", "managed_settings",
	}
	for key, value := range raw {
		if !slices.Contains(allowedTop, key) {
			errs = append(errs, key)
			continue
		}
		switch key {
		case "dm":
			errs = append(errs, detectUnknownMapKeys("dm", value, []string{"policy", "reply_scheme", "allow_from", "allowFrom", "allow_from_lists"})...)
		case "relays":
			errs = append(errs, detectUnknownMapKeys("relays", value, []string{"read", "write"})...)
		case "agent":
			errs = append(errs, detectUnknownMapKeys("agent", value, []string{"default_model", "thinking", "verbose", "default_autonomy", "default_authority"})...)
		case "control":
			errs = append(errs, detectUnknownMapKeys("control", value, []string{"require_auth", "allow_unauth_methods", "admins", "legacy_token_fallback", "enforce_user_roles"})...)
		case "acp":
			errs = append(errs, detectUnknownMapKeys("acp", value, []string{"transport", "peers"})...)
		case "session":
			errs = append(errs, detectUnknownMapKeys("session", value, []string{"ttl_seconds", "prune_after_days", "prune_idle_after_days", "prune_on_boot"})...)
		case "storage":
			errs = append(errs, detectUnknownMapKeys("storage", value, []string{"encrypt"})...)
		case "heartbeat":
			errs = append(errs, detectUnknownMapKeys("heartbeat", value, []string{"enabled", "interval_ms"})...)
		case "tts":
			errs = append(errs, detectUnknownMapKeys("tts", value, []string{"enabled", "provider", "voice"})...)
		case "cron":
			errs = append(errs, detectUnknownMapKeys("cron", value, []string{"enabled", "job_timeout_secs"})...)
		case "agent_list":
			errs = append(errs, detectUnknownMapKeys("agent_list", value, []string{"d", "relay", "auto_sync"})...)
		case "fleet_tasks":
			errs = append(errs, detectUnknownMapKeys("fleet_tasks", value, []string{
				"enabled", "trusted_pubkeys", "trusted_collection_pubkeys",
				"collection_sources", "relays", "max_future_skew_seconds",
				"claim_settlement_seconds",
			})...)
		case "fips":
			errs = append(errs, detectUnknownMapKeys("fips", value, []string{"enabled", "control_socket", "ipv6_control_socket", "agent_port", "control_port", "transport_pref", "peers", "conn_timeout", "reach_cache_ttl", "gateway_enabled", "gateway_allowed_peers"})...)
		case "grpc":
			errs = append(errs, detectUnknownGRPCKeys(value)...)
		case "extra":
			if extra, ok := value.(map[string]any); ok && extra["lightning"] != nil {
				errs = append(errs, detectUnknownLightningKeys(extra["lightning"])...)
			}
		case "hooks":
			errs = append(errs, detectUnknownMapKeys("hooks", value, []string{"enabled", "token", "allowed_agent_ids", "default_session_key", "allow_request_session_key", "mappings"})...)
		case "timeouts":
			errs = append(errs, detectUnknownMapKeys("timeouts", value, []string{
				"session_memory_extraction_secs", "session_compact_summary_secs", "grep_search_secs",
				"image_fetch_secs", "tool_chain_exec_secs", "git_ops_secs", "llm_provider_http_secs",
				"webhook_wake_secs", "webhook_agent_start_secs", "signer_connect_secs",
				"memory_persist_secs", "subagent_default_secs",
			})...)
		case "agents":
			errs = append(errs, detectUnknownAgentsKeys(value)...)
		case "nostr_channels":
			errs = append(errs, detectUnknownNostrChannelKeys(value)...)
		case "permissions":
			errs = append(errs, detectUnknownPermissionsKeys(value)...)
		case "managed_settings":
			errs = append(errs, detectUnknownMapKeys("managed_settings", value, []string{"disable_bypass_permissions_mode", "require_tool_approval", "managed_hooks_only", "allow_managed_permission_rules_only", "permissions", "locked_paths"})...)
		case "providers":
			errs = append(errs, detectUnknownProviderPromptCacheKeys(value)...)
		}
	}
	slices.Sort(errs)
	return errs
}

func detectUnknownMapKeys(path string, raw any, allowed []string) []string {
	m, ok := raw.(map[string]any)
	if !ok {
		return nil
	}
	var errs []string
	for key := range m {
		if !slices.Contains(allowed, key) {
			errs = append(errs, path+"."+key)
		}
	}
	return errs
}

func detectUnknownAgentsKeys(raw any) []string {
	var errs []string
	switch typed := raw.(type) {
	case []any:
		allowed := []string{
			"id", "name", "memory_profile", "model", "workspace", "workspace_dir", "workspaceDir", "agent_dir", "agentDir",
			"tool_profile", "toolProfile", "provider", "system_prompt", "systemPrompt",
			"system_prompt_override", "systemPromptOverride", "memory_scope", "memoryScope",
			"enabled_tools", "fallback_models", "fallbackModels", "light_model", "lightModel",
			"light_model_threshold", "lightModelThreshold", "heartbeat", "context_window",
			"contextWindow", "max_context_tokens", "maxContextTokens", "thinking_level",
			"thinkingLevel", "turn_timeout_secs", "turnTimeoutSecs", "dm_peers", "dmPeers",
			"max_agentic_iterations", "maxAgenticIterations", "context_pruning", "contextPruning",
			"max_concurrent", "maxConcurrent", "embedded_harness", "embeddedHarness",
			"thinking_default", "thinkingDefault", "verbose_default", "verboseDefault",
			"reasoning_default", "reasoningDefault", "fast_mode_default", "fastModeDefault",
			"skills", "memory_search", "memorySearch", "human_delay", "humanDelay",
			"skills_limits", "skillsLimits", "context_limits", "contextLimits",
			"identity", "group_chat", "groupChat", "subagents", "embedded_pi", "embeddedPi",
			"sandbox", "params", "tools", "runtime", "default",
		}
		for i, item := range typed {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			for key := range m {
				if !slices.Contains(allowed, key) {
					errs = append(errs, fmt.Sprintf("agents[%d].%s", i, key))
				}
			}
		}
	case map[string]any:
		for key := range typed {
			if !slices.Contains([]string{"defaults", "list"}, key) {
				errs = append(errs, "agents."+key)
			}
		}
		if defaults, ok := typed["defaults"].(map[string]any); ok {
			for key := range defaults {
				// Allow common openclaw agents.defaults fields
				allowedDefaults := []string{
					"model", "heartbeat", "workspace", "workspaceDir", "workspace_dir",
					"context_pruning", "contextPruning", "max_concurrent", "maxConcurrent",
					"skills", "thinking_default", "thinkingDefault", "verbose_default", "verboseDefault",
					"params", "embedded_harness", "embeddedHarness", "image_model", "imageModel",
					"pdf_model", "pdfModel", "models", "silent_reply", "silentReply",
					"repo_root", "repoRoot", "system_prompt_override", "systemPromptOverride",
					"skip_bootstrap", "skipBootstrap", "context_injection", "contextInjection",
					"bootstrap_max_chars", "bootstrapMaxChars", "experimental",
					"user_timezone", "userTimezone", "startup_context", "startupContext",
					"context_limits", "contextLimits", "time_format", "timeFormat",
					"envelope_timezone", "envelopeTimezone", "envelope_timestamp", "envelopeTimestamp",
					"envelope_elapsed", "envelopeElapsed", "context_tokens", "contextTokens",
					"cli_backends", "cliBackends", "llm", "compaction", "embedded_pi", "embeddedPi",
					"memory_search", "memorySearch", "elevated_default", "elevatedDefault",
					"block_streaming_default", "blockStreamingDefault", "block_streaming_break", "blockStreamingBreak",
					"block_streaming_chunk", "blockStreamingChunk", "block_streaming_coalesce", "blockStreamingCoalesce",
					"human_delay", "humanDelay", "timeout_seconds", "timeoutSeconds",
					"media_max_mb", "mediaMaxMb", "image_max_dimension_px", "imageMaxDimensionPx",
					"typing_interval_seconds", "typingIntervalSeconds", "typing_mode", "typingMode",
					"subagents", "sandbox", "reasoning_default", "reasoningDefault",
					"fast_mode_default", "fastModeDefault", "image_generation_model", "imageGenerationModel",
					"video_generation_model", "videoGenerationModel", "music_generation_model", "musicGenerationModel",
					"media_generation_auto_provider_fallback", "mediaGenerationAutoProviderFallback",
					"pdf_max_bytes_mb", "pdfMaxBytesMb", "pdf_max_pages", "pdfMaxPages",
					"silent_reply_rewrite", "silentReplyRewrite", "bootstrap_total_max_chars", "bootstrapTotalMaxChars",
					"bootstrap_prompt_truncation_warning", "bootstrapPromptTruncationWarning",
				}
				if !slices.Contains(allowedDefaults, key) {
					errs = append(errs, "agents.defaults."+key)
				}
			}
			if hb, ok := defaults["heartbeat"].(map[string]any); ok {
				// Allow all heartbeat subkeys (openclaw has many)
				_ = hb // Don't validate heartbeat subkeys, preserve for compatibility
			}
		}
		if list, ok := typed["list"].([]any); ok {
			errs = append(errs, detectUnknownAgentsKeys(list)...)
		}
	}
	return errs
}

func detectUnknownProviderPromptCacheKeys(raw any) []string {
	providers, ok := raw.(map[string]any)
	if !ok {
		return nil
	}
	allowedPromptCache := []string{"enabled", "backend", "dynamic_context_placement"}
	var errs []string
	for name, item := range providers {
		pm, ok := item.(map[string]any)
		if !ok {
			continue
		}
		promptCacheRaw, exists := pm["prompt_cache"]
		if !exists {
			continue
		}
		promptCache, ok := promptCacheRaw.(map[string]any)
		if !ok {
			errs = append(errs, "providers."+name+".prompt_cache")
			continue
		}
		for key := range promptCache {
			if !slices.Contains(allowedPromptCache, key) {
				errs = append(errs, "providers."+name+".prompt_cache."+key)
			}
		}
	}
	return errs
}

func detectUnknownNostrChannelKeys(raw any) []string {
	m, ok := raw.(map[string]any)
	if !ok {
		return nil
	}
	allowed := []string{"kind", "enabled", "group_address", "community_address", "community_id", "keys", "channel", "channel_id", "relays", "agent_id", "tags", "config", "allow_from"}
	var errs []string
	for name, item := range m {
		cm, ok := item.(map[string]any)
		if !ok {
			continue
		}
		for key := range cm {
			if !slices.Contains(allowed, key) {
				errs = append(errs, "nostr_channels."+name+"."+key)
			}
		}
	}
	return errs
}

func detectUnknownPermissionsKeys(raw any) []string {
	m, ok := raw.(map[string]any)
	if !ok {
		return nil
	}
	allowedTop := []string{"default_behavior", "audit_enabled", "agents", "rules"}
	allowedAgentFields := []string{"behavior", "deny_patterns", "ask_patterns", "allowed_tools", "allow_categories"}
	allowedRuleFields := []string{"id", "behavior", "tool", "content", "category", "origin", "origin_name", "originName", "agent", "description"}

	var errs []string
	for key, value := range m {
		if !slices.Contains(allowedTop, key) {
			errs = append(errs, "permissions."+key)
			continue
		}
		switch key {
		case "agents":
			if agentsMap, ok := value.(map[string]any); ok {
				for agentID, agentVal := range agentsMap {
					if am, ok := agentVal.(map[string]any); ok {
						for akey := range am {
							if !slices.Contains(allowedAgentFields, akey) {
								errs = append(errs, "permissions.agents."+agentID+"."+akey)
							}
						}
					}
				}
			}
		case "rules":
			if rulesArr, ok := value.([]any); ok {
				for i, ruleVal := range rulesArr {
					if rm, ok := ruleVal.(map[string]any); ok {
						for rkey := range rm {
							if !slices.Contains(allowedRuleFields, rkey) {
								errs = append(errs, fmt.Sprintf("permissions.rules[%d].%s", i, rkey))
							}
						}
					}
				}
			}
		}
	}
	return errs
}

func toInt(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int8:
		return int(n), true
	case int16:
		return int(n), true
	case int32:
		return int(n), true
	case int64:
		return int(n), true
	case uint:
		return int(n), true
	case uint8:
		return int(n), true
	case uint16:
		return int(n), true
	case uint32:
		return int(n), true
	case uint64:
		return int(n), true
	case float32:
		return int(n), true
	case float64:
		return int(n), true
	default:
		return 0, false
	}
}

func toFloat64(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	default:
		return 0, false
	}
}

func toStringSlice(v any) []string {
	switch typed := v.(type) {
	case []string:
		return typed
	case []any:
		out := make([]string, 0, len(typed))
		for _, item := range typed {
			if s, ok := item.(string); ok {
				if t := strings.TrimSpace(s); t != "" {
					out = append(out, t)
				}
			}
		}
		return out
	}
	return nil
}
