package whatsappweb

import (
	"context"
	"testing"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"metiq/internal/extensions/conformtest"
	"metiq/internal/plugins/sdk"
)

func TestAdapterConformance(t *testing.T) {
	const base = "/v1/accounts/fixture"
	const sender = "alice@s.whatsapp.net"
	msg := bridgeEvent{Type: "message", EventID: "message-1", MessageRef: "ref-1", SenderJID: sender, ThreadID: "room@g.us", ReplyToEventID: "prior", Text: "hello", Timestamp: 123}
	barrier := msg
	barrier.EventID, barrier.MessageRef, barrier.Text = "message-2", "ref-2", "barrier"
	g := conformtest.NewGateway(t, base+"/events", []conformtest.Request{{Method: "POST", Path: base + "/session/start", Response: `{"ok":true}`}}, []conformtest.Request{{Method: "POST", Path: base + "/session/stop", Response: `{"ok":true}`}},
		func(ctx context.Context, c *websocket.Conn) error {
			for _, ev := range []bridgeEvent{msg, msg, barrier} {
				if err := wsjson.Write(ctx, c, ev); err != nil {
					return err
				}
			}
			return nil
		})
	want := sdk.InboundChannelMessage{SenderID: sender, EventID: msg.EventID, Text: msg.Text, ThreadID: msg.ThreadID, CreatedAt: 123, ReplyToEventID: "prior"}
	next := want
	next.EventID, next.Text = barrier.EventID, barrier.Text
	conformtest.RunStream(t, conformtest.StreamFixture{
		Plugin: &Plugin{}, Config: map[string]any{"bridge_url": g.URL, "account_id": "fixture"},
		Capabilities: sdk.ChannelCapabilities{Typing: true, Reactions: true, MultiAccount: true, Media: true, DirectTextMedia: true},
		Want:         want, Barrier: &next, Deliver: g.Deliver, Closed: g.Closed,
		Exercise: g.Exercise(map[string][]conformtest.Request{
			"media":   {{Method: "POST", Path: base + "/messages/media", BodyContains: `"data_base64":"Zml4dHVyZS1tZWRpYQ=="`, Response: `{"ok":true}`}},
			"typing":  {{Method: "POST", Path: base + "/typing", BodyContains: `"typing":true`, Response: `{"ok":true}`}},
			"send":    {{Method: "POST", Path: base + "/messages", BodyContains: conformtest.Text, Response: `{"ok":true}`}},
			"react":   {{Method: "POST", Path: base + "/reactions", BodyContains: `"message_ref":"ref-1","remove":false`, Response: `{"ok":true}`}},
			"unreact": {{Method: "POST", Path: base + "/reactions", BodyContains: `"message_ref":"ref-1","remove":true`, Response: `{"ok":true}`}},
		}),
	})
}
