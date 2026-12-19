package matrix

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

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
			"media": {{Method: "POST", Path: "/_matrix/media/v3/upload", BodyContains: conformtest.MediaBytes, Response: `{"content_uri":"mxc://fixture/file"}`},
				{Method: "PUT", Path: roomPath + "/send/m.room.message/*", BodyContains: `"url":"mxc://fixture/file"`, Response: `{"event_id":"$sent"}`}},
			"thread":  {{Method: "PUT", Path: roomPath + "/send/m.room.message/*", BodyContains: `"rel_type":"m.thread"`, Response: `{"event_id":"$sent"}`}},
			"typing":  {{Method: "PUT", Path: roomPath + "/typing/@bot:fixture", BodyContains: `"timeout":5000`}},
			"send":    {{Method: "PUT", Path: roomPath + "/send/m.room.message/*", BodyContains: conformtest.Text, Response: `{"event_id":"$sent"}`}},
			"edit":    {{Method: "PUT", Path: roomPath + "/send/m.room.message/*", BodyContains: `"rel_type":"m.replace"`}},
			"react":   {{Method: "PUT", Path: roomPath + "/send/m.reaction/*", BodyContains: `"event_id":"$message"`, Response: `{"event_id":"$reaction"}`}},
			"unreact": {{Method: "PUT", Path: roomPath + "/redact/$reaction/*"}},
		}),
	})
}

// The fake homeserver, not either handle, owns the receipt. Put a different
// user's matching annotation on the first page to exercise ownership and paging.
func TestReactionReceiptAfterRestart(t *testing.T) {
	const prefix = "/_matrix/client/v3"
	const room = prefix + "/rooms/!room:fixture"
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var added, removed atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Header.Get("Authorization") != "Bearer fixture" {
			t.Error("missing fixture authorization")
		}
		switch path := req.URL.Path; {
		case path == prefix+"/account/whoami":
			io.WriteString(w, `{"user_id":"@bot:fixture"}`)
		case path == prefix+"/sync":
			<-req.Context().Done()
		case strings.HasPrefix(path, room+"/send/m.reaction/") && req.Method == http.MethodPut:
			added.Store(true)
			io.WriteString(w, `{"event_id":"$ours"}`)
		case path == room+"/relations/$message/m.annotation/m.reaction" && req.Method == http.MethodGet:
			if !added.Load() {
				t.Error("looked up a reaction before it was sent")
			}
			sender, id, next := "@other:fixture", "$theirs", "page2"
			switch req.URL.Query().Get("from") {
			case "":
			case "page2":
				sender, id, next = "@bot:fixture", "$ours", ""
			default:
				t.Errorf("unexpected pagination cursor: %s", req.URL)
			}
			fmt.Fprintf(w, `{"next_batch":%q,"chunk":[{"type":"m.reaction","event_id":%q,"sender":%q,"content":{"m.relates_to":{"rel_type":"m.annotation","event_id":"$message","key":"👍"}}}]}`, next, id, sender)
		case strings.HasPrefix(path, room+"/redact/$ours/") && req.Method == http.MethodPut:
			removed.Store(true)
			io.WriteString(w, `{"event_id":"$redaction"}`)
		default:
			t.Errorf("unexpected request %s %s", req.Method, req.URL)
			http.NotFound(w, req)
		}
	}))
	defer srv.Close()
	connect := func() sdk.ChannelHandle {
		t.Helper()
		h, err := (&MatrixPlugin{}).Connect(ctx, "restart", map[string]any{"homeserver_url": srv.URL, "access_token": "fixture", "channel_id": "!room:fixture"}, func(sdk.InboundChannelMessage) {})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(h.Close)
		return h
	}
	first := connect()
	if err := first.(sdk.ReactionHandle).AddReaction(ctx, "$message", "👍"); err != nil {
		t.Fatal(err)
	}
	first.Close()
	second := connect()
	defer second.Close()
	if err := second.(sdk.ReactionHandle).RemoveReaction(ctx, "$message", "👍"); err != nil {
		t.Fatal(err)
	}
	if !removed.Load() {
		t.Fatal("reaction was not redacted")
	}
}
