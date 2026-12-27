// Package turnhooks defines the optional lifecycle callbacks of an agent turn.
package turnhooks

import "context"

type Invoker interface {
	OnBeforeAgentStart(context.Context, BeforeAgentStartEvent) (rejected bool, reason string, err error)
	OnAgentEnd(context.Context, AgentEndEvent) error
	OnSessionStart(context.Context, SessionStartEvent) error
	OnSessionEnd(context.Context, SessionEndEvent) error
	EmitBeforeToolCall(context.Context, BeforeToolCallEvent) (*BeforeToolCallResult, error)
	AfterToolCall(context.Context, AfterToolCallEvent) error
}

type BaseEvent struct {
	SessionID string         `json:"session_id,omitempty"`
	TurnID    string         `json:"turn_id,omitempty"`
	AgentID   string         `json:"agent_id,omitempty"`
	Trace     map[string]any `json:"trace,omitempty"`
}

type BeforeAgentStartEvent struct {
	BaseEvent
	UserText  string         `json:"user_text,omitempty"`
	ChannelID string         `json:"channel_id,omitempty"`
	SenderID  string         `json:"sender_id,omitempty"`
	Metadata  map[string]any `json:"metadata,omitempty"`
}

type AgentEndEvent struct {
	BaseEvent
	Outcome    string         `json:"outcome,omitempty"`
	StopReason string         `json:"stop_reason,omitempty"`
	Text       string         `json:"text,omitempty"`
	Error      string         `json:"error,omitempty"`
	Usage      map[string]any `json:"usage,omitempty"`
	Metadata   map[string]any `json:"metadata,omitempty"`
}

type BeforeToolCallEvent struct {
	BaseEvent
	ToolName   string         `json:"tool_name"`
	ToolCallID string         `json:"tool_call_id,omitempty"`
	Args       map[string]any `json:"args,omitempty"`
	Metadata   map[string]any `json:"metadata,omitempty"`
}

type BeforeToolCallResult struct {
	Approved        bool           `json:"approved"`
	RejectionReason string         `json:"rejection_reason,omitempty"`
	MutatedArgs     map[string]any `json:"mutated_args,omitempty"`
}

type AfterToolCallEvent struct {
	BaseEvent
	ToolName   string         `json:"tool_name"`
	ToolCallID string         `json:"tool_call_id,omitempty"`
	Args       map[string]any `json:"args,omitempty"`
	Result     string         `json:"result,omitempty"`
	Error      string         `json:"error,omitempty"`
	DurationMS int64          `json:"duration_ms,omitempty"`
	Metadata   map[string]any `json:"metadata,omitempty"`
}

type SessionStartEvent struct {
	SessionID   string         `json:"session_id"`
	ChannelID   string         `json:"channel_id,omitempty"`
	AgentID     string         `json:"agent_id,omitempty"`
	InitiatorID string         `json:"initiator_id,omitempty"`
	Metadata    map[string]any `json:"metadata,omitempty"`
}

type SessionEndEvent struct {
	SessionID string         `json:"session_id"`
	ChannelID string         `json:"channel_id,omitempty"`
	AgentID   string         `json:"agent_id,omitempty"`
	Reason    string         `json:"reason,omitempty"`
	Metadata  map[string]any `json:"metadata,omitempty"`
}
