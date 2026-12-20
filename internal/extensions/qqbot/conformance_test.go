package qqbot

import (
	"context"
	"fmt"
	"testing"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"metiq/internal/extensions/conformtest"
	"metiq/internal/plugins/sdk"
)

func TestAdapterConformance(t *testing.T) {
	g := conformtest.NewGateway(t, "/events", []conformtest.Request{
		{Method: "POST", Path: "/app/getAppAccessToken", BodyContains: "clientSecret", Response: `{"access_token":"fixture","expires_in":7200}`},
		{Method: "GET", Path: "/gateway", Response: `{"url":"ws://{fixture_host}/events"}`},
	}, nil, func(ctx context.Context, c *websocket.Conn) error {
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
		if identify.Op != 2 || identify.D["token"] != "QQBot fixture" {
			return fmt.Errorf("identify: %+v", identify)
		}
		for seq, id := range []string{"msg-1", "msg-1", "msg-2"} {
			data := fmt.Sprintf(`{"op":0,"s":%d,"t":"C2C_MESSAGE_CREATE","d":{"id":"%s","author":{"user_openid":"alice"},"content":"hello","timestamp":"1970-01-01T00:02:03Z"}}`, seq+1, id)
			if err := c.Write(ctx, websocket.MessageText, []byte(data)); err != nil {
				return err
			}
		}
		return nil
	})
	want := sdk.InboundChannelMessage{SenderID: "alice", Text: "hello", EventID: "msg-1", ThreadID: "c2c:alice", CreatedAt: 123}
	next := want
	next.EventID = "msg-2"
	conformtest.RunStream(t, conformtest.StreamFixture{
		Plugin:       &QQBotPlugin{apiBase: g.URL},
		Config:       map[string]any{"app_id": "app", "client_secret": "fixture"},
		Capabilities: sdk.ChannelCapabilities{Typing: true, MultiAccount: true},
		Want:         want, Barrier: &next, Deliver: g.Deliver, Closed: g.Closed,
		Exercise: g.Exercise(map[string][]conformtest.Request{
			"typing": {{Method: "POST", Path: "/v2/users/alice/messages", BodyContains: `"input_second":5`}},
			"send":   {{Method: "POST", Path: "/v2/users/alice/messages", BodyContains: conformtest.Text}},
		}),
	})
}
