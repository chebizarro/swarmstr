package agent

import (
	"fmt"
	"strings"
)

// ReasoningPolicy retains the settings until the actual model and API are known.
type ReasoningPolicy struct {
	TurnLevel, SessionLevel, AgentLevel string
}

// Level reports the selected setting and whether it came from the current turn.
func (p ReasoningPolicy) Level() (level string, explicit bool) {
	for i, value := range []string{p.TurnLevel, p.SessionLevel, p.AgentLevel} {
		value = strings.ToLower(strings.TrimSpace(value))
		if value != "" && value != "inherit" {
			return value, i == 0
		}
	}
	return "", false
}

func NormalizeReasoningLevel(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	switch value {
	case "inherit", "off", "minimal", "low", "medium", "high", "xhigh", "max", "adaptive":
		return value
	}
	return ""
}

type reasoningModel struct {
	budgets              map[string]int
	minBudget, maxBudget int
	efforts              map[string]string
	adaptive             bool
}

type resolvedReasoning struct {
	budget    int
	budgetSet bool
	effort    string
	adaptive  bool
}

func resolveReasoning(api, model string, opts ChatOptions) (resolvedReasoning, error) {
	spec, known := reasoningCatalog[api][strings.ToLower(strings.TrimSpace(model))]
	level, explicit := opts.Reasoning.Level()
	if level != "" && NormalizeReasoningLevel(level) == "" {
		return resolvedReasoning{}, fmt.Errorf("invalid reasoning level %q", level)
	}
	if level == "off" {
		effort, _ := spec.efforts[level]
		budget, ok := spec.budgets[level]
		return resolvedReasoning{effort: effort, budget: budget, budgetSet: ok}, nil
	}
	unsupported := func() (resolvedReasoning, error) {
		if explicit || (known && level != "") {
			return resolvedReasoning{}, fmt.Errorf("reasoning level %q unsupported by %s model %q", level, api, model)
		}
		return resolvedReasoning{}, nil
	}
	if level == "adaptive" && spec.adaptive {
		return resolvedReasoning{adaptive: true}, nil
	}
	if effort, ok := spec.efforts[level]; ok {
		return resolvedReasoning{effort: effort, adaptive: spec.adaptive}, nil
	}
	budget, budgetSet := spec.budgets[level]
	if level == "" && opts.ThinkingBudget > 0 && spec.maxBudget > 0 {
		budget, budgetSet = opts.ThinkingBudget, true
	}
	if !budgetSet {
		return unsupported()
	}
	limit := spec.maxBudget
	if api == "anthropic" {
		maxTokens := opts.MaxTokens
		if maxTokens <= 0 {
			maxTokens = 4096
		}
		// Thinking shares the output cap; leave room for visible output.
		limit = min(limit, maxTokens-min(1024, maxTokens/2))
	}
	if limit < spec.minBudget {
		return resolvedReasoning{}, fmt.Errorf("output cap too small for reasoning on %s model %q", api, model)
	}
	return resolvedReasoning{budget: min(max(budget, spec.minBudget), limit), budgetSet: true}, nil
}
