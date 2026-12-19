package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"slices"
	"testing"

	"metiq/internal/gateway/protocol"
	"metiq/internal/gateway/protocol/contractfixture"
)

func runNativeLive(t *testing.T, ctx context.Context, endpoint string, releaseSSE func()) {
	t.Helper()
	seed := make([]byte, 32)
	seed[0] = 42 // same synthetic identity preconfigured in the independent control ACL
	issuer := contractfixture.StartNative(t, ctx, hex.EncodeToString(seed))
	paired := contractfixture.StartNative(t, ctx, hex.EncodeToString(seed))
	grants := []string{protocol.MethodScopeOperatorRead, protocol.MethodScopeOperatorWrite, protocol.MethodScopeOperatorApprovals}
	dial := func(n *contractfixture.Native, scopes []string, field, credential string) {
		t.Helper()
		args := map[string]any{"endpoint": endpoint, "scopes": scopes}
		if field != "" {
			args["auth"] = map[string]string{field: credential}
		}
		raw := n.Require("dial", args)
		var hello struct {
			Protocol int
			Auth     struct {
				Role   string
				Scopes []string
			}
		}
		if err := json.Unmarshal(raw, &hello); err != nil || hello.Protocol != 4 || hello.Auth.Role != "operator" ||
			!slices.Equal(sortedCopy(hello.Auth.Scopes), sortedCopy(scopes)) {
			t.Fatalf("unexpected native grant: %s", raw)
		}
	}
	call := func(n *contractfixture.Native, method string, params any) json.RawMessage {
		t.Helper()
		r := n.Frame(n.Require("call", map[string]any{"method": method, "params": params}))
		if !r.OK {
			t.Fatalf("native %s rejected: %s", method, r.Error.Code)
		}
		return r.Payload
	}
	dial(issuer, append(slices.Clone(grants), protocol.MethodScopeOperatorAdmin), "token", "contract-fixture-shared")
	var pair struct{ Code string }
	if err := json.Unmarshal(call(issuer, "device.pair.code", map[string]any{"scopes": grants}), &pair); err != nil || pair.Code == "" {
		t.Fatal("native pairing code missing")
	}
	dial(paired, grants, "bootstrapToken", pair.Code)
	if r := paired.Do("call", map[string]any{"method": "device.pair.code", "params": map[string]any{"scopes": grants}}); r.Error != "scope" {
		t.Fatal("C client did not refuse an ungranted method")
	}
	names := []string{"chat", "exec.approval.requested", "exec.approval.resolved"}
	subscribe := func() { paired.Require("subscribe", map[string]any{"events": names}) }
	subscribe()
	var run struct {
		ID string `json:"run_id"`
	}
	if err := json.Unmarshal(call(paired, "agent", map[string]string{"session_id": "contract-live", "message": "Say contract ok"}), &run); err != nil || run.ID == "" {
		t.Fatal("daemon did not accept the C client's fixture run")
	}
	type delivered struct {
		Frame       json.RawMessage
		State, Text string
		Terminal    bool
	}
	event := func() (delivered, contractfixture.NativeFrame) {
		t.Helper()
		var ev delivered
		if err := json.Unmarshal(paired.Require("event", nil), &ev); err != nil {
			t.Fatal(err)
		}
		return ev, paired.Frame(ev.Frame)
	}
	for {
		ev, frame := event()
		if frame.Event != "chat" {
			continue
		}
		var payload struct{ RunID string }
		if err := json.Unmarshal(frame.Payload, &payload); err != nil {
			t.Fatal(err)
		}
		if payload.RunID != run.ID {
			continue
		}
		if ev.State == "delta" && ev.Text == "contract " {
			releaseSSE()
		}
		if ev.Terminal {
			if ev.State != "final" || ev.Text != "contract ok" {
				t.Fatalf("native terminal: %+v", ev)
			}
			break
		}
	}
	paired.Require("close", nil)
	var requested struct{ ID string }
	body := map[string]any{"command": "/bin/echo fixture", "command_argv": []string{"/bin/echo", "fixture"}, "timeout_ms": 30000}
	if err := json.Unmarshal(call(issuer, "exec.approval.request", body), &requested); err != nil || requested.ID == "" {
		t.Fatal("missing server-assigned native approval ID")
	}
	dial(paired, grants, "", "") // reload device token from C in-memory vault
	subscribe()
	var pending []struct{ ID string }
	if err := json.Unmarshal(call(paired, "exec.approval.list", map[string]any{}), &pending); err != nil ||
		!slices.ContainsFunc(pending, func(p struct{ ID string }) bool { return p.ID == requested.ID }) {
		t.Fatal("native reconnect omitted offline approval")
	}
	call(paired, "exec.approval.resolve", map[string]string{"id": requested.ID, "decision": "deny"})
	_, resolved := event()
	var decision struct{ ID, Decision string }
	if resolved.Event != "exec.approval.resolved" || json.Unmarshal(resolved.Payload, &decision) != nil ||
		decision.ID != requested.ID || decision.Decision != "deny" {
		t.Fatal("native approval resolution push did not match")
	}
	call(paired, "sessions.list", map[string]int{"limit": 10})
	paired.Require("close", nil)
	issuer.Require("close", nil)
	paired.Close()
	issuer.Close()
}

func sortedCopy(scopes []string) []string {
	out := slices.Clone(scopes)
	slices.Sort(out)
	return out
}
