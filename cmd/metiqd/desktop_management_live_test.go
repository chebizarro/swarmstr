package main

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

	artifactspkg "metiq/internal/gateway/artifacts"
	"metiq/pkg/metiqclient"
)

// W7.6 uses an isolated workspace and a disabled fixture routine. This runs
// against the separate metiqd process, not the in-process handler captures.
func verifyDesktopManagement(ctx context.Context, t *testing.T, client *metiqclient.Client, workspace string) {
	t.Helper()
	call := func(method string, params any, keys ...string) map[string]json.RawMessage {
		t.Helper()
		raw := setupParams(t, params)
		reply, err := client.Call(ctx, method, raw)
		if err != nil {
			t.Fatalf("%s: %v", method, err)
		}
		var body map[string]json.RawMessage
		if err := json.Unmarshal(reply, &body); err != nil {
			t.Fatalf("%s: %v", method, err)
		}
		for _, key := range keys {
			if body[key] == nil {
				t.Fatalf("%s: missing %s", method, key)
			}
		}
		t.Logf("W7.6 live: %s", method)
		return body
	}
	empty := map[string]any{}
	call("health", empty, "ok")
	call("status", empty, "uptime_seconds")
	call("usage.status", empty, "totals")
	call("usage.cost", empty, "total_usd")
	call("diagnostics.doctor", empty, "checks")

	artifact, err := artifactspkg.NewStore(filepath.Join(workspace, ".metiq", "artifacts")).Put(artifactspkg.PutRequest{
		Type: "file", Title: "management-fixture.txt", MimeType: "text/plain",
		SessionKey: "desktop-fixture", Data: []byte("Synthetic artifact"),
	})
	if err != nil {
		t.Fatal(err)
	}
	call("artifacts.list", empty, "artifacts")
	artifactParams := map[string]string{"artifactId": artifact.ID}
	call("artifacts.get", artifactParams, "artifact")
	call("artifacts.download", artifactParams, "artifact", "data")

	const job = "desktop-w76-fixture"
	jobParams := map[string]string{"id": job}
	call("cron.add", map[string]any{"id": job, "schedule": "0 0 * * *", "method": "health", "enabled": false}, "job")
	call("cron.list", empty, "jobs")
	call("cron.get", jobParams, "id")
	call("cron.status", jobParams, "job")
	sub, err := client.Subscribe(ctx, metiqclient.SubscriptionSpec{Events: []string{"cron.tick", "cron.result"}})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	call("cron.run", jobParams, "run")
	call("cron.runs", jobParams, "runs")
	for _, name := range []string{"cron.tick", "cron.result"} {
		select {
		case event := <-sub.Events:
			if event.Name != name {
				t.Fatalf("wanted %s, got %s", name, event.Name)
			}
		case <-ctx.Done():
			t.Fatalf("waiting for %s: %v", name, ctx.Err())
		}
	}
	call("cron.remove", jobParams, "ok")
}
