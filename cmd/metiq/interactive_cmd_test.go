package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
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
	for _, name := range []string{"/resume", "/diff", "/review"} {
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

func commandGateway(t *testing.T, scope, method string, params map[string]string, deny bool) string {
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

func serveCommandGateway(ctx context.Context, w http.ResponseWriter, r *http.Request, scope, method string, params map[string]string, deny bool) error {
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
	var got map[string]string
	if err := json.Unmarshal(req.Params, &got); err != nil {
		return err
	}
	if req.Type != "req" || req.ID == "" || req.Method != method || got == nil || !maps.Equal(got, params) {
		return fmt.Errorf("unexpected %s request: %+v", method, req)
	}
	if deny {
		return send(map[string]any{"type": "res", "id": req.ID, "ok": false, "error": map[string]string{"code": "INVALID_REQUEST", "message": "scope denied"}})
	}
	return send(map[string]any{"type": "res", "id": req.ID, "ok": true, "payload": map[string]bool{"fixture": true}})
}
