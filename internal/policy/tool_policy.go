package policy

import (
	"strings"

	"metiq/internal/policy/toolpolicy"
)

type ToolPolicy = toolpolicy.ToolPolicy
type ToolPolicyRule = toolpolicy.ToolPolicyRule
type ToolPolicyRequest = toolpolicy.ToolPolicyRequest
type ToolPolicyDecision = toolpolicy.ToolPolicyDecision
type ToolPolicyAction = toolpolicy.ToolPolicyAction

const (
	ToolPolicyAllow = toolpolicy.ToolPolicyAllow
	ToolPolicyAsk   = toolpolicy.ToolPolicyAsk
	ToolPolicyDeny  = toolpolicy.ToolPolicyDeny
)

func firstNonEmptyString(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return "<unnamed>"
}
