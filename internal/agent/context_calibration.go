package agent

import (
	"math"
	"sync"

	ctxengine "metiq/internal/context"
)

// One calibration belongs to one runtime route (model and credential profile).
// No samples are persisted. Only complete, comparable individual requests are
// eligible; aggregate turn usage and opaque continuation inputs are not.
type contextCalibration struct {
	mu     sync.Mutex
	input  float64
	output float64
}

func (c *contextCalibration) observe(rawInput int, input, output int64) {
	if c == nil || rawInput <= 0 || input <= 0 || output < 0 {
		return
	}
	ratio := math.Min(2, math.Max(.75, float64(input)/float64(rawInput)))
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.input == 0 {
		c.input = 1
	}
	c.input += (ratio - c.input) / 4
	c.output += (math.Min(float64(output), 65536) - c.output) / 4
}

// Images are not counted by the text estimator. Their usage is therefore
// unsuitable for calibrating later text requests.
func comparableInputEstimate(messages []LLMMessage, tools []ToolDefinition) int {
	for _, message := range messages {
		if len(message.Images) != 0 {
			return 0
		}
	}
	return estimateTotalTokens(messages, tools)
}

func (c *contextCalibration) adjust(b ctxengine.ContextBudget) ctxengine.ContextBudget {
	if c == nil {
		return b
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	b.EstimateScale = c.input
	// Usage can grow the output reserve, but never shrink the configured floor.
	b.OutputReserveTokens = max(b.OutputReserveTokens, min(b.WindowTokens/4, int(math.Ceil(c.output))))
	return b
}

// PrepareContextBudget binds admission to the same calibration this runtime
// uses for its provider calls.
func (r *ProviderRuntime) PrepareContextBudget(turn *Turn) {
	turn.contextCalibration = r.calibration
}

func turnRequestBudget(turn Turn) ctxengine.ContextBudget {
	return turn.contextCalibration.adjust(requestContextBudget(turn.ContextWindowTokens, turn.MaxOutputTokens))
}

func preflightTurnRequest(turn Turn, messages []LLMMessage, tools []ToolDefinition) PreflightResult {
	return enforceRequestContextBudget(messages, tools, turnRequestBudget(turn), turn.MaxOutputTokens, DefaultCriticalToolNames(), nil)
}

type calibrationRoute struct {
	ring  *KeyRing
	route string
}

func (s *runtimeLifecycleState) contextCalibration(key calibrationRoute) *contextCalibration {
	s.mu.Lock()
	defer s.mu.Unlock()
	if current := s.calibrations[key]; current != nil {
		return current
	}
	if len(s.calibrations) >= 64 {
		clear(s.calibrations)
	}
	if s.calibrations == nil {
		s.calibrations = make(map[calibrationRoute]*contextCalibration)
	}
	current := new(contextCalibration)
	s.calibrations[key] = current
	return current
}
