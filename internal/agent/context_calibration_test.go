package agent

import (
	"context"
	"testing"
)

type scriptedBudgetProvider struct {
	inputMultiplier int64
	output          int64
}

func (p scriptedBudgetProvider) Chat(_ context.Context, messages []LLMMessage, tools []ToolDefinition, _ ChatOptions) (*LLMResponse, error) {
	return &LLMResponse{Content: "answer", Usage: ProviderUsage{
		InputTokens:  int64(estimateTotalTokens(messages, tools)) * p.inputMultiplier,
		OutputTokens: p.output,
	}}, nil
}

func TestContextCalibrationUsesComparableProviderUsage(t *testing.T) {
	ctx := context.Background()
	turn := Turn{UserText: "estimate this request", ContextWindowTokens: 65536, contextCalibration: new(contextCalibration)}
	cold, _ := TurnContextBudget(turn)
	for range 4 {
		if _, err := generateWithAgenticLoop(ctx, scriptedBudgetProvider{10, 10000}, turn, "", "fixture"); err != nil {
			t.Fatal(err)
		}
	}
	warm, _ := TurnContextBudget(turn)
	if warm.EstimateScale != 1.68359375 || warm.OutputReserveTokens <= cold.OutputReserveTokens ||
		warm.FixedInputTokens <= cold.FixedInputTokens || warm.InputLimit() >= cold.InputLimit() {
		t.Fatalf("cold=%+v warm=%+v", cold, warm)
	}
	if _, err := generateWithAgenticLoop(ctx, scriptedBudgetProvider{}, turn, "", "fixture"); err != nil {
		t.Fatal(err)
	}
	if got, _ := TurnContextBudget(turn); got != warm {
		t.Fatalf("missing usage changed the budget: %+v", got)
	}

	// The same runtime preserves observations through tool filtering, but
	// changing either model or credential ring uses an independent sample.
	rt, err := NewProviderRuntime(EchoProvider{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	route := func(ring *KeyRing, model string) *contextCalibration {
		pinned := rt.WithProvider(&RotatingProvider{Ring: ring, calibrationRoute: model}).(*ProviderRuntime)
		pinned.PrepareContextBudget(&turn)
		return turn.contextCalibration
	}
	a, b := new(KeyRing), new(KeyRing)
	first := route(a, "model-a")
	first.observe(200, 400, 100)
	if route(a, "model-a") != first || route(a, "model-b") == first || route(b, "model-a") == first {
		t.Fatal("calibration must be isolated by model and credential profile")
	}
}
