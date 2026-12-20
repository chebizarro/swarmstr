package mattermost

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"metiq/internal/extensions/conformtest"
	"metiq/internal/plugins/sdk"
)

func TestAdapterConformance(t *testing.T) {
	const api = "/api/v4"
	g := conformtest.NewGateway(t, api+"/websocket", []conformtest.Request{
		{Method: "GET", Path: api + "/teams", Response: `[{"id":"team-id","name":"team"}]`},
		{Method: "GET", Path: api + "/teams/team-id/channels/name/channel", Response: `{"id":"room"}`},
		{Method: "GET", Path: api + "/users/me", Response: `{"id":"bot","username":"bot"}`},
	}, nil, func(ctx context.Context, c *websocket.Conn) error {
		var auth struct {
			Action string
			Data   map[string]string
		}
		if err := wsjson.Read(ctx, c, &auth); err != nil {
			return err
		}
		if auth.Action != "authentication_challenge" || auth.Data["token"] != "fixture" {
			return fmt.Errorf("authentication: %+v", auth)
		}
		if err := wsjson.Write(ctx, c, map[string]any{"event": "hello"}); err != nil {
			return err
		}
		for _, id := range []string{"post-1", "post-1", "post-2"} {
			b, err := json.Marshal(mmPost{ID: id, UserID: "alice", ChannelID: "room", Message: "hello"})
			if err != nil {
				return err
			}
			if err := wsjson.Write(ctx, c, map[string]any{"event": "posted", "data": map[string]string{"post": string(b)}}); err != nil {
				return err
			}
		}
		return nil
	})
	want := sdk.InboundChannelMessage{SenderID: "alice", Text: "hello", EventID: "mm-post-1"}
	next := want
	next.EventID = "mm-post-2"
	conformtest.RunStream(t, conformtest.StreamFixture{
		Plugin: &MattermostPlugin{}, Config: map[string]any{"base_url": g.URL, "bot_token": "fixture", "team_name": "team", "channel_name": "channel"},
		Capabilities: sdk.ChannelCapabilities{Typing: true, Reactions: true, Threads: true, Edit: true, Media: true, DirectTextMedia: true, MultiAccount: true},
		Want:         want, Barrier: &next, Reaction: "thumbsup", Deliver: g.Deliver, Closed: g.Closed,
		Exercise: g.Exercise(map[string][]conformtest.Request{
			"typing": {{Method: "POST", Path: api + "/users/bot/typing", BodyContains: `"channel_id":"room"`}},
			"media": {{Method: "POST", Path: api + "/files", BodyContains: conformtest.MediaBytes, Response: `{"file_infos":[{"id":"file1"}]}`},
				{Method: "POST", Path: api + "/posts", BodyContains: `"file_ids":["file1"]`}},
			"thread":  {{Method: "POST", Path: api + "/posts", BodyContains: `"root_id":"post-1"`}},
			"send":    {{Method: "POST", Path: api + "/posts", BodyContains: conformtest.Text}},
			"edit":    {{Method: "PUT", Path: api + "/posts/post-1/patch", BodyContains: conformtest.Edit}},
			"react":   {{Method: "POST", Path: api + "/reactions", BodyContains: `"post_id":"post-1"`}},
			"unreact": {{Method: "DELETE", Path: api + "/users/bot/posts/post-1/reactions/thumbsup"}},
		}),
	})
}
