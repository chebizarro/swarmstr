package main

import (
	"context"
	"encoding/json"
	"metiq/internal/store/state"
	"metiq/pkg/metiqclient"
	"os"
	"testing"
)

const desktopTaskPlan = "desktop-w75-plan"

func seedDesktopTaskPlan(ctx context.Context, t *testing.T, relay string) string {
	t.Helper()
	signer := newMainTestKeyer(t).(mainTestKeyer)
	pub, err := signer.GetPublicKey(ctx)
	if err != nil {
		t.Fatal(err)
	}
	store, err := state.NewNostrStore(signer, []string{relay})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	repo := state.NewDocsRepository(store, pub.Hex())
	if _, err := repo.PutPlan(ctx, state.PlanSpec{PlanID: desktopTaskPlan, Title: "Desktop task plan", Status: state.PlanStatusDraft, Revision: 1, Steps: []state.PlanStep{{StepID: "one", Title: "Check fixture"}}}); err != nil {
		t.Fatal(err)
	}
	return signer.sk.Hex()
}

func verifyDesktopTasks(ctx context.Context, t *testing.T, client, reader *metiqclient.Client, workspace string) {
	t.Helper()
	if expected := os.Getenv("METIQ_W75_EXPECT_BUILD"); expected != "" && client.Features().ServerVersion != expected {
		t.Fatalf("W7.5 hello: got %q want %q", client.Features().ServerVersion, expected)
	}
	sub, err := client.Subscribe(ctx, metiqclient.SubscriptionSpec{Events: []string{"task", "board.changed", "task.suggestion"}})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	call := func(method string, params any) map[string]json.RawMessage {
		t.Helper()
		raw, err := client.Call(ctx, method, setupParams(t, params))
		if err != nil {
			t.Fatalf("%s: %v", method, err)
		}
		var result map[string]json.RawMessage
		if err := json.Unmarshal(raw, &result); err != nil {
			t.Fatalf("%s: %v", method, err)
		}
		t.Logf("W7.5 live: %s", method)
		return result
	}
	expectEvent := func(name string) {
		t.Helper()
		for {
			select {
			case event, ok := <-sub.Events:
				if !ok {
					t.Fatal("subscription ended")
				}
				if event.Name == name {
					return
				}
			case <-ctx.Done():
				t.Fatalf("waiting for %s: %v", name, ctx.Err())
			}
		}
	}
	var plan state.PlanSpec
	if err := json.Unmarshal(call("plans.get", map[string]string{"plan_id": desktopTaskPlan})["plan"], &plan); err != nil || plan.PlanID != desktopTaskPlan || len(plan.Steps) != 1 {
		t.Fatalf("plan: %+v %v", plan, err)
	}
	const id = "desktop-w75-task"
	ref := map[string]string{"task_id": id}
	taskOf := func(body map[string]json.RawMessage) state.TaskSpec {
		t.Helper()
		var task state.TaskSpec
		if err := json.Unmarshal(body["task"], &task); err != nil || task.TaskID != id {
			t.Fatalf("task: %+v %v", task, err)
		}
		return task
	}
	created := taskOf(call("tasks.create", map[string]any{"task": map[string]any{"task_id": id, "title": "Fixture", "instructions": "Verify desktop tasks", "plan_id": desktopTaskPlan}}))
	expectEvent("task")
	var tasks []state.TaskSpec
	if err := json.Unmarshal(call("tasks.list", map[string]string{"plan_id": desktopTaskPlan})["tasks"], &tasks); err != nil || len(tasks) != 1 || tasks[0].TaskID != id {
		t.Fatalf("tasks: %+v %v", tasks, err)
	}
	if taskOf(call("tasks.get", ref)).Revision != created.Revision {
		t.Fatal("unexpected authoritative revision")
	}
	edit := map[string]any{"task_id": id, "expected_revision": created.Revision, "changes": map[string]string{"title": "Edited fixture"}}
	if _, err := reader.Call(ctx, "tasks.update", setupParams(t, edit)); err == nil {
		t.Fatal("read-only operator wrote task")
	}
	if updated := taskOf(call("tasks.update", edit)); updated.Revision <= created.Revision || updated.Title != "Edited fixture" {
		t.Fatalf("update: %+v", updated)
	}
	expectEvent("task")
	if task := taskOf(call("tasks.resume", ref)); task.Status != state.TaskStatusReady || task.CurrentRunID == "" {
		t.Fatalf("resume: %+v", task)
	}
	if task := taskOf(call("tasks.cancel", ref)); task.Status != state.TaskStatusCancelled {
		t.Fatalf("cancel: %+v", task)
	}
	const session = "desktop-w75-board"
	for _, kind := range []string{"plugin", "html", "canvas-doc"} {
		content := map[string]any{"kind": kind}
		switch kind {
		case "plugin":
			content["pluginKind"] = "fixture:stats"
		case "html":
			content["html"] = "<p>Fixture</p>"
		case "canvas-doc":
			content["docId"] = "fixture"
		}
		call("board.widget.put", map[string]any{"sessionKey": session, "name": kind, "content": content})
	}
	expectEvent("board.changed")
	var widgets []struct {
		Kind string `json:"contentKind"`
	}
	if err := json.Unmarshal(call("board.get", map[string]string{"sessionKey": session})["widgets"], &widgets); err != nil || len(widgets) != 3 {
		t.Fatalf("widgets: %+v %v", widgets, err)
	}
	for _, action := range []string{"accept", "dismiss"} {
		call("taskSuggestions.create", map[string]string{"title": "Fixture " + action, "prompt": "Check a synthetic task", "tldr": "Synthetic task", "cwd": workspace, "sessionKey": session})
		expectEvent("task.suggestion")
		var pending []struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(call("taskSuggestions.list", map[string]string{"sessionKey": session})["suggestions"], &pending); err != nil || len(pending) != 1 || pending[0].ID == "" {
			t.Fatalf("suggestions: %+v %v", pending, err)
		}
		result := call("taskSuggestions."+action, map[string]string{"taskId": pending[0].ID})
		if (action == "accept" && len(result["key"]) <= 2) || (action == "dismiss" && string(result["dismissed"]) != "true") {
			t.Fatalf("%s: %s", action, result)
		}
		expectEvent("task.suggestion")
	}
}
