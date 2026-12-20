package editorbackend

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"testing"
	"time"

	"metiq/internal/acp"
	"metiq/internal/editoracp"
	"metiq/internal/sandbox"
)

// The executable is the Go test binary. No fixture install, credentials,
// external endpoint, shell, network, or sandbox bypass in production.
func TestAdapterFixture(t *testing.T) {
	scenario := os.Getenv("METIQ_W3_ACP_FIXTURE")
	if scenario == "" {
		return
	}
	scanner := bufio.NewScanner(os.Stdin)
	enc := json.NewEncoder(os.Stdout)
	send := func(f editoracp.Frame) {
		f.Version = "2.0"
		if enc.Encode(f) != nil {
			os.Exit(2)
		}
	}
	reply := func(id json.RawMessage, result any) {
		raw, _ := json.Marshal(result)
		send(editoracp.Frame{ID: id, Result: raw})
	}
	update := func(kind, text string) {
		params, _ := json.Marshal(map[string]any{"sessionId": "wire-1", "update": map[string]any{
			"sessionUpdate": kind, "content": editoracp.Text{Type: "text", Text: text},
		}})
		send(editoracp.Frame{Method: "session/update", Params: params})
	}
	var promptID json.RawMessage
	for scanner.Scan() {
		var f editoracp.Frame
		if json.Unmarshal(scanner.Bytes(), &f) != nil || f.Version != "2.0" {
			os.Exit(3)
		}
		switch f.Method {
		case "initialize":
			var in struct {
				ProtocolVersion    int
				ClientCapabilities map[string]any
			}
			if json.Unmarshal(f.Params, &in) != nil || in.ProtocolVersion != 1 || len(in.ClientCapabilities) != 0 {
				os.Exit(4)
			}
			caps := map[string]any{}
			if scenario == "codex" {
				caps["sessionCapabilities"] = map[string]any{"resume": struct{}{}}
			}
			if scenario == "claude" {
				caps["loadSession"] = true
			}
			reply(f.ID, map[string]any{"protocolVersion": 1, "agentCapabilities": caps})
		case "session/new", "session/resume", "session/load":
			var in struct {
				SessionID, CWD string
				MCPServers     []any
			}
			if json.Unmarshal(f.Params, &in) != nil || in.CWD == "" || in.MCPServers == nil || len(in.MCPServers) != 0 {
				os.Exit(5)
			}
			if f.Method != "session/new" {
				if in.SessionID != "wire-1" || (f.Method == "session/resume" && scenario != "codex") || (f.Method == "session/load" && scenario != "claude") {
					os.Exit(6)
				}
				reply(f.ID, struct{}{})
				continue
			}
			reply(f.ID, map[string]string{"sessionId": "wire-1"})
		case "session/prompt":
			var in struct {
				SessionID string
				Prompt    []editoracp.Text
			}
			if json.Unmarshal(f.Params, &in) != nil || in.SessionID != "wire-1" || len(in.Prompt) != 1 || in.Prompt[0].Type != "text" {
				os.Exit(7)
			}
			switch scenario {
			case "exit", "overflow":
				n := eventBudget
				if scenario == "overflow" {
					n++
				}
				for i := 0; i < n; i++ {
					update("agent_message_chunk", fmt.Sprint(i))
				}
				os.Exit(8)
			case "cancel", "allow", "deny":
				promptID = f.ID
				params, _ := json.Marshal(map[string]any{"sessionId": "wire-1", "toolCall": map[string]string{"toolCallId": "tool-1", "title": "fixture tool"},
					"options": []editoracp.PermissionOption{{ID: "always", Kind: "allow_always"}, {ID: "yes", Kind: "allow_once"}, {ID: "no", Kind: "reject_once"}},
				})
				send(editoracp.Frame{ID: json.RawMessage(`"fixture-permission"`), Method: "session/request_permission", Params: params})
			default:
				update("agent_thought_chunk", "thinking")
				if in.Prompt[0].Text == probePrompt {
					update("agent_message_chunk", "METIQ_ACP_READY")
				} else {
					update("agent_message_chunk", "answer")
				}
				reply(f.ID, map[string]string{"stopReason": "end_turn"})
				os.Exit(0)
			}
		case "":
			if string(f.ID) != `"fixture-permission"` {
				os.Exit(9)
			}
			var verdict editoracp.PermissionResult
			if json.Unmarshal(f.Result, &verdict) != nil || verdict.Outcome.Kind != "selected" {
				os.Exit(10)
			}
			want := "no"
			if scenario == "allow" {
				want = "yes"
			}
			if verdict.Outcome.ID != want {
				os.Exit(11)
			}
			reply(promptID, map[string]string{"stopReason": "end_turn"})
		default:
			os.Exit(12)
		}
	}
	os.Exit(0)
}

func fixture(t *testing.T, scenario string, review Reviewer) (*Backend, context.Context) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	t.Cleanup(cancel)
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	b := newBackend(ctx, scenario, func(ctx context.Context, _ string, in, out *os.File) error {
		cmd := exec.CommandContext(ctx, executable, "-test.run=^TestAdapterFixture$")
		cmd.Env = []string{"METIQ_W3_ACP_FIXTURE=" + scenario, "GORACE=atexit_sleep_ms=0"}
		cmd.Stdin, cmd.Stdout = in, out
		return cmd.Run()
	}, func(string) (string, string, error) { return "/fixture", "/fixture", nil }, review)
	t.Cleanup(b.Shutdown)
	return b, ctx
}

func openFixture(t *testing.T, ctx context.Context, b *Backend, resume string) acp.RuntimeHandle {
	t.Helper()
	h, err := b.EnsureSession(ctx, acp.EnsureInput{SessionKey: "local-key", ResumeSessionID: resume})
	if err != nil {
		t.Fatal(err)
	}
	return h
}
func runFixture(t *testing.T, ctx context.Context, b *Backend, h acp.RuntimeHandle) <-chan acp.RuntimeEvent {
	t.Helper()
	events, err := b.RunTurn(ctx, acp.TurnInput{Handle: h, Text: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	return events
}

func collect(t *testing.T, ctx context.Context, ch <-chan acp.RuntimeEvent) []acp.RuntimeEvent {
	t.Helper()
	var events []acp.RuntimeEvent
	for {
		select {
		case <-ctx.Done():
			t.Fatal("runtime event channel did not close")
		case event, ok := <-ch:
			if !ok {
				if len(events) == 0 || !events[len(events)-1].Kind.IsTerminal() {
					t.Fatal("final event is not terminal")
				}
				return events
			}
			if len(events) > 0 && events[len(events)-1].Kind.IsTerminal() {
				t.Fatal("event after terminal")
			}
			events = append(events, event)
		}
	}
}

func TestBackendTerminalOnProcessExit(t *testing.T) {
	for _, scenario := range []string{"exit", "overflow"} {
		t.Run(scenario, func(t *testing.T) {
			b, ctx := fixture(t, scenario, nil)
			h := openFixture(t, ctx, b, "")
			if h.RuntimeSessionName != "" || h.BackendSessionID != "" {
				t.Fatalf("persisted an unsupported identity: %+v", h)
			}
			b.mu.Lock()
			p := b.match(h)
			b.mu.Unlock()
			ch := runFixture(t, ctx, b, h)
			// Do not drain until the process and reader have both exited. The
			// entire nonterminal budget is occupied when the terminal is delivered.
			if err := await(ctx, p.done); err != nil {
				t.Fatal(err)
			}
			events := collect(t, ctx, ch)
			want := "adapter_disconnected"
			if scenario == "overflow" {
				want = "output_overflow"
			}
			if len(events) != eventBudget+1 || events[len(events)-1].Code != want {
				t.Fatalf("events=%d terminal=%+v", len(events), events[len(events)-1])
			}
		})
	}
}

func TestEditorBackendWireConformance(t *testing.T) {
	for _, vendor := range []string{"codex", "claude"} {
		t.Run(vendor, func(t *testing.T) {
			b, ctx := fixture(t, vendor, nil)
			if err := b.qualify(ctx); err != nil {
				t.Fatal(err)
			}
			h := openFixture(t, ctx, b, "")
			if h.SessionKey != "local-key" || h.BackendSessionID != "wire-1" {
				t.Fatalf("bad mapping: %+v", h)
			}
			if err := b.Close(ctx, acp.CloseInput{Handle: h}); err != nil {
				t.Fatal(err)
			}
			resumed := openFixture(t, ctx, b, h.BackendSessionID)
			if resumed.LocalGeneration == h.LocalGeneration {
				t.Fatal("generation reused")
			}
			if _, err := b.RunTurn(ctx, acp.TurnInput{Handle: h, Text: "old handle"}); err == nil {
				t.Fatal("stale generation accepted")
			}
			events := collect(t, ctx, runFixture(t, ctx, b, resumed))
			if len(events) != 3 || events[0].Stream != "thought" || events[1].Text != "answer" || events[2].StopReason != "end_turn" {
				t.Fatalf("invalid wire translation: %+v", events)
			}
		})
	}
}

func TestEditorBackendPermission(t *testing.T) {
	for _, verdict := range []string{"allow", "deny", "cancel"} {
		t.Run(verdict, func(t *testing.T) {
			asked, finished := make(chan struct{}), make(chan struct{})
			b, ctx := fixture(t, verdict, func(ctx context.Context, req acp.ApprovalRequest) bool {
				defer close(finished)
				close(asked)
				if verdict == "cancel" {
					<-ctx.Done()
					return true
				}
				return verdict == "allow" && req.ID == "tool-1"
			})
			h := openFixture(t, ctx, b, "")
			ch := runFixture(t, ctx, b, h)
			select {
			case <-asked:
			case <-ctx.Done():
				t.Fatal("review owner was not called")
			}
			if verdict == "cancel" {
				if err := b.Cancel(ctx, acp.CancelInput{Handle: h}); err != nil {
					t.Fatal(err)
				}
			}
			events := collect(t, ctx, ch)
			select {
			case <-finished:
			case <-ctx.Done():
				t.Fatal("review owner was not released")
			}
			want := "end_turn"
			if verdict == "cancel" {
				want = "cancelled"
			}
			if len(events) != 2 || events[0].Kind != acp.EventApprovalRequest || events[1].StopReason != want {
				t.Fatalf("invalid permission sequence: %+v", events)
			}
		})
	}
}

func TestUnsupportedVendorsAreNotRegistered(t *testing.T) {
	registry := acp.NewBackendRegistry()
	for _, cfg := range []Config{{Vendor: "unsupported"}, {Vendor: "codex", Version: "unpinned"}, {Vendor: "claude", Version: releases["claude"]}} {
		if _, err := Register(context.Background(), registry, cfg, sandbox.Config{}, nil); err == nil {
			t.Fatalf("registered unsupported adapter: %+v", cfg)
		}
		if _, err := registry.Require(cfg.Vendor); err == nil {
			t.Fatalf("unsupported adapter available: %v", cfg.Vendor)
		}
	}
}
