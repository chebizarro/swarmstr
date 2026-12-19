package subagent

import (
	"encoding/json"

	"metiq/internal/agent"
	"metiq/internal/sandbox"
)

// ManagedOptions is the immutable envelope used by daemon continuations.
// A nil tool list is unrestricted; an explicitly empty list denies all tools.
type ManagedOptions struct {
	Tools           []string                    `json:"tools"`
	History         []agent.ConversationMessage `json:"history,omitempty"`
	Sandbox         sandbox.SessionRequirement  `json:"sandbox,omitempty"`
	MemoryScope     string                      `json:"memory_scope,omitempty"`
	SystemPrompt    string                      `json:"system_prompt,omitempty"`
	TimeoutMS       int                         `json:"timeout_ms,omitempty"`
	MaxOutputTokens int                         `json:"max_output_tokens,omitempty"`
	OutputSchema    json.RawMessage             `json:"output_schema,omitempty"`
}
