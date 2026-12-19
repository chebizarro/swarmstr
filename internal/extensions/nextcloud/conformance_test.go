package nextcloud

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
		Plugin: &NextcloudPlugin{}, Webhook: HandleWebhook,
		Config:       map[string]any{"base_url": "https://cloud.test", "username": "bot", "app_password": "fixture", "room_token": "room", "webhook_path": "/nextcloud"},
		Capabilities: sdk.ChannelCapabilities{Media: true, DirectTextMedia: true, MultiAccount: true},
		Install: func(c *http.Client) func(sdk.ChannelHandle) {
			return func(h sdk.ChannelHandle) { h.(*nextcloudBot).httpClient = c }
		},
		Inbound: func(bool) *http.Request {
			return httptest.NewRequest("POST", "/nextcloud", strings.NewReader(`{"id":123,"actorId":"user","message":" hello ","timestamp":1712300100}`))
		},
		Media: []ct.Request{{Method: "PUT", Path: "/remote.php/dav/files/bot/Talk/*", BodyContains: ct.MediaBytes},
			{Method: "POST", Path: "/ocs/v2.php/apps/files_sharing/api/v1/shares", BodyContains: "shareWith=room"}},
		Want: sdk.InboundChannelMessage{SenderID: "user", Text: "hello", EventID: "123", CreatedAt: 1712300100},
		Send: []ct.Request{{Method: "POST", Path: "/ocs/v2.php/apps/spreed/api/v1/chat/room", BodyContains: ct.Text}},
	})
}
