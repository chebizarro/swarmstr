package whatsapp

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
		Plugin: &WhatsAppPlugin{}, Webhook: HandleWebhook,
		Config:       map[string]any{"access_token": "fixture", "app_secret": "secret", "phone_number_id": "phone"},
		Capabilities: sdk.ChannelCapabilities{Typing: true, Reactions: true, Reply: true, MultiAccount: true, Media: true, DirectTextMedia: true},
		Install: func(c *http.Client) func(sdk.ChannelHandle) {
			return func(h sdk.ChannelHandle) { h.(*whatsappBot).httpClient = c }
		},
		Inbound: func(bool) *http.Request {
			body := `{"object":"whatsapp_business_account","entry":[{"changes":[{"value":{"metadata":{"phone_number_id":"phone"},"messages":[{"id":"wamid-1","from":"15551234567","timestamp":"1712300100","type":"text","text":{"body":"hello"},"context":{"id":"wamid-0"}}]}}]}]}`
			req := httptest.NewRequest("POST", "/whatsapp", strings.NewReader(body))
			req.Header.Set("X-Hub-Signature-256", signWebhook(body, "secret"))
			return req
		},
		RemoteMedia: true,
		Typing:      []ct.Request{{Method: "POST", Path: "/v18.0/phone/messages", BodyContains: `"typing_indicator":{"type":"text"}`, Response: `{}`}},
		Reply:       []ct.Request{{Method: "POST", Path: "/v18.0/phone/messages", BodyContains: `"context":{"message_id":"wamid-1"}`, Response: `{"messages":[{"id":"wamid-2"}]}`}},
		Media:       []ct.Request{{Method: "POST", Path: "/v18.0/phone/messages", BodyContains: ct.MediaURL, Response: `{"messages":[{"id":"wamid-2"}]}`}},
		Want:        sdk.InboundChannelMessage{SenderID: "15551234567", Text: "hello", EventID: "wa-wamid-1", ReplyToEventID: "wa-wamid-0", CreatedAt: 1712300100},
		Send:        []ct.Request{{Method: "POST", Path: "/v18.0/phone/messages", BodyContains: ct.Text, Response: `{"messages":[{"id":"wamid-2"}]}`}},
		React:       []ct.Request{{Method: "POST", Path: "/v18.0/phone/messages", BodyContains: ct.Emoji, Response: `{}`}},
		Unreact:     []ct.Request{{Method: "POST", Path: "/v18.0/phone/messages", BodyContains: `"emoji":""`, Response: `{}`}},
	})
}
