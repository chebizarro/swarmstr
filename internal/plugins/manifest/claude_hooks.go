package manifest

import (
	"fmt"
	"strings"
)

// ResolveClaudeHookEvent is shared by manifest normalization and the typed
// runtime adapter. Only events with emitters are accepted.
func ResolveClaudeHookEvent(event string) (string, error) {
	switch strings.TrimSpace(event) {
	case "PreToolUse":
		return "before_tool_call", nil
	case "PostToolUse":
		return "after_tool_call", nil
	case "Stop":
		return "agent_end", nil
	case "SessionStart":
		return "session_start", nil
	case "SessionEnd":
		return "session_end", nil
	case "SubagentStart":
		return "subagent_spawned", nil
	case "SubagentStop":
		return "subagent_ended", nil
	default:
		return "", fmt.Errorf("unsupported Claude hook event %q", event)
	}
}
