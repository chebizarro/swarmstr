package telegram

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	ct "metiq/internal/extensions/conformtest"
	"metiq/internal/plugins/sdk"
)

func TestChannelConformance(t *testing.T) {
	ct.Run(t, ct.Fixture{
		Webhook: HandleWebhook,

		Plugin:       &TelegramPlugin{},
		Config:       map[string]any{"token": "fixture", "webhook_url": "https://example.test/telegram"},
		Capabilities: sdk.ChannelCapabilities{Typing: true, Reactions: true, Threads: true, Audio: true, Edit: true, MultiAccount: true, Media: true, DirectTextMedia: true},
		Install: func(c *http.Client) func(sdk.ChannelHandle) {
			previous := newTelegramHTTPClient
			t.Cleanup(func() { newTelegramHTTPClient = previous })
			newTelegramHTTPClient = func(time.Duration) *http.Client { return c }
			return nil
		},
		Inbound: func(replay bool) *http.Request {
			updateID := 1
			if replay {
				updateID++
			}
			payload := fmt.Sprintf(`{"update_id":%d,"message":{"message_id":77,"text":"hello","date":1712300100,"from":{"id":321},"chat":{"id":654},"message_thread_id":7,"reply_to_message":{"message_id":76}}}`, updateID)
			req := httptest.NewRequest("POST", "/telegram", strings.NewReader(payload))
			req.Header.Set("X-Telegram-Bot-Api-Secret-Token", deriveTelegramWebhookSecret("fixture", ct.ChannelID))
			return req
		},
		Typing:   []ct.Request{{Method: "POST", Path: "/botfixture/sendChatAction", BodyContains: `"action":"typing"`, Response: `{"ok":true}`}},
		Thread:   []ct.Request{{Method: "POST", Path: "/botfixture/sendMessage", BodyContains: `"message_thread_id":7`, Response: `{"ok":true,"result":{"message_id":78}}`}},
		Media:    []ct.Request{{Method: "POST", Path: "/botfixture/sendDocument", BodyContains: ct.MediaBytes, Response: `{"ok":true}`}},
		Audio:    []ct.Request{{Method: "POST", Path: "/botfixture/sendAudio", BodyContains: ct.AudioBytes, Response: `{"ok":true}`}},
		Want:     sdk.InboundChannelMessage{SenderID: "321", Text: "hello", EventID: "tg-77", CreatedAt: 1712300100, ThreadID: "7", ReplyToEventID: "tg-76"},
		Setup:    []ct.Request{{Method: "POST", Path: "/botfixture/setWebhook", BodyContains: "https://example.test/telegram", Response: `{"ok":true}`}},
		Teardown: []ct.Request{{Method: "POST", Path: "/botfixture/deleteWebhook", Response: `{"ok":true}`}},
		Send:     []ct.Request{{Method: "POST", Path: "/botfixture/sendMessage", BodyContains: ct.Text, Response: `{"ok":true,"result":{"message_id":78}}`}},
		Edit:     []ct.Request{{Method: "POST", Path: "/botfixture/editMessageText", BodyContains: ct.Edit, Response: `{"ok":true}`}},
		React:    []ct.Request{{Method: "POST", Path: "/botfixture/setMessageReaction", BodyContains: ct.Emoji, Response: `{"ok":true}`}},
		Unreact:  []ct.Request{{Method: "POST", Path: "/botfixture/setMessageReaction", BodyContains: `"reaction":[]`, Response: `{"ok":true}`}},
	})
}
