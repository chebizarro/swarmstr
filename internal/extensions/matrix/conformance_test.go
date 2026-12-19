package matrix

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"testing"

	"metiq/internal/extensions/conformtest"
	"metiq/internal/plugins/sdk"
)

func TestAdapterConformance(t *testing.T) {
	const api = "/_matrix/client/v3"
	const room = "!room:fixture"
	const roomPath = api + "/rooms/" + room
	pending, canceled := make(chan struct{}), make(chan struct{})
	event := func(id string) string {
		return fmt.Sprintf(`{"type":"m.room.message","event_id":"%s","sender":"@alice:fixture","content":{"msgtype":"m.text","body":"hello"}}`, id)
	}
	g := conformtest.NewLongPollGateway(t, api+"/sync", []conformtest.Request{{Method: "GET", Path: api + "/account/whoami", Response: `{"user_id":"@bot:fixture"}`}}, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Query().Get("timeout") != "30000" {
			t.Errorf("not Matrix long poll: %s %s", r.Method, r.URL)
			http.Error(w, "unexpected request", 400)
			return
		}
		batch, events := "", ""
		switch r.URL.Query().Get("since") {
		case "":
			batch, events = "one", event("$message")
		case "one":
			batch, events = "two", event("$message")+","+event("$barrier")
		case "two":
			close(pending)
			<-r.Context().Done()
			close(canceled)
			return
		default:
			t.Errorf("unexpected cursor %s", r.URL)
			http.Error(w, "unexpected cursor", 400)
			return
		}
		io.WriteString(w, fmt.Sprintf(`{"next_batch":"%s","rooms":{"join":{"%s":{"timeline":{"events":[%s]}}}}}`, batch, room, events))
	})
	want := sdk.InboundChannelMessage{SenderID: "@alice:fixture", Text: "hello", EventID: "$message"}
	next := want
	next.EventID = "$barrier"
	conformtest.RunStream(t, conformtest.StreamFixture{
		Plugin: &MatrixPlugin{}, Config: map[string]any{"homeserver_url": g.URL, "access_token": "fixture", "channel_id": room},
		Capabilities: sdk.ChannelCapabilities{Typing: true, Reactions: true, Threads: true, Edit: true, MultiAccount: true, Media: true, DirectTextMedia: true},
		Want:         want, Barrier: &next,
		Deliver: func(ctx context.Context) {
			select {
			case <-pending:
			case <-ctx.Done():
				t.Fatal("next long poll was not issued")
			}
		},
		Closed: func(ctx context.Context) {
			select {
			case <-canceled:
			case <-ctx.Done():
				t.Fatal("long poll was not canceled by Close")
			}
			g.Closed(ctx)
		},
		Exercise: g.Exercise(map[string][]conformtest.Request{
			"thread":  {{Method: "PUT", Path: roomPath + "/send/m.room.message/*", BodyContains: `"rel_type":"m.thread"`, Response: `{"event_id":"$sent"}`}},
			"typing":  {{Method: "PUT", Path: roomPath + "/typing/@bot:fixture", BodyContains: `"timeout":5000`}},
			"send":    {{Method: "PUT", Path: roomPath + "/send/m.room.message/*", BodyContains: conformtest.Text, Response: `{"event_id":"$sent"}`}},
			"edit":    {{Method: "PUT", Path: roomPath + "/send/m.room.message/*", BodyContains: `"rel_type":"m.replace"`}},
			"react":   {{Method: "PUT", Path: roomPath + "/send/m.reaction/*", BodyContains: `"event_id":"$message"`, Response: `{"event_id":"$reaction"}`}},
			"unreact": {{Method: "PUT", Path: roomPath + "/redact/$reaction/*"}},
		}),
	})
}
