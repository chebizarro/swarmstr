package contract_test

import (
	"os"
	"path/filepath"
	"testing"
)

var desktopCurrentSuccesses = []string{"mcp.auth.start", "mcp.auth.refresh", "sessions.messages.subscribe"}

// Captures use the server-step grammar, but aren't scripted conformance
// scenarios: calls span multiple authenticated clients and fixture services.
func TestDesktopRPCCaptures(t *testing.T) {
	for _, version := range []string{"current", "previous"} {
		t.Run(version, func(t *testing.T) {
			fixtures := []struct {
				file    string
				anchors []string
				pushes  []string
			}{
				{"wire.jsonl", []string{"agent", "chat.history", "sessions.patch", "tasks.create", "question.resolve", "plugins.uiDescriptors", "skills.upload.commit", "mcp.put", "device.token.rotate"}, []string{"tool.start", "tool.progress", "tool.result", "tool.error"}},
				{"handlers.jsonl", []string{"setup.verify", "setup.activate", "artifacts.download", "environments.create", "plugins.uiDescriptors", "channels.pairing.approve", "channels.pairing.dismiss"}, nil},
				{"steering.jsonl", []string{"sessions.steerTarget", "sessions.steerActive", "chat.steerNow"}, nil},
				{"cron.jsonl", []string{"cron.history"}, nil},
				{"management.jsonl", []string{"channels.start", "channels.stop", "channels.logout", "channels.join", "channels.leave", "node.pair.request", "node.pair.approve", "node.pair.reject", "node.describe", "node.pair.remove", "device.pair.approve", "device.pair.reject", "cron.run", "plugins.install", "plugins.inspect", "plugins.uninstall", "operator.input.resolve"}, []string{"operator.input.requested", "operator.input.resolved", "thinking.delta"}},
			}
			if version == "current" {
				fixtures = append(fixtures, struct {
					file            string
					anchors, pushes []string
				}{"oauth-subscription.jsonl", desktopCurrentSuccesses, []string{"chat"}})
			}
			for _, fixture := range fixtures {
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
					pushed := make(map[string]bool)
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
							pushed[step.Event] = true
						default:
							t.Fatalf("unexpected capture operation %q", step.Op)
						}
					}
					if request.ID != "" {
						t.Fatalf("unanswered request: %s", request.ID)
					}
					for _, event := range fixture.pushes {
						if !pushed[event] {
							t.Errorf("missing push for %s", event)
						}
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
