package main

import (
	"context"
	"testing"

	subagentstore "metiq/internal/agent/subagent"
	pluginhooks "metiq/internal/plugins/hooks"
	pluginregistry "metiq/internal/plugins/registry"
)

func TestManagedSubagentHooksObserveCommittedRegistry(t *testing.T) {
	durable := subagentstore.NewRegistry()
	runs := newSubagentRegistryWithDurable(durable)
	invoker := pluginhooks.NewHookInvoker(nil, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runs.SetLifecycleEmitter(func(rec SubagentRecord) { emitManagedSubagentHook(ctx, invoker, rec) })
	var observed []string
	invoker.RegisterNative(pluginregistry.HookSubagentSpawned, "fixture-start", 0, func(_ context.Context, payload any) (any, error) {
		evt := payload.(pluginhooks.SubagentSpawnedEvent)
		stored, projected := durable.Get(evt.RunID), runs.Get(evt.RunID)
		if stored == nil || stored.ExecutionStatus != subagentstore.ExecutionRunning || projected == nil || projected.Status != "running" {
			t.Errorf("start before commit: durable=%+v projection=%+v", stored, projected)
		}
		observed = append(observed, "start")
		return map[string]any{"reject": true}, nil
	})
	invoker.RegisterNative(pluginregistry.HookSubagentEnded, "fixture-stop", 0, func(_ context.Context, payload any) (any, error) {
		evt := payload.(pluginhooks.SubagentEndedEvent)
		stored, projected := durable.Get(evt.RunID), runs.Get(evt.RunID)
		if stored == nil || stored.ExecutionStatus != subagentstore.ExecutionTerminal || projected == nil || projected.Status != "error" || evt.Outcome != "error" || evt.Error != "" {
			t.Errorf("stop before commit or unsanitized payload: durable=%+v projection=%+v payload=%+v", stored, projected, evt)
		}
		observed = append(observed, "stop")
		return map[string]any{"reject": true}, nil
	})
	_, err := runs.admit(subagentstore.SubagentRunRecord{RunID: "fixture", ChildSessionKey: "child", RequesterSessionKey: "parent", AgentID: "agent", Task: "fixture"}, 1)
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	runs.Finish("fixture", "", "private fixture failure detail")
	runs.Finish("fixture", "duplicate", "")
	if len(observed) != 2 || observed[0] != "start" || observed[1] != "stop" {
		t.Fatalf("observed transitions = %v", observed)
	}
}
