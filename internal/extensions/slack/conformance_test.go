package slack

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	ct "metiq/internal/extensions/conformtest"
	"metiq/internal/plugins/sdk"
)

func TestChannelConformance(t *testing.T) {
	ct.Run(t, ct.Fixture{
		Reaction: "thumbsup",
		Webhook:  HandleWebhook,

		Plugin:       &SlackPlugin{},
		Config:       map[string]any{"bot_token": "fixture", "channel_id": "C1"},
		Capabilities: sdk.ChannelCapabilities{Typing: true, Reactions: true, Threads: true, Edit: true, MultiAccount: true, Media: true, DirectTextMedia: true},
		Install: func(c *http.Client) func(sdk.ChannelHandle) {
			return func(h sdk.ChannelHandle) { h.(*slackBot).httpClient = c }
		},
		Inbound: func(replay bool) *http.Request {
			envelope := "first"
			if replay {
				envelope = "second"
			}
			payload := fmt.Sprintf(`{"type":"event_callback","event_id":%q,"event":{"type":"message","channel":"C1","user":"U1","text":" hello ","ts":"1712300100.000002","thread_ts":"1712300100.000001"}}`, envelope)
			return httptest.NewRequest("POST", "/slack", strings.NewReader(payload))
		},
		RemoteMedia: true,
		Typing:      []ct.Request{{Method: "POST", Path: "/api/assistant.threads.setStatus", BodyContains: `"thread_ts":"1712300100.000001"`, Response: `{"ok":true}`}},
		Thread:      []ct.Request{{Method: "POST", Path: "/api/chat.postMessage", BodyContains: `"thread_ts":"1712300100.000001"`, Response: `{"ok":true,"ts":"1712300100.000003"}`}},
		Media:       []ct.Request{{Method: "POST", Path: "/api/chat.postMessage", BodyContains: ct.MediaURL, Response: `{"ok":true,"ts":"1712300100.000003"}`}},
		Want:        sdk.InboundChannelMessage{SenderID: "U1", Text: "hello", EventID: "slack-1712300100.000002", CreatedAt: 1712300100, ThreadID: "1712300100.000001", ReplyToEventID: "slack-1712300100.000001"},
		Send:        []ct.Request{{Method: "POST", Path: "/api/chat.postMessage", BodyContains: ct.Text, Response: `{"ok":true,"ts":"1712300100.000003"}`}},
		Edit:        []ct.Request{{Method: "POST", Path: "/api/chat.update", BodyContains: ct.Edit, Response: `{"ok":true}`}},
		React:       []ct.Request{{Method: "POST", Path: "/api/reactions.add", BodyContains: "thumbsup", Response: `{"ok":true}`}},
		Unreact:     []ct.Request{{Method: "POST", Path: "/api/reactions.remove", BodyContains: "thumbsup", Response: `{"ok":true}`}},
	})
}
