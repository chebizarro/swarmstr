package zalo

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"metiq/internal/extensions/conformtest"
	"metiq/internal/plugins/sdk"
)

func TestAdapterConformance(t *testing.T) {
	p := &ZaloPlugin{}
	const secret = "fixture"
	conformtest.Run(t, conformtest.Fixture{
		Plugin: p, Config: map[string]any{"app_id": "fixture", "app_secret": secret, "refresh_token": "fixture", "oa_id": "oa"},
		Install:    func(c *http.Client) func(sdk.ChannelHandle) { p.httpClient = c; return nil },
		AsyncSetup: true, Setup: []conformtest.Request{{Method: "POST", Path: "/v4/oa/access_token", BodyContains: "grant_type=refresh_token", Response: `{"access_token":"fixture","expires_in":3600}`}},
		Webhook: HandleWebhook,
		Inbound: func(bool) *http.Request {
			const body = `{"event_name":"user_send_text","timestamp":123000,"sender":{"id":"alice"},"recipient":{"id":"oa"},"message":{"msg_id":"message-1","text":"hello"}}`
			mac := hmac.New(sha256.New, []byte(secret))
			mac.Write([]byte(body))
			req := httptest.NewRequest("POST", "/", strings.NewReader(body))
			req.Header.Set("X-Zalo-Mac", hex.EncodeToString(mac.Sum(nil)))
			return req
		},
		Want: sdk.InboundChannelMessage{SenderID: "alice", EventID: "message-1", Text: "hello", CreatedAt: 123},
		Send: []conformtest.Request{{Method: "POST", Path: "/v3.0/oa/message/cs", BodyContains: conformtest.Text, Response: `{"error":0}`}},
	})
}
