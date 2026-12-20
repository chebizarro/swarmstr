package bluebubbles_test

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/coder/websocket"
	"metiq/internal/extensions/bluebubbles"
	"metiq/internal/extensions/conformtest"
	"metiq/internal/extensions/imessage"
	"metiq/internal/plugins/sdk"
)

func TestAdapterConformance(t *testing.T) {
	for _, p := range []sdk.ChannelPluginWithCapabilities{&bluebubbles.BlueBubblesPlugin{}, &imessage.IMessagePlugin{}} {
		t.Run(p.ID(), func(t *testing.T) {
			history := conformtest.Request{Method: "GET", Path: "/api/v1/chat/room/message", Response: `{"data":[]}`}
			g := conformtest.NewGateway(t, "/socket.io/", []conformtest.Request{history, history}, nil, func(ctx context.Context, c *websocket.Conn) error {
				write := func(data string) error { return c.Write(ctx, websocket.MessageText, []byte(data)) }
				if err := write(`0{"pingInterval":25000,"pingTimeout":20000}`); err != nil {
					return err
				}
				if _, data, err := c.Read(ctx); err != nil || string(data) != "40" {
					return fmt.Errorf("namespace connect: %s (%v)", data, err)
				}
				if err := write(`40{"sid":"fixture"}`); err != nil {
					return err
				}
				for _, id := range []string{"guid-1", "guid-1", "guid-2"} {
					data, err := json.Marshal([]any{"new-message", map[string]any{"guid": id, "text": "hello", "handle": map[string]string{"address": "ALICE"}, "dateCreated": 123000}})
					if err != nil {
						return err
					}
					if err := write("42" + string(data)); err != nil {
						return err
					}
				}
				return nil
			})
			want := sdk.InboundChannelMessage{SenderID: "alice", Text: "hello", EventID: "guid-1", CreatedAt: 123}
			next := want
			next.EventID = "guid-2"
			reaction := conformtest.Request{Method: "POST", Path: "/api/v1/message/react", BodyContains: `"reaction":"like","selectedMessageGuid":"guid-1"`}
			conformtest.RunStream(t, conformtest.StreamFixture{
				Plugin: p, Config: map[string]any{"server_url": g.URL, "password": "fixture", "chat_guid": "room"},
				Capabilities: sdk.ChannelCapabilities{Typing: true, Reactions: true, Media: true, DirectTextMedia: true, MultiAccount: true},
				Want:         want, Barrier: &next, Reaction: "like", Deliver: g.Deliver, Closed: g.Closed,
				Exercise: g.Exercise(map[string][]conformtest.Request{
					"typing": {{Method: "POST", Path: "/api/v1/chat/room/typing"}},
					"media": {{Method: "POST", Path: "/api/v1/message/text", BodyContains: conformtest.Text},
						{Method: "POST", Path: "/api/v1/message/attachment", BodyContains: conformtest.MediaBytes}},
					"send":  {{Method: "POST", Path: "/api/v1/message/text", BodyContains: conformtest.Text}},
					"react": {reaction}, "unreact": {reaction},
				}),
			})
		})
	}
}
