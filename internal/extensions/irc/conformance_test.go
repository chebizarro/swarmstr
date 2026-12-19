package irc

import (
	"context"
	"net"
	"testing"

	"metiq/internal/extensions/conformtest"
	"metiq/internal/plugins/sdk"
)

func TestAdapterConformance(t *testing.T) {
	peer := conformtest.NewSocket(t, func(p *conformtest.LinePeer) error {
		if err := p.Expect("NICK bot", "USER bot 0 * :bot"); err != nil {
			return err
		}
		if err := p.WriteLines(":server 001 bot :welcome"); err != nil {
			return err
		}
		if err := p.Expect("JOIN #room"); err != nil {
			return err
		}
		if err := p.WriteLines("PING :fixture"); err != nil {
			return err
		}
		if err := p.Expect("PONG :fixture"); err != nil {
			return err
		}
		if err := p.WriteLines(":alice!u@h PRIVMSG #room :hello"); err != nil {
			return err
		}
		if err := p.Expect("PRIVMSG #room :" + conformtest.Text); err != nil {
			return err
		}
		return p.EOF()
	})
	conformtest.RunStream(t, conformtest.StreamFixture{
		Plugin:       &IRCPlugin{dial: func(context.Context, string) (net.Conn, error) { return peer.Client, nil }},
		Config:       map[string]any{"host": "fixture.invalid", "nick": "bot", "tls": false, "channels": []string{"#room"}},
		Capabilities: sdk.ChannelCapabilities{MultiAccount: true},
		Want:         sdk.InboundChannelMessage{SenderID: "alice", Text: "hello"},
		NoMessageID:  "Base IRC PRIVMSG does not carry a stable message identifier; identical text can be separate messages.",
		Deliver:      func(context.Context) {}, Closed: peer.Closed, Exercise: peer.ExerciseWrite,
	})
}
