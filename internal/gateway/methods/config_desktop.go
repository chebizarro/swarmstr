package methods

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"metiq/internal/config"
	"metiq/internal/policy"
	"metiq/internal/store/state"
)

type DesktopConfigField struct {
	Path      string   `json:"path"`
	Label     string   `json:"label"`
	Group     string   `json:"group"`
	Type      string   `json:"type"`
	Default   any      `json:"default,omitempty"`
	Enum      []string `json:"enum,omitempty"`
	Nullable  bool     `json:"nullable"`
	Sensitive bool     `json:"sensitive"`
	Restart   bool     `json:"restart"`
	Editable  bool     `json:"editable"`
}

type DesktopConfigSchema struct {
	SchemaVersion int                  `json:"schemaVersion"`
	Fields        []DesktopConfigField `json:"fields"`
}

type DesktopConfigSnapshot struct {
	Values   map[string]any `json:"values"`
	BaseHash string         `json:"baseHash"`
}

type desktopConfigField struct {
	DesktopConfigField
	read func(state.ConfigDoc) any
}

// Only leaf paths with verified config semantics belong here. In particular,
// never copy maps from the config into the wire projection.
var desktopConfigFields = []desktopConfigField{
	{DesktopConfigField{Path: "providers.openai.api_key", Label: "OpenAI credentials", Group: "Providers", Type: "string", Sensitive: true, Restart: true}, func(c state.ConfigDoc) any {
		p := c.Providers["openai"]
		return struct {
			Present bool `json:"present"`
		}{strings.TrimSpace(p.APIKey) != ""}
	}},
	{DesktopConfigField{Path: "agent.default_model", Label: "Default model", Group: "Models", Type: "string", Default: "", Restart: true, Editable: true}, func(c state.ConfigDoc) any { return c.Agent.DefaultModel }},
	{DesktopConfigField{Path: "talk.tts_provider", Label: "Read-aloud provider", Group: "Talk", Type: "string", Default: "", Editable: true}, func(c state.ConfigDoc) any { return talkDesktopString(c, "tts_provider") }},
	{DesktopConfigField{Path: "talk.voice_model", Label: "Read-aloud voice", Group: "Talk", Type: "string", Default: "", Editable: true}, func(c state.ConfigDoc) any { return talkDesktopString(c, "voice_model") }},
	{DesktopConfigField{Path: "talk.barge_in_sensitivity", Label: "Barge-in sensitivity (0–1)", Group: "Talk", Type: "number", Default: 0.5, Editable: true}, func(c state.ConfigDoc) any {
		value, _ := c.Extra["talk"].(map[string]any)
		if n, ok := value["barge_in_sensitivity"].(float64); ok && n >= 0 && n <= 1 {
			return n
		}
		return 0.5
	}},

	{DesktopConfigField{Path: "dm.policy", Label: "Direct message policy", Group: "DM Policy", Type: "enum", Default: policy.DMPolicyPairing, Enum: []string{policy.DMPolicyPairing, policy.DMPolicyAllowlist, policy.DMPolicyOpen, policy.DMPolicyDisabled}, Editable: true}, func(c state.ConfigDoc) any { return c.DM.Policy }},
	{DesktopConfigField{Path: "dm.reply_scheme", Label: "Reply scheme", Group: "DM Policy", Type: "enum", Default: "auto", Enum: []string{"auto", "nip17", "nip04"}, Editable: true}, func(c state.ConfigDoc) any { return c.DM.ReplyScheme }},
	{DesktopConfigField{Path: "control.enforce_user_roles", Label: "Enforce paired user roles", Group: "Runtime", Type: "bool", Default: false, Editable: true}, func(c state.ConfigDoc) any { return c.Control.EnforceUserRoles }},
	{DesktopConfigField{Path: "storage.encrypt", Label: "Encrypt state", Group: "Runtime", Type: "bool", Default: true, Editable: true}, func(c state.ConfigDoc) any { return c.StorageEncryptEnabled() }},
}

func talkDesktopString(cfg state.ConfigDoc, key string) string {
	raw, _ := cfg.Extra["talk"].(map[string]any)
	s, _ := raw[key].(string)
	return strings.TrimSpace(s)
}

func desktopConfigPathManaged(cfg state.ConfigDoc, path string) bool {
	managed, _ := config.ManagedSettingsFromConfig(cfg)
	for _, locked := range managed.LockedPaths {
		locked = strings.TrimSpace(locked)
		if path == locked || strings.HasPrefix(path, locked+".") {
			return true
		}
	}
	return false
}

func ProjectDesktopConfigSchema(cfg state.ConfigDoc) DesktopConfigSchema {
	out := DesktopConfigSchema{SchemaVersion: 1, Fields: make([]DesktopConfigField, 0, len(desktopConfigFields))}
	for _, spec := range desktopConfigFields {
		field := spec.DesktopConfigField
		field.Enum = append([]string(nil), field.Enum...)
		field.Editable = field.Editable && !desktopConfigPathManaged(cfg, field.Path)
		out.Fields = append(out.Fields, field)
	}
	return out
}

// CheckDesktopConfigBase uses the same normalized revision as desktopGet.
// The caller holds the runtime config commit lock when checking a write.
func CheckDesktopConfigBase(current state.ConfigDoc, base string) error {
	if !validDesktopConfigHash(base) {
		return fmt.Errorf("baseHash must be a lowercase config hash")
	}
	if current.Hash() != base {
		return &PreconditionConflictError{Resource: "config"}
	}
	return nil
}

func ApplyDesktopConfigChanges(cfg state.ConfigDoc, changes []ConfigDesktopChange) (state.ConfigDoc, error) {
	next := cfg
	for _, change := range changes {
		index := slices.IndexFunc(desktopConfigFields, func(f desktopConfigField) bool { return f.Path == change.Path })
		if index < 0 {
			return cfg, fmt.Errorf("unknown desktop config path")
		}
		field := desktopConfigFields[index]
		if !field.Editable || field.Sensitive || desktopConfigPathManaged(cfg, field.Path) {
			return cfg, fmt.Errorf("desktop config field %s is not editable", field.Path)
		}
		var value any
		if json.Unmarshal(change.Value, &value) != nil || !validDesktopConfigValue(field, value) {
			return cfg, fmt.Errorf("invalid value for desktop config field %s", field.Path)
		}
		if key, ok := strings.CutPrefix(field.Path, "talk."); ok {
			extra := maps.Clone(next.Extra)
			if extra == nil {
				extra = map[string]any{}
			}
			old, _ := extra["talk"].(map[string]any)
			talk := maps.Clone(old)
			if talk == nil {
				talk = map[string]any{}
			}
			talk[key] = value
			extra["talk"] = talk
			next.Extra = extra
			continue
		}
		var err error
		next, err = ApplyConfigSet(next, field.Path, value)
		if err != nil {
			return cfg, err
		}
	}
	return next, nil
}

func validDesktopConfigValue(field desktopConfigField, value any) bool {
	switch field.Type {
	case "number":
		n, ok := value.(float64)
		return ok && n >= 0 && n <= 1
	case "bool":
		_, ok := value.(bool)
		return ok
	case "string", "enum":
		s, ok := value.(string)
		return ok && !strings.Contains(s, config.RedactedValue) && (field.Type != "enum" || slices.Contains(field.Enum, s))
	default:
		return false
	}
}

func ProjectDesktopConfig(cfg state.ConfigDoc) DesktopConfigSnapshot {
	cfg = policy.NormalizeConfig(cfg)
	values := make(map[string]any, len(desktopConfigFields))
	for _, spec := range desktopConfigFields {
		values[spec.Path] = spec.read(cfg)
	}
	return DesktopConfigSnapshot{Values: values, BaseHash: cfg.Hash()}
}
