package agent

import (
	"context"
	"strings"
	"testing"
)

func TestSkillCommandUsesSessionExecutorWithoutModel(t *testing.T) {
	registry := NewToolRegistry()
	called := 0
	registry.RegisterWithDef("demo", func(_ context.Context, args map[string]any) (string, error) {
		called++
		return args["command"].(string), nil
	}, ToolDefinition{Name: "demo", Parameters: ToolParameters{Type: "object", Properties: map[string]ToolParamProp{"command": {Type: "string"}}}})
	rt, err := NewProviderRuntime(EchoProvider{}, FilteredToolExecutor(registry, map[string]bool{"demo": true}))
	if err != nil {
		t.Fatal(err)
	}
	call := &ToolCall{Name: "demo", Args: map[string]any{"command": "raw  string"}}
	turn := Turn{UserText: "/demo raw  string", SkillCommand: call, SkillTools: map[string]bool{}}
	if _, err := rt.ProcessTurn(context.Background(), turn); err == nil || called != 0 {
		t.Fatal("empty scope did not deny dispatch")
	}
	turn.SkillTools = map[string]bool{"demo": true, "denied": true}
	result, err := rt.ProcessTurn(context.Background(), turn)
	if err != nil || called != 1 || !strings.Contains(result.Text, "raw  string") || len(result.ToolTraces) != 1 {
		t.Fatalf("dispatch: %+v %v (called %d)", result, err, called)
	}
	call.Name = "denied"
	if _, err := rt.ProcessTurn(context.Background(), turn); err == nil || called != 1 {
		t.Fatal("skill widened the session tool set")
	}
}
