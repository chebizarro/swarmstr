package sms

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	ct "metiq/internal/extensions/conformtest"
	"metiq/internal/plugins/sdk"
)

func TestChannelConformance(t *testing.T) {
	ct.Run(t, ct.Fixture{
		Webhook: HandleWebhook,

		Plugin:       &SMSPlugin{},
		Config:       map[string]any{"account_sid": "AC123", "auth_token": "fixture", "from_number": "+15550001111", "public_webhook_url": "https://example.test/sms"},
		Capabilities: sdk.ChannelCapabilities{MultiAccount: true},
		Install: func(c *http.Client) func(sdk.ChannelHandle) {
			return func(h sdk.ChannelHandle) { h.(*smsBot).httpClient = c }
		},
		Inbound: func(bool) *http.Request {
			form := url.Values{"AccountSid": {"AC123"}, "MessageSid": {"SM1"}, "From": {"+15552223333"}, "To": {"+15550001111"}, "Body": {" hello "}}
			req := httptest.NewRequest("POST", "/sms", strings.NewReader(form.Encode()))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			req.Header.Set("X-Twilio-Signature", signatureForTest("fixture", "https://example.test/sms", form))
			return req
		},
		Want: sdk.InboundChannelMessage{SenderID: "+15552223333", Text: " hello ", EventID: "SM1"},
		Send: []ct.Request{{Method: "POST", Path: "/2010-04-01/Accounts/AC123/Messages.json", BodyContains: url.QueryEscape(ct.Text), Response: `{"sid":"SM2"}`}},
	})
}
