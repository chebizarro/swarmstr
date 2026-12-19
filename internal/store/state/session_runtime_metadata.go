package state

import "strings"

// SessionRuntimeMetadata holds identifiers only. Credentials are resolved from
// daemon configuration, never copied into the session entry.
type SessionRuntimeMetadata struct {
	ProviderProfileID string `json:"provider_profile_id,omitempty"`
	ModelOverride     string `json:"model_override,omitempty"`
}

func (e SessionEntry) RuntimeMetadata() SessionRuntimeMetadata {
	return SessionRuntimeMetadata{ProviderProfileID: strings.TrimSpace(e.ProviderProfileID), ModelOverride: strings.TrimSpace(e.ModelOverride)}
}

func (m SessionRuntimeMetadata) Pinned() bool {
	return m.ProviderProfileID != "" || m.ModelOverride != ""
}

func (e *SessionEntry) SetRuntimeMetadata(m SessionRuntimeMetadata) {
	e.ProviderProfileID = strings.TrimSpace(m.ProviderProfileID)
	e.ModelOverride = strings.TrimSpace(m.ModelOverride)
}
