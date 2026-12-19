package twitch

import (
	"context"
	"crypto/tls"
	"net"
	"testing"

	"metiq/internal/extensions/conformtest"
	"metiq/internal/plugins/sdk"
)

func TestAdapterConformance(t *testing.T) {
	peer := conformtest.NewSocket(t, func(p *conformtest.LinePeer) error {
		if err := p.Expect("CAP REQ :twitch.tv/tags twitch.tv/commands", "PASS oauth:fixture", "NICK bot"); err != nil {
			return err
		}
		if err := p.WriteLines(":tmi.twitch.tv 001 bot :welcome"); err != nil {
			return err
		}
		if err := p.Expect("JOIN #first", "JOIN #room"); err != nil {
			return err
		}
		if err := p.WriteLines("PING :fixture"); err != nil {
			return err
		}
		if err := p.Expect("PONG :fixture"); err != nil {
			return err
		}
		if err := p.WriteLines("@id=msg-1 :alice!u@h PRIVMSG #room :hello", "@id=msg-1 :alice!u@h PRIVMSG #room :hello", "@id=msg-2 :alice!u@h PRIVMSG #room :hello"); err != nil {
			return err
		}
		if err := p.Expect("PRIVMSG #room :" + conformtest.Text); err != nil {
			return err
		}
		return p.EOF()
	})
	want := sdk.InboundChannelMessage{SenderID: "alice", ThreadID: "#room", EventID: "msg-1", Text: "hello"}
	next := want
	next.EventID = "msg-2"
	conformtest.RunStream(t, conformtest.StreamFixture{
		Plugin: &TwitchPlugin{dial: func(context.Context, string, *tls.Config) (net.Conn, error) { return peer.Client, nil }},
		Config: map[string]any{"oauth_token": "oauth:fixture", "nick": "bot", "channels": []any{"#first", "#room"}},
		Want:   want, Barrier: &next, Deliver: func(context.Context) {}, Closed: peer.Closed, Exercise: peer.ExerciseWrite,
	})
}
