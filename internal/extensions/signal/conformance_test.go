package signal

import (
	"context"
	"fmt"
	"testing"

	"github.com/coder/websocket"
	"metiq/internal/extensions/conformtest"
	"metiq/internal/plugins/sdk"
)

func TestAdapterConformance(t *testing.T) {
	const account = "+15550000000"
	const sender = "+15551112222"
	g := conformtest.NewGateway(t, "/v1/receive/"+account, nil, nil, func(ctx context.Context, c *websocket.Conn) error {
		for i, ts := range []int{123000, 123000, 124000} {
			data := fmt.Sprintf(`{"envelope":{"source":"%s","timestamp":%d,"dataMessage":{"message":"hello"}}}`, sender, ts)
			if i == 0 {
				data = `{"jsonrpc":"2.0","method":"receive","params":` + data + `}`
			}
			if err := c.Write(ctx, websocket.MessageText, []byte(data)); err != nil {
				return err
			}
		}
		return nil
	})
	want := sdk.InboundChannelMessage{SenderID: sender, Text: "hello", EventID: "signal-" + sender + "-123000"}
	next := want
	next.EventID = "signal-" + sender + "-124000"
	conformtest.RunStream(t, conformtest.StreamFixture{
		Plugin: &SignalPlugin{}, Config: map[string]any{"api_url": g.URL, "account": account},
		Capabilities: sdk.ChannelCapabilities{Typing: true, Reactions: true, Reply: true, Media: true, DirectTextMedia: true, MultiAccount: true},
		Want:         want, Barrier: &next, Deliver: g.Deliver, Closed: func(ctx context.Context) {
			g.Closed(ctx)
			if registeredSignalBot(conformtest.ChannelID) != nil {
				t.Error("Signal handle still registered")
			}
		},
		Exercise: g.Exercise(map[string][]conformtest.Request{
			"reply":   {{Method: "POST", Path: "/v2/send", BodyContains: `"quote_timestamp":123000,"quote_author":"+15551112222"`, Response: `{"timestamp":567}`}},
			"media":   {{Method: "POST", Path: "/v2/send", BodyContains: "Zml4dHVyZS1tZWRpYQ==", Response: `{"timestamp":567}`}},
			"typing":  {{Method: "PUT", Path: "/v1/typing-indicator/" + account, BodyContains: sender}},
			"send":    {{Method: "POST", Path: "/v2/send", BodyContains: conformtest.Text, Response: `{"timestamp":567}`}},
			"react":   {{Method: "POST", Path: "/v1/react/" + account, BodyContains: `"target_sent_timestamp":"123000"`}},
			"unreact": {{Method: "POST", Path: "/v1/react/" + account, BodyContains: `"remove":true`}},
		}),
	})
}
