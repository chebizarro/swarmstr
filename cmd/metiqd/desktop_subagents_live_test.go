package main

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"metiq/pkg/metiqclient"
)

const desktopSubagentPrompt = "Hold the W7.5 subagent fixture until cancellation"

func verifyDesktopSubagents(ctx context.Context, t *testing.T, admin, reader *metiqclient.Client) {
	t.Helper()
	sub, err := admin.Subscribe(ctx, metiqclient.SubscriptionSpec{Events: []string{"task"}})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	call := func(client *metiqclient.Client, method string, params any) json.RawMessage {
		t.Helper()
		raw, err := client.Call(ctx, method, setupParams(t, params))
		if err != nil {
			t.Fatalf("%s: %v", method, err)
		}
		t.Logf("W7.5 subagents live: %s", method)
		return raw
	}
	const parent = "desktop-w75-subagent-parent"
	call(admin, "sessions.create", map[string]string{"key": parent})
	var spawned gatewaySubagent
	raw := call(admin, "sessions.spawn", map[string]string{"parent_session_id": parent, "message": desktopSubagentPrompt})
	if err := json.Unmarshal(raw, &spawned); err != nil || spawned.RunID == "" || spawned.Generation < 1 {
		t.Fatalf("spawn: %s (%v)", raw, err)
	}
	expectEvent := func(status string) {
		t.Helper()
		for {
			select {
			case event, ok := <-sub.Events:
				if !ok {
					t.Fatal("task subscription ended")
				}
				var item struct {
					Kind, Status string
					RunID        string `json:"runId"`
				}
				if json.Unmarshal(event.Payload, &item) == nil && item.Kind == "subagent" && item.RunID == spawned.RunID && item.Status == status {
					return
				}
			case <-ctx.Done():
				t.Fatalf("subagent %s invalidation: %v", status, ctx.Err())
			}
		}
	}
	inspect := func(status string) {
		t.Helper()
		raw := call(reader, "subagents.list", map[string]string{"parent_session_id": parent})
		var body struct{ Records []gatewaySubagent }
		if err := json.Unmarshal(raw, &body); err != nil || len(body.Records) != 1 || body.Records[0].RunID != spawned.RunID ||
			body.Records[0].Generation != spawned.Generation || body.Records[0].Status != status {
			t.Fatalf("list %s: %s (%v)", status, raw, err)
		}
	}
	expectEvent("running")
	inspect("running")
	target := map[string]any{"parent_session_id": parent, "run_id": spawned.RunID, "generation": spawned.Generation}
	if _, err := reader.Call(ctx, "subagents.stop", setupParams(t, target)); err == nil {
		t.Fatal("read-only operator stopped a subagent")
	}
	target["generation"] = spawned.Generation + 1
	if _, err := admin.Call(ctx, "subagents.stop", setupParams(t, target)); err == nil {
		t.Fatal("accepted a stale generation")
	} else {
		var rejection *metiqclient.GatewayError
		if !errors.As(err, &rejection) {
			t.Fatalf("stale did not return a gateway error: %v", err)
		}
		var details struct{ Resource string }
		if json.Unmarshal(rejection.Details, &details) != nil || details.Resource != "subagent:"+spawned.RunID {
			t.Fatalf("stale generation details: %s", rejection.Details)
		}
	}
	target["generation"] = spawned.Generation
	for _, priority := range []string{"normal", "urgent"} {
		steer := map[string]any{"parent_session_id": parent, "run_id": spawned.RunID, "generation": spawned.Generation, "text": "Fixture steer", "priority": priority}
		var reply struct{ Queued bool }
		if err := json.Unmarshal(call(admin, "subagents.steer", steer), &reply); err != nil || !reply.Queued {
			t.Fatalf("steer not queued: %v", err)
		}
	}
	var stop struct {
		CancellationRequested bool `json:"cancellation_requested"`
	}
	if err := json.Unmarshal(call(admin, "subagents.stop", target), &stop); err != nil || !stop.CancellationRequested {
		t.Fatalf("stop not requested: %v", err)
	}
	expectEvent("error")
	inspect("error")
}
