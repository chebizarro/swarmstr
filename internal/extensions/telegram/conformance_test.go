package telegram

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"metiq/internal/autoreply"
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

type commandMenuTransport func(*http.Request) (*http.Response, error)

func (f commandMenuTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestCommandMenuConformance(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	published := make(chan []string, 2)
	previous := newTelegramHTTPClient
	t.Cleanup(func() { newTelegramHTTPClient = previous })
	newTelegramHTTPClient = func(time.Duration) *http.Client {
		return &http.Client{Transport: commandMenuTransport(func(req *http.Request) (*http.Response, error) {
			reply := `{"ok":true,"result":true}`
			switch req.URL.Path {
			case "/botfixture/getMe":
				reply = `{"ok":true,"result":{"username":"FixtureBot"}}`
			case "/botfixture/setWebhook", "/botfixture/deleteWebhook":
			case "/botfixture/setMyCommands":
				if req.Method != "POST" {
					return nil, fmt.Errorf("wrong method %s", req.Method)
				}
				var body struct {
					Commands []struct{ Command, Description string }
				}
				if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
					return nil, err
				}
				var names []string
				for _, cmd := range body.Commands {
					if cmd.Description == "" {
						return nil, fmt.Errorf("missing description")
					}
					names = append(names, cmd.Command)
				}
				select {
				case published <- names:
				case <-req.Context().Done():
					return nil, req.Context().Err()
				}
			default:
				return nil, fmt.Errorf("unexpected command menu path %s", req.URL.Path)
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(reply)), Request: req}, nil
		})}
	}
	router := autoreply.NewRouter()
	router.Register("help", nil)
	router.Register("not-valid!", nil)
	in := make(chan sdk.InboundChannelMessage, 2)
	h, err := (&TelegramPlugin{}).Connect(sdk.WithCommandRegistry(ctx, router), ct.ChannelID,
		map[string]any{"webhook_url": "https://example.test/telegram", "token": "fixture"}, func(msg sdk.InboundChannelMessage) { in <- msg })
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	ct.CheckCommandRegistration(ctx, t, published, []string{"help"}, []string{"help", "status"}, func() { router.Register("status", nil) })
	for i, tc := range []struct{ sent, want string }{{"/help@fixturebot details", "/help details"}, {"/help@anotherbot details", "/help@anotherbot details"}} {
		payload := fmt.Sprintf(`{"update_id":%d,"message":{"message_id":%d,"text":%q,"from":{"id":321},"chat":{"id":654}}}`, i+1, i+1, tc.sent)
		req := httptest.NewRequest("POST", "/telegram", strings.NewReader(payload))
		req.Header.Set("X-Telegram-Bot-Api-Secret-Token", deriveTelegramWebhookSecret("fixture", ct.ChannelID))
		rec := httptest.NewRecorder()
		HandleWebhook(ct.ChannelID, rec, req)
		select {
		case msg := <-in:
			if msg.Text != tc.want {
				t.Fatalf("got %q, want %q", msg.Text, tc.want)
			}
		case <-ctx.Done():
			t.Fatalf("no addressed message: %v", ctx.Err())
		}
	}
}
