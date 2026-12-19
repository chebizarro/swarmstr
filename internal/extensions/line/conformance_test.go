package line

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	ct "metiq/internal/extensions/conformtest"
	"metiq/internal/plugins/sdk"
)

func TestChannelConformance(t *testing.T) {
	ct.Run(t, ct.Fixture{
		Webhook: HandleWebhook,

		Plugin:       &LINEPlugin{},
		Config:       map[string]any{"channel_access_token": "fixture", "channel_secret": "test-secret"},
		Capabilities: sdk.ChannelCapabilities{Typing: true, MultiAccount: true},
		Install: func(c *http.Client) func(sdk.ChannelHandle) {
			return func(h sdk.ChannelHandle) { h.(*lineBot).httpClient = c }
		},
		Inbound: func(bool) *http.Request {
			payload := `{"events":[{"type":"message","timestamp":1712300100123,"source":{"userId":"user"},"message":{"type":"text","id":"msg","text":" hello "}}]}`
			req := httptest.NewRequest("POST", "/line", strings.NewReader(payload))
			req.Header.Set("X-Line-Signature", signBody("test-secret", []byte(payload)))
			return req
		},
		Typing: []ct.Request{{Method: "POST", Path: "/v2/bot/chat/loading/start", BodyContains: `"loadingSeconds":5`, Response: `{}`}},
		Want:   sdk.InboundChannelMessage{SenderID: "user", Text: "hello", EventID: "msg", CreatedAt: 1712300100},
		Send:   []ct.Request{{Method: "POST", Path: "/v2/bot/message/push", BodyContains: ct.Text, Response: `{}`}},
	})
}
