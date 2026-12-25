package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"metiq/internal/gateway/ws"
	"metiq/pkg/metiqclient"
)

func captureDesktopCurrent(ctx context.Context, t *testing.T, path string, issuer, paired *metiqclient.Client, releaseModel func()) {
	t.Helper()
	const server = "desktop-oauth-fixture"
	const authorize = "https://fixture.example.invalid/authorize"
	mcp := sdk.NewServer(&sdk.Implementation{Name: server, Version: "1"}, nil)
	endpoint := httptest.NewServer(sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server { return mcp }, nil))
	defer endpoint.Close()
	defer endpoint.CloseClientConnections()
	token := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.ParseForm() != nil {
			http.Error(w, "expected token form", http.StatusBadRequest)
			return
		}
		var refresh string
		switch {
		case r.Form.Get("grant_type") == "authorization_code" && r.Form.Get("code") == "fixture-code" && r.Form.Get("code_verifier") != "":
			refresh = "fixture-refresh"
		case r.Form.Get("grant_type") == "refresh_token" && r.Form.Get("refresh_token") == "fixture-refresh":
			refresh = "fixture-rotated"
		default:
			http.Error(w, "unexpected fixture grant", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"access_token":"fixture-access","refresh_token":%q,"token_type":"Bearer"}`, refresh)
	}))
	defer token.Close()
	replacements := []string{endpoint.URL, "http://127.0.0.1:12347", token.URL, "http://127.0.0.1:12348"}
	capture := desktopCaptureAt(t, path, strings.NewReplacer(replacements...))
	call := func(c *metiqclient.Client, method string, params any) (json.RawMessage, json.RawMessage) {
		t.Helper()
		req := setupParams(t, params)
		reply, err := c.Call(ctx, method, req)
		if err != nil {
			t.Fatalf("%s: %v", method, err)
		}
		return req, reply
	}
	record := func(c *metiqclient.Client, method string, params any) json.RawMessage {
		t.Helper()
		req, reply := call(c, method, params)
		capture.record(method, req, reply, nil)
		return reply
	}
	record(issuer, "mcp.put", map[string]any{"server": server, "config": map[string]any{
		"type": "http", "url": endpoint.URL, "oauth": map[string]any{"enabled": true, "client_id": "fixture", "authorize_url": authorize, "token_url": token.URL},
	}})
	params := map[string]string{"server": server}
	req, reply := call(issuer, "mcp.auth.start", params)
	var browser struct {
		Authorize string `json:"authorize_url"`
		Callback  string `json:"callback_url"`
		FlowID    string `json:"flowId"`
	}
	if err := json.Unmarshal(reply, &browser); err != nil || browser.FlowID == "" || browser.Callback == "" {
		t.Fatalf("invalid OAuth flow: %s (%v)", reply, err)
	}
	auth, err := url.Parse(browser.Authorize)
	if err != nil || auth.Scheme != "https" || auth.Host != "fixture.example.invalid" || auth.Path != "/authorize" {
		t.Fatalf("unexpected authorization endpoint: %q (%v)", browser.Authorize, err)
	}
	query := auth.Query()
	if query.Get("state") == "" || query.Get("code_challenge") == "" || query.Get("redirect_uri") != browser.Callback {
		t.Fatal("authorization URL missing callback binding")
	}
	callbackFixture := "http://127.0.0.1:12349/oauth/callback"
	capture.normalize = strings.NewReplacer(append(replacements, browser.Callback, callbackFixture, url.QueryEscape(browser.Callback), url.QueryEscape(callbackFixture),
		query.Get("state"), "fixture-state", query.Get("code_challenge"), "fixture-challenge", browser.FlowID, "fixture-flow")...)
	capture.record("mcp.auth.start", req, reply, nil)
	callback := url.Values{"state": {query.Get("state")}, "code": {"fixture-code"}}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, browser.Callback+"?"+callback.Encode(), nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("OAuth callback: %d", response.StatusCode)
	}
	var refreshed struct {
		HasRefreshToken bool `json:"has_refresh_token"`
	}
	if raw := record(issuer, "mcp.auth.refresh", params); json.Unmarshal(raw, &refreshed) != nil || !refreshed.HasRefreshToken {
		t.Fatalf("refresh did not confirm credentials: %s", raw)
	}

	const key = "desktop-subscription-fixture"
	session := map[string]string{"key": key}
	record(issuer, "sessions.create", session)
	// Keep the local consumer but remove its generic server interest first.
	local, err := paired.Subscribe(ctx, metiqclient.SubscriptionSpec{Events: []string{ws.EventChat}})
	if err != nil {
		t.Fatal(err)
	}
	defer local.Close()
	call(paired, "sessions.unsubscribe", map[string]any{})
	call(paired, "events.unsubscribe", map[string][]string{"events": {ws.EventChat}})
	var ack struct {
		OK     bool
		Key    string
		Events []string
	}
	if raw := record(paired, "sessions.messages.subscribe", session); json.Unmarshal(raw, &ack) != nil || !ack.OK || ack.Key != key || !slices.Contains(ack.Events, ws.EventChat) {
		t.Fatalf("session subscription not acknowledged: %s", raw)
	}
	releaseModel()
	var accepted struct {
		RunID string `json:"run_id"`
	}
	if raw := record(paired, "agent", map[string]string{"session_id": key, "message": "Say contract ok"}); json.Unmarshal(raw, &accepted) != nil || accepted.RunID == "" {
		t.Fatalf("agent not admitted: %s", raw)
	}
	for {
		select {
		case event, ok := <-local.Events:
			if !ok {
				t.Fatalf("subscription closed: %+v", local.State())
			}
			chat, err := metiqclient.DecodeChatEvent(event)
			if err != nil || chat.SessionKey != key || chat.RunID != accepted.RunID {
				t.Fatalf("uncorrelated session event: %s (%v)", event.Payload, err)
			}
			if chat.State == string(ws.ChatStateFinal) {
				capture.event(event.Name, event.Payload)
				record(paired, "sessions.messages.unsubscribe", session)
				return
			}
			if chat.State == string(ws.ChatStateError) || chat.State == string(ws.ChatStateAborted) {
				t.Fatalf("fixture turn did not complete: %s", event.Payload)
			}
		case <-ctx.Done():
			t.Fatalf("no session message push: %v", ctx.Err())
		}
	}
}
