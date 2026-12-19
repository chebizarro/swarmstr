package agent

import "testing"

func TestReasoningResolutionByModel(t *testing.T) {
	for _, tt := range []struct {
		name, api, model string
		policy           ReasoningPolicy
		legacy           int
		want             resolvedReasoning
		fail             bool
	}{
		{name: "turn wins", api: "openai-responses", model: "gpt-5.2", policy: ReasoningPolicy{"xhigh", "off", "low"}, want: resolvedReasoning{effort: "xhigh"}},
		{name: "session off wins", api: "openai-chat", model: "gpt-5.2", policy: ReasoningPolicy{"inherit", "off", "high"}, legacy: 2000, want: resolvedReasoning{effort: "none"}},
		{name: "agent adaptive", api: "anthropic", model: "claude-opus-4-6", policy: ReasoningPolicy{"inherit", "inherit", "adaptive"}, want: resolvedReasoning{adaptive: true}},
		{name: "visible reserve", api: "anthropic", model: "claude-sonnet-4-5", policy: ReasoningPolicy{TurnLevel: "max"}, want: resolvedReasoning{budget: 3072, budgetSet: true}},
		{name: "legacy minimum", api: "anthropic", model: "claude-sonnet-4-5", legacy: 1, want: resolvedReasoning{budget: 1024, budgetSet: true}},
		{name: "gemini off", api: "gemini", model: "gemini-2.5-flash", policy: ReasoningPolicy{TurnLevel: "off"}, want: resolvedReasoning{budgetSet: true}},
		{name: "provider default", api: "openai-responses", model: "gpt-5.2"},
		{name: "inherited incapable", api: "openai-responses", model: "gpt-4.1", policy: ReasoningPolicy{SessionLevel: "high"}},
		{name: "explicit incapable", api: "openai-responses", model: "gpt-4.1", policy: ReasoningPolicy{TurnLevel: "high"}, fail: true},
		{name: "adaptive incapable", api: "anthropic", model: "claude-sonnet-4-5", policy: ReasoningPolicy{TurnLevel: "adaptive"}, fail: true},
		{name: "internal levels not provider options", api: "openai-responses", model: "gpt-5.2", policy: ReasoningPolicy{TurnLevel: "persistent"}, fail: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := resolveReasoning(tt.api, tt.model, ChatOptions{Reasoning: tt.policy, ThinkingBudget: tt.legacy})
			if (err != nil) != tt.fail || got != tt.want {
				t.Fatalf("resolution: %+v, %v; want %+v (error=%v)", got, err, tt.want, tt.fail)
			}
		})
	}
}
