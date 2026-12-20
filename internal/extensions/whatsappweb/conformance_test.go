package whatsappweb

import (
	"bytes"
	"context"
	"encoding/hex"
	"fmt"
	"net/http"
	"slices"
	"testing"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"metiq/internal/extensions/conformtest"
	"metiq/internal/gateway/channels"
	"metiq/internal/plugins/sdk"
)

func TestAdapterConformance(t *testing.T) {
	const base = "/v1/accounts/fixture"
	const sender = "alice@s.whatsapp.net"
	msg := bridgeEvent{Type: "message", EventID: "message-1", MessageRef: "ref-1", SenderJID: sender, ThreadID: "room@g.us", ReplyToEventID: "prior", Text: "hello", Timestamp: 123}
	msg.Media = &bridgeMedia{DirectPath: "/v/t62/fixture.enc", Type: "document", Name: "fixture.txt", Key: bytes.Repeat([]byte{1}, 32)}
	barrier := msg
	barrier.Media = nil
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
	want.Attachments = []sdk.InboundAttachment{{Name: "fixture.txt", MIME: http.DetectContentType([]byte(conformtest.MediaBytes)), Data: []byte(conformtest.MediaBytes)}}
	next.EventID, next.Text = barrier.EventID, barrier.Text
	conformtest.RunStream(t, conformtest.StreamFixture{
		Plugin: &Plugin{mediaFetch: func(_ context.Context, url string, headers map[string]string, opts channels.SafeHTTPOptions) (channels.MediaBlob, error) {
			if url != "https://mmg.whatsapp.net/v/t62/fixture.enc" || len(headers) != 0 || !slices.Equal(opts.AllowedHosts, []string{"mmg.whatsapp.net"}) || opts.MaxBytes != (1<<20)+26 {
				return channels.MediaBlob{}, fmt.Errorf("wrong WhatsApp media fetch policy")
			}
			data, err := hex.DecodeString("467a8cd1029a24024f61963278fd0e765ee5f762f017adeaeb63")
			return channels.MediaBlob{Data: data}, err
		}}, Config: map[string]any{"bridge_url": g.URL, "account_id": "fixture"},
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

func TestInboundMediaRejectsTampering(t *testing.T) {
	m := bridgeMedia{DirectPath: "/v/t62/fixture.enc", Type: "document", Key: bytes.Repeat([]byte{1}, 32)}
	fetch := func(context.Context, string, map[string]string, channels.SafeHTTPOptions) (channels.MediaBlob, error) {
		data, err := hex.DecodeString("467a8cd1029a24024f61963278fd0e765ee5f762f017adeaeb62")
		return channels.MediaBlob{Data: data}, err
	}
	if _, err := m.load(context.Background(), fetch); err == nil {
		t.Fatal("accepted invalid media authentication tag")
	}
	m.DirectPath = "//example.test/v/media"
	if _, err := m.load(context.Background(), func(context.Context, string, map[string]string, channels.SafeHTTPOptions) (channels.MediaBlob, error) {
		t.Fatal("bridge supplied its own media host")
		return channels.MediaBlob{}, nil
	}); err == nil {
		t.Fatal("accepted an unpinned media host")
	}
}
