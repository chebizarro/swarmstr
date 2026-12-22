package channels

import (
	"testing"
	"time"
)

func TestResolveNostrRoomPolicy_Defaults(t *testing.T) {
	p := ResolveNostrRoomPolicy(nil)
	if p.RequireMention != nil {
		t.Error("requireMention should be unset (nil) by default")
	}
	if p.AllowBots != AllowBotsMentions {
		t.Errorf("allowBots default = %q, want mentions", p.AllowBots)
	}
	if !p.AckAsReaction {
		t.Error("ackAsReaction should default true")
	}
	if !p.ShouldReplyGate {
		t.Error("shouldReplyGate should default true")
	}
	if p.AmbientRespond || p.UnmentionedRoomEvent || p.EchoSuppression || p.CommitmentGuard || p.CommitmentEnforcement {
		t.Error("opt-in boolean knobs should default false")
	}
	if p.PairLoop != nil {
		t.Error("PairLoop should be nil when unset")
	}
	if p.PlanningOnlyContinuation {
		t.Error("PlanningOnlyContinuation should default false")
	}
}

func TestResolveNostrRoomPolicy_Typed(t *testing.T) {
	cfg := map[string]any{
		"requireMention":        false,
		"allowBots":             "off",
		"ambientPolicy":         "respond",
		"unmentionedInbound":    "room_event",
		"shouldReplyGate":       false,
		"ackAsReaction":         false,
		"echoSuppression":       true,
		"commitmentGuard":       true,
		"commitmentEnforcement": true,
	}
	p := ResolveNostrRoomPolicy(cfg)
	if p.RequireMention == nil || *p.RequireMention != false {
		t.Errorf("requireMention = %v, want ptr(false)", p.RequireMention)
	}
	if p.AllowBots != AllowBotsOff {
		t.Errorf("allowBots = %q, want off", p.AllowBots)
	}
	if !p.AmbientRespond {
		t.Error("ambientPolicy respond -> AmbientRespond true")
	}
	if !p.UnmentionedRoomEvent {
		t.Error("unmentionedInbound room_event -> true")
	}
	if p.AckAsReaction {
		t.Error("ackAsReaction false should opt out")
	}
	if p.ShouldReplyGate {
		t.Error("shouldReplyGate false should opt out")
	}
	if !p.EchoSuppression || !p.CommitmentGuard || !p.CommitmentEnforcement {
		t.Error("echoSuppression/commitmentGuard/commitmentEnforcement should be true")
	}
}

func TestResolveNostrRoomPolicy_PairLoopOverride(t *testing.T) {
	// JSON decodes numbers as float64.
	cfg := map[string]any{
		"botLoopProtection": map[string]any{
			"maxEventsPerWindow": float64(5),
			"windowSeconds":      float64(30),
			"enabled":            true,
		},
	}
	p := ResolveNostrRoomPolicy(cfg)
	if p.PairLoop == nil {
		t.Fatal("expected PairLoop override")
	}
	// Feed it through the settings resolver to confirm it takes effect.
	s := ResolvePairLoopGuardSettings(p.PairLoop, nil, true)
	if s.MaxEventsPerWindow != 5 {
		t.Errorf("maxEvents = %d, want 5", s.MaxEventsPerWindow)
	}
	if s.Window != 30*time.Second {
		t.Errorf("window = %v, want 30s", s.Window)
	}
	// cooldown falls back to builtin default (60s).
	if s.Cooldown != 60*time.Second {
		t.Errorf("cooldown = %v, want 60s (builtin fallback)", s.Cooldown)
	}
}

func TestResolveNostrRoomPolicy_EchoThreshold(t *testing.T) {
	p := ResolveNostrRoomPolicy(map[string]any{"echoSuppression": true, "echoSimilarityThreshold": float64(0.7)})
	if !p.EchoSuppression {
		t.Error("echoSuppression should be true")
	}
	if p.EchoThreshold != 0.7 {
		t.Errorf("EchoThreshold = %v, want 0.7", p.EchoThreshold)
	}
	// Out-of-range threshold is ignored (stays 0 -> suppressor default).
	p = ResolveNostrRoomPolicy(map[string]any{"echoSimilarityThreshold": float64(2)})
	if p.EchoThreshold != 0 {
		t.Errorf("out-of-range threshold must be ignored, got %v", p.EchoThreshold)
	}
}

func TestResolveNostrRoomPolicy_AllowBotsBoolCoercion(t *testing.T) {
	if ResolveNostrRoomPolicy(map[string]any{"allowBots": true}).AllowBots != AllowBotsAll {
		t.Error("allowBots true -> all")
	}
	if ResolveNostrRoomPolicy(map[string]any{"allowBots": false}).AllowBots != AllowBotsOff {
		t.Error("allowBots false -> off")
	}
}

func TestResolveNostrRoomPolicy_IgnoresGarbageTypes(t *testing.T) {
	// Wrong types must not panic and should fall back to defaults.
	cfg := map[string]any{
		"requireMention":    "yes",  // not a bool
		"ackAsReaction":     "yes",  // not a bool
		"ambientPolicy":     123,    // not a string
		"botLoopProtection": "nope", // not a map
	}
	p := ResolveNostrRoomPolicy(cfg)
	if p.RequireMention != nil {
		t.Error("non-bool requireMention must stay unset")
	}
	if p.AmbientRespond {
		t.Error("non-string ambientPolicy must stay default")
	}
	if !p.AckAsReaction {
		t.Error("non-bool ackAsReaction must retain the enabled default")
	}
	if p.PairLoop != nil {
		t.Error("non-map botLoopProtection must stay nil")
	}
}

// R6: taskEchoSuppression defaults to the room's echoSuppression opt-in, can be
// explicitly opted out (or on alone), and taskEchoSimilarityThreshold applies
// only inside (0, 1].
func TestResolveNostrRoomPolicy_TaskEchoSuppression(t *testing.T) {
	if p := ResolveNostrRoomPolicy(nil); p.TaskEchoSuppression || p.TaskEchoThreshold != 0 {
		t.Errorf("nil config: task echo must default off, got %+v", p)
	}
	if p := ResolveNostrRoomPolicy(map[string]any{"echoSuppression": true}); !p.TaskEchoSuppression {
		t.Error("echoSuppression=true must default taskEchoSuppression on")
	}
	if p := ResolveNostrRoomPolicy(map[string]any{"echoSuppression": true, "taskEchoSuppression": false}); p.TaskEchoSuppression {
		t.Error("explicit taskEchoSuppression=false must opt out")
	}
	if p := ResolveNostrRoomPolicy(map[string]any{"taskEchoSuppression": true}); !p.TaskEchoSuppression || p.EchoSuppression {
		t.Error("taskEchoSuppression=true must work without general echoSuppression")
	}
	p := ResolveNostrRoomPolicy(map[string]any{"echoSuppression": true, "taskEchoSimilarityThreshold": float64(0.6)})
	if p.TaskEchoThreshold != 0.6 {
		t.Errorf("taskEchoSimilarityThreshold=0.6 not resolved: %+v", p)
	}
	if p := ResolveNostrRoomPolicy(map[string]any{"taskEchoSimilarityThreshold": float64(1.5)}); p.TaskEchoThreshold != 0 {
		t.Errorf("out-of-range threshold must be ignored: %+v", p)
	}
}

func TestResolveNostrRoomPolicy_PlanningOnlyContinuation(t *testing.T) {
	// Default: missing key => false
	p := ResolveNostrRoomPolicy(nil)
	if p.PlanningOnlyContinuation {
		t.Error("nil config: PlanningOnlyContinuation should default false")
	}
	p = ResolveNostrRoomPolicy(map[string]any{})
	if p.PlanningOnlyContinuation {
		t.Error("empty config: PlanningOnlyContinuation should default false")
	}
	// CamelCase key => true
	p = ResolveNostrRoomPolicy(map[string]any{"planningOnlyContinuation": true})
	if !p.PlanningOnlyContinuation {
		t.Error("planningOnlyContinuation=true should set true")
	}
	// snake_case key => true
	p = ResolveNostrRoomPolicy(map[string]any{"planning_only_continuation": true})
	if !p.PlanningOnlyContinuation {
		t.Error("planning_only_continuation=true should set true")
	}
	// CamelCase takes priority over snake_case
	p = ResolveNostrRoomPolicy(map[string]any{
		"planningOnlyContinuation":   false,
		"planning_only_continuation": true,
	})
	if p.PlanningOnlyContinuation {
		t.Error("camelCase false should override snake_case true")
	}
}
