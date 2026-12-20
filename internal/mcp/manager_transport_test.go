package mcp

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestMCPCredentialsStayOnOrigin(t *testing.T) {
	for _, variant := range []string{"streamable-redirect", "legacy-endpoint"} {
		t.Run(variant, func(t *testing.T) {
			var leaked, authenticated atomic.Int64
			other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { leaked.Add(1); w.WriteHeader(403) }))
			defer other.Close()
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodDelete {
					w.WriteHeader(http.StatusNoContent)
					return
				}
				if r.Header.Get("Authorization") == "Bearer scoped" && r.Header.Get("X-API-Key") == "local" {
					authenticated.Add(1)
				}
				if variant == "legacy-endpoint" {
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprintf(w, "event: endpoint\ndata: %s/message\n\n", other.URL)
					w.(http.Flusher).Flush()
					<-r.Context().Done()
					return
				}
				http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
			}))
			defer origin.Close()
			manager := NewManager()
			manager.SetRemoteAuthHeaderProvider(func(context.Context, string, ServerConfig) (map[string]string, error) {
				return map[string]string{"Authorization": "Bearer scoped"}, nil
			})
			typ := "http"
			if variant == "legacy-endpoint" {
				typ = "sse-legacy"
			}
			conn, err := manager.defaultConnectServer(t.Context(), "test", ServerConfig{Type: typ, URL: origin.URL, Headers: map[string]string{"X-API-Key": "local"}})
			if err == nil {
				conn.Session.Close()
				t.Fatal("cross-origin request succeeded")
			}
			if leaked.Load() != 0 || authenticated.Load() != 1 {
				t.Fatalf("requests crossed origin or did not authenticate: leaked=%d authenticated=%d", leaked.Load(), authenticated.Load())
			}
		})
	}
}

func TestMCPLegacyTransportRoundTrip(t *testing.T) {
	s := sdk.NewServer(&sdk.Implementation{Name: "legacy", Version: "1"}, nil)
	sdk.AddTool(s, &sdk.Tool{Name: "echo"}, func(_ context.Context, _ *sdk.CallToolRequest, _ struct{}) (*sdk.CallToolResult, any, error) {
		return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: "ok"}}}, nil, nil
	})
	handler := sdk.NewSSEHandler(func(*http.Request) *sdk.Server { return s }, nil)
	server := httptest.NewServer(handler)
	defer server.Close()
	cfg := ServerConfig{Type: "sse-legacy", URL: server.URL}
	conn, err := NewManager().defaultConnectServer(t.Context(), "legacy", cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Session.Close()
	result, err := conn.callTool(t.Context(), &sdk.CallToolParams{Name: "echo"})
	if err != nil || result.IsError {
		t.Fatalf("legacy call failed: %+v %v", result, err)
	}
	if CredentialKey(cfg) == "" || CredentialKey(cfg) == CredentialKey(ServerConfig{URL: server.URL}) {
		t.Fatal("legacy credential scope missing or aliases streamable transport")
	}
}

func TestMCPManagerSeparatesAttendedAndPooledCalls(t *testing.T) {
	s := sdk.NewServer(&sdk.Implementation{Name: "fixture", Version: "1"}, nil)
	sdk.AddTool(s, &sdk.Tool{Name: "ask"}, func(ctx context.Context, req *sdk.CallToolRequest, _ struct{}) (*sdk.CallToolResult, any, error) {
		res, err := req.Session.Elicit(ctx, &sdk.ElicitParams{Message: "continue?", Mode: "url", URL: "https://example.org/action", ElicitationID: "fixture"})
		if err != nil {
			return nil, nil, err
		}
		return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: res.Action}}}, nil, nil
	})
	server := httptest.NewServer(sdk.NewSSEHandler(func(*http.Request) *sdk.Server { return s }, nil))
	defer server.Close()
	m := NewManager()
	cfg := ServerConfig{Type: "sse-legacy", URL: server.URL}
	conn, err := m.defaultConnectServer(t.Context(), "fixture", cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Session.Close()
	m.enabled = true
	m.servers["fixture"] = &serverRecord{connection: conn, state: ConnectionStateConnected}
	calls := 0
	attended := WithAttendedCallbacks(t.Context(), CallbackOptions{
		Identity: CallbackIdentity{Principal: "device", Workspace: t.TempDir()},
		UI: testCallbackUI{elicit: func(_ context.Context, id CallbackIdentity, _ *sdk.ElicitParams) (*sdk.ElicitResult, error) {
			calls++
			if id.Server != "fixture" || id.Tool != "ask" || id.Principal != "device" {
				return nil, fmt.Errorf("unexpected callback identity: %+v", id)
			}
			return &sdk.ElicitResult{Action: "decline"}, nil
		}},
	})
	res, err := m.CallTool(attended, "fixture", "ask", nil)
	if err != nil || res.IsError || extractContentText(res.Content) != "decline" || calls != 1 {
		t.Fatalf("attended result: %v %v, callbacks=%d", res, err, calls)
	}
	res, err = m.CallTool(t.Context(), "fixture", "ask", nil)
	if (err == nil && !res.IsError) || calls != 1 {
		t.Fatalf("pooled result: %v %v, callbacks=%d", res, err, calls)
	}
}
