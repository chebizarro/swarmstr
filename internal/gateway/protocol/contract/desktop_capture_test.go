package contract_test

import (
	"os"
	"path/filepath"
	"testing"
)

// Captures use the server-step grammar, but aren't scripted conformance
// scenarios: calls span multiple authenticated clients and fixture services.
func TestDesktopRPCCaptures(t *testing.T) {
	for _, version := range []string{"current", "previous"} {
		t.Run(version, func(t *testing.T) {
			for _, fixture := range []struct {
				file    string
				anchors []string
			}{
				{"wire.jsonl", []string{"agent", "chat.history", "sessions.patch", "tasks.create", "question.resolve", "plugins.uiDescriptors", "skills.upload.commit", "mcp.put", "device.token.rotate"}},
				{"handlers.jsonl", []string{"setup.verify", "setup.activate", "artifacts.download", "environments.create", "plugins.uiDescriptors", "channels.pairing.approve", "channels.pairing.dismiss"}},
				{"steering.jsonl", []string{"sessions.steerTarget", "sessions.steerActive", "chat.steerNow"}},
				{"cron.jsonl", []string{"cron.history"}},
			} {
				t.Run(fixture.file, func(t *testing.T) {
					path := filepath.Join("../../../../docs/protocols/schema/gateway-v4/traces/desktop-w1.1", version, fixture.file)
					raw, err := os.ReadFile(path)
					if err != nil {
						t.Fatal(err)
					}
					server, client := parseTrace(t, raw)
					if len(server) != 1 || len(client) != 0 {
						t.Fatal("expected one server capture stream")
					}
					seen := make(map[string]bool)
					success := make(map[string]bool)
					var request traceStep
					for _, step := range server[1] {
						switch step.Op {
						case "expect":
							if request.ID != "" || step.ID == "" || seen[step.ID] || step.Method == "" || len(step.Params) == 0 {
								t.Fatalf("invalid request %s for %s", step.ID, step.Method)
							}
							seen[step.ID], request = true, step
						case "reply":
							if request.ID == "" || step.ID != request.ID || (step.Error == "") == (len(step.Payload) == 0) {
								t.Fatalf("unpaired or ambiguous reply %s", step.ID)
							}
							if step.Error == "" {
								success[request.Method] = true
							}
							request = traceStep{}
						case "push":
							if step.Event == "" || len(step.Payload) == 0 {
								t.Fatal("malformed event capture")
							}
						default:
							t.Fatalf("unexpected capture operation %q", step.Op)
						}
					}
					if request.ID != "" {
						t.Fatalf("unanswered request: %s", request.ID)
					}
					for _, method := range fixture.anchors {
						if !success[method] {
							t.Errorf("missing successful capture for %s", method)
						}
					}
				})
			}
		})
	}
}
