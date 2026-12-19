package synology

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

		Plugin: &SynologyPlugin{},
		Config: map[string]any{"webhook_url": "http://nas.test/hook", "incoming_token": "fixture"},
		Install: func(c *http.Client) func(sdk.ChannelHandle) {
			return func(h sdk.ChannelHandle) { h.(*synologyBot).httpClient = c }
		},
		Inbound: func(bool) *http.Request {
			req := httptest.NewRequest("POST", "/synology", strings.NewReader(`{"token":"fixture","user_id":"1","username":"user","text":" hello "}`))
			req.Header.Set("Content-Type", "application/json")
			return req
		},
		Want: sdk.InboundChannelMessage{SenderID: "user", Text: "hello"},
		Send: []ct.Request{{Method: "POST", Path: "/hook", BodyContains: ct.Text}},
	})
}
