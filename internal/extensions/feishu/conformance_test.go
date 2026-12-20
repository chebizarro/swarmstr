package feishu

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"metiq/internal/extensions/conformtest"
	"metiq/internal/plugins/sdk"
)

func TestAdapterConformance(t *testing.T) {
	p := &FeishuPlugin{}
	const reactions = "/open-apis/im/v1/messages/message-1/reactions"
	conformtest.Run(t, conformtest.Fixture{
		Plugin: p, Config: map[string]any{"app_id": "fixture", "app_secret": "fixture", "chat_id": "room"},
		Capabilities: sdk.ChannelCapabilities{Reactions: true, Threads: true, Media: true, DirectTextMedia: true},
		Install:      func(c *http.Client) func(sdk.ChannelHandle) { p.httpClient = c; return nil },
		AsyncSetup:   true, Setup: []conformtest.Request{{Method: "POST", Path: "/open-apis/auth/v3/tenant_access_token/internal", Response: `{"code":0,"tenant_access_token":"fixture","expire":3600}`}},
		Webhook: HandleWebhook,
		Inbound: func(replay bool) *http.Request {
			return httptest.NewRequest("POST", "/", strings.NewReader(fmt.Sprintf(`{"schema":"2.0","header":{"event_id":"delivery-%t","event_type":"im.message.receive_v1"},"event":{"sender":{"sender_id":{"open_id":"alice"}},"message":{"message_id":"message-1","chat_id":"room","message_type":"text","content":"{\"text\":\"hello\"}"}}}`, replay)))
		},
		Want:     sdk.InboundChannelMessage{SenderID: "alice", EventID: "message-1", Text: "hello"},
		Reaction: "THUMBSUP",
		Media: []conformtest.Request{{Method: "POST", Path: "/open-apis/im/v1/messages", BodyContains: conformtest.Text},
			{Method: "POST", Path: "/open-apis/im/v1/files", BodyContains: conformtest.MediaBytes, Response: `{"code":0,"data":{"file_key":"file1"}}`},
			{Method: "POST", Path: "/open-apis/im/v1/messages", BodyContains: "file1"}},
		Thread: []conformtest.Request{{Method: "POST", Path: "/open-apis/im/v1/messages/message-1/reply", BodyContains: `"reply_in_thread":true`}},
		Send:   []conformtest.Request{{Method: "POST", Path: "/open-apis/im/v1/messages", BodyContains: conformtest.Text}},
		React:  []conformtest.Request{{Method: "POST", Path: reactions, BodyContains: "THUMBSUP"}},
		Unreact: []conformtest.Request{
			{Method: "GET", Path: reactions, Response: `{"data":{"items":[{"reaction_id":"reaction-1","reaction_type":{"emoji_type":"THUMBSUP"}}]}}`},
			{Method: "DELETE", Path: reactions + "/reaction-1"},
		},
	})
}
