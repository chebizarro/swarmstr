package precedence

// Behavior defines how a permission rule affects tool execution.
type Behavior string

const (
	// BehaviorAllow permits the operation without prompting.
	BehaviorAllow Behavior = "allow"
	// BehaviorAsk requires user confirmation before proceeding.
	BehaviorAsk Behavior = "ask"
	// BehaviorDeny blocks the operation entirely.
	BehaviorDeny Behavior = "deny"
)

// IsValid reports whether the behavior is a recognized value.
func (b Behavior) IsValid() bool {
	switch b {
	case BehaviorAllow, BehaviorAsk, BehaviorDeny:
		return true
	default:
		return false
	}
}

// Priority returns the precedence of this behavior (higher = takes precedence).
// deny > ask > allow
func (b Behavior) Priority() int {
	switch b {
	case BehaviorDeny:
		return 3
	case BehaviorAsk:
		return 2
	case BehaviorAllow:
		return 1
	default:
		return 0
	}
}
