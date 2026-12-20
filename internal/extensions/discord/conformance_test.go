package discord

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"metiq/internal/extensions/conformtest"
	"metiq/internal/gateway/channels"
	"metiq/internal/plugins/sdk"
)

func TestAdapterConformance(t *testing.T) {
	const attachment = "https://cdn.discordapp.com/attachments/123/456/test.png"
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
			data := fmt.Sprintf(`{"op":0,"s":%d,"t":"MESSAGE_CREATE","d":{"id":"%s","channel_id":"room","content":"hello","thread":{"id":"thread"},"attachments":[{"url":%q,"content_type":"image/png"}],"author":{"id":"user","username":"alice"},"timestamp":"1970-01-01T00:02:03Z"}}`, seq+1, id, attachment)
			if err := c.Write(ctx, websocket.MessageText, []byte(data)); err != nil {
				return err
			}
		}
		return nil
	})
	want := sdk.InboundChannelMessage{SenderID: "alice#user", Text: "hello", EventID: "discord-msg-1", CreatedAt: 123, ThreadID: "thread", MediaURL: attachment, MediaMIME: "image/png"}
	want.Attachments = []sdk.InboundAttachment{{MIME: "image/png", Data: []byte("\x89PNG\r\n\x1a\n")}}
	next := want
	next.EventID = "discord-msg-2"
	conformtest.RunStream(t, conformtest.StreamFixture{
		Plugin: &DiscordPlugin{gatewayURL: "ws" + strings.TrimPrefix(g.URL, "http") + "/gateway", httpClient: g.Client(), mediaFetch: func(_ context.Context, ref string, headers map[string]string, opts channels.SafeHTTPOptions) (channels.MediaBlob, error) {
			if ref != attachment || len(headers) != 0 || len(opts.AllowedHosts) != 2 || opts.MaxBytes != channels.DefaultMaxMediaBytes {
				return channels.MediaBlob{}, fmt.Errorf("unexpected Discord fetch policy")
			}
			return channels.MediaBlob{MIME: "image/png", Data: []byte("\x89PNG\r\n\x1a\n")}, nil
		}},
		VoiceNote:    true,
		Config:       map[string]any{"bot_token": "fixture", "channel_id": "room"},
		Capabilities: sdk.ChannelCapabilities{Typing: true, Audio: true, Reactions: true, Threads: true, Edit: true, MultiAccount: true, Media: true, DirectTextMedia: true},
		RemoteMedia:  true, Want: want, Barrier: &next, Deliver: g.Deliver, Closed: g.Closed,
		Exercise: g.Exercise(map[string][]conformtest.Request{
			"voice-note": {{Method: "POST", Path: channel + "/messages", BodyContains: `{"attachments":[{"duration_secs":1.25,"filename":"audio.ogg","id":0,"waveform":"AID/"}],"flags":8192}`, Response: `{"id":"sent"}`}},
			"audio":      {{Method: "POST", Path: channel + "/messages", BodyContains: conformtest.AudioBytes, Response: `{"id":"sent"}`}},
			"media":      {{Method: "POST", Path: channel + "/messages", BodyContains: conformtest.MediaURL, Response: `{"id":"sent"}`}},
			"thread":     {{Method: "POST", Path: "/api/v10/channels/thread/messages", BodyContains: conformtest.Text, Response: `{"id":"sent"}`}},
			"typing":     {{Method: "POST", Path: channel + "/typing"}},
			"send":       {{Method: "POST", Path: channel + "/messages", BodyContains: conformtest.Text, Response: `{"id":"sent"}`}},
			"edit":       {{Method: "PATCH", Path: channel + "/messages/msg-1", BodyContains: conformtest.Edit}},
			"react":      {{Method: "PUT", Path: channel + "/messages/msg-1/reactions/" + conformtest.Emoji + "/@me"}},
			"unreact":    {{Method: "DELETE", Path: channel + "/messages/msg-1/reactions/" + conformtest.Emoji + "/@me"}},
		}),
	})
}

func TestResolveMediaRejectsNonCDNReferences(t *testing.T) {
	b := &discordBot{}
	for _, ref := range []string{"https://127.0.0.1/attachments/x", "https://cdn.discordapp.com.evil.test/attachments/x", "http://cdn.discordapp.com/attachments/x", "https://user@cdn.discordapp.com/attachments/x", "https://cdn.discordapp.com:8443/attachments/x"} {
		if _, err := b.ResolveMedia(context.Background(), ref); err == nil || !strings.Contains(err.Error(), "invalid CDN attachment reference") {
			t.Errorf("ResolveMedia(%q) returned %v", ref, err)
		}
	}
}
