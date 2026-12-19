package agent

import (
	"context"
	"testing"
)

func TestRunSteeringControlCancelsOnlyInterruptibleToolContext(t *testing.T) {
	parent, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := &RunSteeringControl{}
	executor := &mockToolExecutor{traits: map[string]ToolTraits{
		"safe":  {InterruptBehavior: ToolInterruptBehaviorCancel},
		"write": {InterruptBehavior: ToolInterruptBehaviorBlock},
	}}
	child, finish := c.beginTools(parent, executor, []ToolCall{{Name: "safe"}, {Name: "write"}})
	if status, tools := c.SteerNow(); status != "blocked" || len(tools) != 2 || child.Err() != nil {
		t.Fatalf("mixed tool batch: %q %v %v", status, tools, child.Err())
	}
	finish()
	child, finish = c.beginTools(parent, executor, []ToolCall{{Name: "safe"}})
	defer finish()
	if status, tools := c.SteerNow(); status != "interrupted" || len(tools) != 1 || tools[0] != "safe" {
		t.Fatalf("safe batch: %q %v", status, tools)
	}
	if child.Err() == nil || parent.Err() != nil {
		t.Fatalf("canceled child=%v parent=%v", child.Err(), parent.Err())
	}
	finish()
	if status, _ := c.SteerNow(); status != "idle" {
		t.Fatalf("settled tool batch: %q", status)
	}
}
