package discord

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"metiq/internal/extensions/conformtest"
	"metiq/internal/plugins/sdk"
)

func TestAdapterConformance(t *testing.T) {
	const channel = "/api/v10/channels/room"
	g := conformtest.NewGateway(t, "/gateway", []conformtest.Request{{Method: "GET", Path: channel, Response: `{"type":0}`}}, nil, func(ctx context.Context, c *websocket.Conn) error {
		if err := wsjson.Write(ctx, c, map[string]any{"op": 10, "d": map[string]int{"heartbeat_interval": 45000}}); err != nil {
			return err
		}
		var identify struct {
			Op int
			D  map[string]any
		}
		if err := wsjson.Read(ctx, c, &identify); err != nil {
			return err
		}
		if identify.Op != 2 || identify.D["token"] != "fixture" {
			return fmt.Errorf("identify: %+v", identify)
		}
		for seq, id := range []string{"msg-1", "msg-1", "msg-2"} {
			data := fmt.Sprintf(`{"op":0,"s":%d,"t":"MESSAGE_CREATE","d":{"id":"%s","channel_id":"room","content":"hello","thread":{"id":"thread"},"author":{"id":"user","username":"alice"},"timestamp":"1970-01-01T00:02:03Z"}}`, seq+1, id)
			if err := c.Write(ctx, websocket.MessageText, []byte(data)); err != nil {
				return err
			}
		}
		return nil
	})
	want := sdk.InboundChannelMessage{SenderID: "alice#user", Text: "hello", EventID: "discord-msg-1", CreatedAt: 123, ThreadID: "thread"}
	next := want
	next.EventID = "discord-msg-2"
	conformtest.RunStream(t, conformtest.StreamFixture{
		Plugin:       &DiscordPlugin{gatewayURL: "ws" + strings.TrimPrefix(g.URL, "http") + "/gateway", httpClient: g.Client()},
		Config:       map[string]any{"bot_token": "fixture", "channel_id": "room"},
		Capabilities: sdk.ChannelCapabilities{Typing: true, Reactions: true, Threads: true, Edit: true, MultiAccount: true, Media: true, DirectTextMedia: true},
		Want:         want, Barrier: &next, Deliver: g.Deliver, Closed: g.Closed,
		Exercise: g.Exercise(map[string][]conformtest.Request{
			"thread":  {{Method: "POST", Path: "/api/v10/channels/thread/messages", BodyContains: conformtest.Text, Response: `{"id":"sent"}`}},
			"typing":  {{Method: "POST", Path: channel + "/typing"}},
			"send":    {{Method: "POST", Path: channel + "/messages", BodyContains: conformtest.Text, Response: `{"id":"sent"}`}},
			"edit":    {{Method: "PATCH", Path: channel + "/messages/msg-1", BodyContains: conformtest.Edit}},
			"react":   {{Method: "PUT", Path: channel + "/messages/msg-1/reactions/" + conformtest.Emoji + "/@me"}},
			"unreact": {{Method: "DELETE", Path: channel + "/messages/msg-1/reactions/" + conformtest.Emoji + "/@me"}},
		}),
	})
}
