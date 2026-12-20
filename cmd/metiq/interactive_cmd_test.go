package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"metiq/internal/gateway/methods"
	"metiq/internal/gateway/protocol"
)

func TestGatewayCommandHelpGolden(t *testing.T) {
	const want = "Usage: metiq sessions fork <sessionKey> <entryId>\n" +
		"fork a session at a transcript entry\n" +
		"Gateway flags precede positional arguments:\n" +
		"  -bootstrap string\n    \tbootstrap config path\n" +
		"  -ws-token string\n    \tgateway bearer token\n" +
		"  -ws-url string\n    \tgateway WebSocket URL\n"
	got, err := captureStdout(t, func() error {
		handled, err := newCommandRegistry("").dispatch([]string{"session", "fork", "--help"})
		if !handled {
			t.Fatal("session alias did not dispatch")
		}
		return err
	})
	if err != nil || got != want {
		t.Fatalf("help = %q, %v; want %q", got, err, want)
	}
}

func TestGatewayCommandsOverV4(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	for _, tc := range []struct {
		group, sub, slash, method, scope string
		args                             []string
		params                           map[string]string
	}{
		{"session", "fork", "/fork", "sessions.fork", "write", []string{"s", "e"}, map[string]string{"sessionKey": "s", "entryId": "e"}},
		{"sessions", "compact", "/compact", "sessions.compact", "admin", []string{"s"}, map[string]string{"session_id": "s"}},
		{"sessions", "usage", "/usage", "sessions.usage", "read", []string{"s"}, map[string]string{"key": "s"}},
		{"models", "catalog", "/model", "models.list", "read", nil, nil},
		{"models", "auth-status", "", "models.authStatus", "read", []string{"provider"}, map[string]string{"provider": "provider"}},
		{"tools", "profile", "/permissions", "tools.profile.get", "read", []string{"main"}, map[string]string{"agent_id": "main"}},
		{"status", "gateway", "/status", "status.get", "read", nil, nil},
		{"diagnostics", "capabilities", "", "diagnostics.capabilities", "read", nil, nil},
		{"mcp", "auth-status", "", "mcp.authStatus", "read", nil, nil},
		{"agent", "submit", "", "agent", "write", []string{"s", "hello world"}, map[string]string{"session_id": "s", "message": "hello world"}},
		{"audit", "list", "", "audit.activity.list", "read", []string{"s"}, map[string]string{"session_id": "s"}},
		{"devices", "list", "", "device.pair.list", "pairing", nil, nil},
		{"devices", "approve", "", "device.pair.approve", "pairing", []string{"r"}, map[string]string{"request_id": "r"}},
		{"devices", "reject", "", "device.pair.reject", "pairing", []string{"r"}, map[string]string{"request_id": "r"}},
		{"pairing", "list", "", "channels.pairing.list", "pairing", []string{"telegram", "default"}, map[string]string{"channel": "telegram", "account_id": "default"}},
		{"pairing", "approve", "", "channels.pairing.approve", "pairing", []string{"telegram", "default", "r"}, map[string]string{"channel": "telegram", "account_id": "default", "request_id": "r"}},
		{"pairing", "dismiss", "", "channels.pairing.dismiss", "pairing", []string{"telegram", "default", "r"}, map[string]string{"channel": "telegram", "account_id": "default", "request_id": "r"}},
		{"tools", "catalog", "", "tools.catalog", "read", nil, nil},
		{"worktrees", "list", "", "worktrees.list", "read", nil, nil},
	} {
		t.Run(tc.group+"/"+tc.sub, func(t *testing.T) {
			if !slices.Contains(methods.SupportedMethods(), tc.method) {
				t.Fatalf("gateway does not advertise %s", tc.method)
			}
			endpoint := commandGateway(t, "operator."+tc.scope, tc.method, tc.params, false)
			args := append([]string{"--ws-url", endpoint, "--ws-token", "token"}, tc.args...)
			out, err := captureStdout(t, func() error {
				handled, err := newCommandRegistry("").dispatch(append([]string{tc.group, tc.sub}, args...))
				if !handled {
					return fmt.Errorf("unregistered %s", tc.group)
				}
				return err
			})
			if err != nil || out != "{\n  \"fixture\": true\n}\n" {
				t.Fatalf("CLI result: %q, %v", out, err)
			}
			if tc.slash != "" {
				var slash bytes.Buffer
				handled, err := dispatchSlash(context.Background(), append([]string{tc.slash}, args...), &slash)
				if !handled || err != nil || slash.String() != out {
					t.Fatalf("slash result: %t, %q, %v", handled, slash.String(), err)
				}
			}
		})
	}
}

func TestSlashCommandsFailClosed(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	for _, name := range []string{"/diff"} {
		handled, err := dispatchSlash(context.Background(), []string{name}, io.Discard)
		if !handled || err == nil || !strings.Contains(err.Error(), "unsupported") {
			t.Fatalf("%s: %t, %v", name, handled, err)
		}
	}
	if handled, err := dispatchSlash(context.Background(), []string{"/unknown"}, io.Discard); handled || err != nil {
		t.Fatalf("unknown slash: %t, %v", handled, err)
	}
	if handled, err := dispatchSlash(context.Background(), []string{"/fork", "session"}, io.Discard); !handled || err == nil || !strings.Contains(err.Error(), "usage:") {
		t.Fatalf("missing fork entry: %t, %v", handled, err)
	}
	endpoint := commandGateway(t, "operator.read", "tools.profile.get", nil, true)
	var out bytes.Buffer
	handled, err := dispatchSlash(context.Background(), []string{"/permissions", "--ws-url", endpoint, "--ws-token", "token"}, &out)
	if !handled || err == nil || !strings.Contains(err.Error(), "scope denied") || out.Len() != 0 {
		t.Fatalf("denied command: %t, %v, %q", handled, err, out.String())
	}
}

func commandGateway(t *testing.T, scope, method string, params any, deny bool) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		if err := serveCommandGateway(ctx, w, r, scope, method, params, deny); err != nil {
			t.Errorf("gateway fixture: %v", err)
		}
	}))
	t.Cleanup(srv.Close)
	return "ws" + strings.TrimPrefix(srv.URL, "http")
}

func serveCommandGateway(ctx context.Context, w http.ResponseWriter, r *http.Request, scope, method string, params any, deny bool) error {
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return err
	}
	defer conn.CloseNow()
	send := func(frame map[string]any) error { return wsjson.Write(ctx, conn, frame) }
	if err := send(map[string]any{"type": "event", "event": "connect.challenge", "payload": map[string]string{"nonce": "test-nonce"}}); err != nil {
		return err
	}
	var req protocol.RequestFrame
	if err := wsjson.Read(ctx, conn, &req); err != nil {
		return err
	}
	var cp protocol.ConnectParams
	if err := json.Unmarshal(req.Params, &cp); err != nil {
		return err
	}
	if req.Type != "req" || req.Method != "connect" || cp.MinProtocol != 4 || cp.MaxProtocol != 4 || cp.Role != "operator" || !slices.Equal(cp.Scopes, []string{scope}) || cp.Auth == nil || cp.Auth.Token != "token" || cp.Auth.Nonce != "test-nonce" {
		return fmt.Errorf("unexpected connect frame: %+v", req)
	}
	if err := send(map[string]any{"type": "res", "id": req.ID, "ok": true, "payload": map[string]any{"type": "hello-ok", "protocol": 4, "server": map[string]string{"connId": "fixture"}, "features": map[string]any{"methods": []string{method}}}}); err != nil {
		return err
	}
	req = protocol.RequestFrame{}
	if err := wsjson.Read(ctx, conn, &req); err != nil {
		return err
	}
	var got, want map[string]any
	if err := json.Unmarshal(req.Params, &got); err != nil {
		return err
	}
	raw, err := json.Marshal(params)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(raw, &want); err != nil {
		return err
	}
	if req.Type != "req" || req.ID == "" || req.Method != method || got == nil || !(len(got) == 0 && len(want) == 0 || reflect.DeepEqual(got, want)) {
		return fmt.Errorf("unexpected %s request: %+v", method, req)
	}
	if deny {
		return send(map[string]any{"type": "res", "id": req.ID, "ok": false, "error": map[string]string{"code": "INVALID_REQUEST", "message": "scope denied"}})
	}
	return send(map[string]any{"type": "res", "id": req.ID, "ok": true, "payload": map[string]bool{"fixture": true}})
}

func TestGatewayFamilyCommandsOverV4(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	for _, tc := range []struct {
		command, method, scope string
		args                   []string
		params                 string
	}{
		{"memory forget", "memory.forget", "admin", []string{"--confirm", "main", "key", "session"}, `{"agentId":"main","sessionKey":"key","sessionId":"session"}`},
		{"memory status", "memory.status", "read", []string{"agent"}, `{"agentId":"agent"}`},
		{"memory get", "memory.get", "read", []string{`{"providerId":"native","id":"record"}`, "agent", "1", "5"}, `{"reference":{"providerId":"native","id":"record"},"agentId":"agent","from":1,"lines":5}`},
		{"cron history", "cron.history", "read", []string{"job", "run", "cursor", "10"}, `{"id":"job","runId":"run","cursor":"cursor","limit":10}`},
		{"cron acknowledge-failure", "cron.acknowledgeFailure", "read", []string{"--confirm", "job", "123"}, `{"id":"job","failedAtMs":123}`},
		{"sessions steer-target", "sessions.steerTarget", "write", []string{"s"}, `{"sessionKey":"s"}`},
		{"sessions steer-active", "sessions.steerActive", "write", []string{"s", "p", "r", "i", "hello world"}, `{"sessionKey":"s","sessionId":"p","runId":"r","idempotencyKey":"i","message":"hello world"}`},
		{"sessions steer-now", "chat.steerNow", "write", []string{"s", "p", "i", "true"}, `{"sessionKey":"s","sessionId":"p","runId":"i","retryQueued":true}`},
		{"sessions pending-inputs", "chat.pendingInputs.own", "sessions.read", []string{"s"}, `{"sessionKey":"s"}`},
		{"sessions dismiss-inputs", "chat.pendingInputs.dismiss", "write", []string{"--confirm", "s", "p", `["i"]`}, `{"sessionKey":"s","sessionId":"p","inputIds":["i"]}`},
		{"sessions reactions", "session.reactions.list", "read", []string{"s"}, `{"sessionKey":"s"}`},
		{"sessions react", "session.reactions.set", "write", []string{"s", "m", "👍", "true"}, `{"sessionKey":"s","messageId":"m","emoji":"👍","remove":true}`},
		{"sessions files-stat", "sessions.files.stat", "read", []string{"s", `[{"path":"a"}]`}, `{"sessionKey":"s","files":[{"path":"a"}]}`},
		{"sessions files-assets", "sessions.files.assets", "read", []string{"s", "a", `["b"]`}, `{"sessionKey":"s","path":"a","refs":["b"]}`},
		{"skills library-list", "skills.library.list", "read", []string{"mine"}, `{"scope":"mine"}`},
		{"skills library-read", "skills.library.read", "read", []string{"skill"}, `{"skillId":"skill"}`},
		{"skills library-save", "skills.library.save", "write", []string{"--confirm", "skill", "body", "null"}, `{"slug":"skill","content":"body","expectedRevision":null}`},
		{"skills library-mutate", "skills.library.mutate", "write", []string{"--confirm", "skill", "rev", "remove"}, `{"skillId":"skill","expectedRevision":"rev","action":"remove"}`},
		{"skills library-activate", "skills.library.activate", "write", []string{"--confirm", "s", "attach", "skill"}, `{"sessionKey":"s","action":"attach","skillId":"skill"}`},
		{"skills library-import", "skills.library.import", "write", []string{"--confirm", "skill", `{"kind":"clawhub","slug":"source"}`}, `{"slug":"skill","source":{"kind":"clawhub","slug":"source"}}`},
		{"sessions move", "sessions.move", "write", []string{"--confirm", "s", `{"generation":1,"environmentId":"src","ownerEpoch":1}`, `{"kind":"gateway"}`}, `{"key":"s","expected":{"generation":1,"environmentId":"src","ownerEpoch":1},"target":{"kind":"gateway"}}`},
		{"sessions move", "sessions.move", "admin", []string{"--confirm", "s", `{"generation":1,"environmentId":"src","ownerEpoch":1}`, `{"kind":"profile","profileId":"profile"}`}, `{"key":"s","expected":{"generation":1,"environmentId":"src","ownerEpoch":1},"target":{"kind":"profile","profileId":"profile"}}`},
		{"sessions start-terminal", "sessions.catalog.startTerminal", "admin", []string{"--confirm", "catalog", "agent", "/workspace"}, `{"catalogId":"catalog","agentId":"agent","cwd":"/workspace"}`},
		{"sessions companion-ask", "sessions.companion.ask", "read", []string{"s", "question"}, `{"sessionKey":"s","question":"question"}`},
		{"sessions companion-state", "sessions.companion.state", "read", []string{"s"}, `{"sessionKey":"s"}`},
		{"sessions companion-reset", "sessions.companion.reset", "write", []string{"--confirm", "s"}, `{"sessionKey":"s"}`},
		{"plugins inspect", "plugins.inspect", "read", []string{"plugin"}, `{"pluginId":"plugin"}`},
		{"sessions review", "openclaw.changes.list", "read", []string{"s"}, `{"sessionKey":"s"}`},
	} {
		t.Run(tc.command+"/"+tc.scope, func(t *testing.T) {
			if !slices.Contains(methods.SupportedMethods(), tc.method) {
				t.Fatalf("gateway does not advertise %s", tc.method)
			}
			endpoint := commandGateway(t, "operator."+tc.scope, tc.method, json.RawMessage(tc.params), false)
			args := append([]string{"--ws-url", endpoint, "--ws-token", "token"}, tc.args...)
			out, err := captureStdout(t, func() error {
				handled, err := newCommandRegistry("").dispatch(append(strings.Fields(tc.command), args...))
				if !handled {
					t.Fatalf("unregistered %s", tc.command)
				}
				return err
			})
			if err != nil || out != "{\n  \"fixture\": true\n}\n" {
				t.Fatalf("CLI result: %q, %v", out, err)
			}
			for _, entry := range gatewayCommands {
				if entry.method != tc.method || entry.slash == "" || entry.sub == "" {
					continue
				}
				var slash bytes.Buffer
				handled, err := dispatchSlash(context.Background(), append([]string{"/" + entry.slash}, args...), &slash)
				if !handled || err != nil || slash.String() != out {
					t.Fatalf("slash result: %t, %q, %v", handled, slash.String(), err)
				}
			}
		})
	}
}

func TestGatewayFamilyConfirmationAndHelp(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	const want = "Usage: metiq cron acknowledge-failure <id> <failedAtMs:json>\n" +
		"acknowledge the specified cron failure\nGateway flags precede positional arguments:\n" +
		"  -bootstrap string\n    \tbootstrap config path\n" +
		"  -confirm\n    \tconfirm this operation without an interactive prompt\n" +
		"  -ws-token string\n    \tgateway bearer token\n" +
		"  -ws-url string\n    \tgateway WebSocket URL\n"
	var out bytes.Buffer
	if handled, err := dispatchSlash(context.Background(), []string{"/cron-acknowledge-failure", "--help"}, &out); !handled || err != nil || out.String() != want {
		t.Fatalf("help = %t, %q, %v", handled, out.String(), err)
	}
	for _, args := range [][]string{{"/cron-acknowledge-failure", "job", "123"}, {"/companion-reset", "s"}} {
		handled, err := dispatchSlash(context.Background(), args, io.Discard)
		if !handled || err == nil || !strings.Contains(err.Error(), "confirmation required") {
			t.Fatalf("unconfirmed %v: %t, %v", args, handled, err)
		}
	}
}
