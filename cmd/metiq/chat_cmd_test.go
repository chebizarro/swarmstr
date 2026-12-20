package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"metiq/internal/gateway/protocol"
	"metiq/pkg/metiqclient"
)

type chatPeer struct {
	t   *testing.T
	ctx context.Context
	ws  *websocket.Conn
}

func (p chatPeer) read(method string) protocol.RequestFrame {
	p.t.Helper()
	var req protocol.RequestFrame
	if err := wsjson.Read(p.ctx, p.ws, &req); err != nil {
		p.t.Fatalf("read %s: %v", method, err)
	}
	if req.Method != method {
		p.t.Fatalf("method %q, want %q", req.Method, method)
	}
	return req
}

func (p chatPeer) send(v any) {
	p.t.Helper()
	if err := wsjson.Write(p.ctx, p.ws, v); err != nil {
		p.t.Fatal(err)
	}
}

func (p chatPeer) ack(req protocol.RequestFrame, body string) {
	p.send(map[string]any{"type": "res", "id": req.ID, "ok": true, "payload": json.RawMessage(body)})
}

func (p chatPeer) push(event, payload string) {
	p.send(map[string]any{"type": "event", "event": event, "payload": json.RawMessage(payload)})
}

func (p chatPeer) pushes(events ...string) {
	req := p.read("events.subscribe")
	var names struct{ Events []string }
	if err := json.Unmarshal(req.Params, &names); err != nil || !reflect.DeepEqual(names.Events, events) {
		p.t.Fatalf("subscription = %s, want %v", req.Params, events)
	}
	p.ack(req, string(req.Params))
}

func (p chatPeer) awaitExit() {
	var req protocol.RequestFrame
	if err := wsjson.Read(p.ctx, p.ws, &req); err == nil {
		p.t.Errorf("unexpected request: %s", req.Method)
	}
}

func terminalFixture(t *testing.T, events []string, methods []string, serve func(chatPeer, int)) (*terminalChat, *bytes.Buffer, *bytes.Buffer) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	var count atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.CloseNow()
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		p := chatPeer{t, ctx, conn}
		p.push("connect.challenge", `{"nonce":"fixture"}`)
		req := p.read("connect")
		var cp protocol.ConnectParams
		if json.Unmarshal(req.Params, &cp) != nil || cp.MinProtocol != 4 || cp.MaxProtocol != 4 {
			t.Fatalf("not a v4 connection: %s", req.Params)
		}
		p.send(map[string]any{"type": "res", "id": req.ID, "ok": true, "payload": map[string]any{
			"type": "hello-ok", "protocol": 4, "server": map[string]string{"connId": "fixture"},
			"auth":     map[string]any{"role": "operator", "scopes": []string{"operator.read", "operator.write", "operator.approvals", "operator.questions"}},
			"features": map[string]any{"chatHistoryDelta": true, "methods": append([]string{"events.subscribe", "chat.history", "agent", "chat.abort"}, methods...), "events": events},
		}})
		serve(p, int(count.Add(1)))
	}))
	t.Cleanup(srv.Close)
	out, ui := new(bytes.Buffer), new(bytes.Buffer)
	return &terminalChat{
		options: metiqclient.Options{Endpoint: "ws" + strings.TrimPrefix(srv.URL, "http")},
		key:     "s", out: out, ui: ui, backoff: time.Nanosecond,
	}, out, ui
}

const chatEmpty = `{"kind":"full","messages":[],"deltaCursor":"c0","stateRevision":{"inFlightRun":"idle"},"inFlightRun":null}`
const chatActive = `{"kind":"full","messages":[],"deltaCursor":"c0","stateRevision":{"inFlightRun":"active"},"inFlightRun":{"runId":"r"}}`
const chatFinal = `{"sessionKey":"s","runId":"r","seq":5,"state":"final","message":{"role":"assistant","content":[{"type":"text","text":"Hello!"}]}}`
const chatCommitted = `{"kind":"delta","messages":[{"entry_id":"u","role":"user","text":"Hi"},{"entry_id":"a","role":"assistant","text":"Hello!","meta":{"run_id":"r"}}],"deltaCursor":"c1","stateRevision":{"inFlightRun":"idle"},"inFlightRun":null}`

func runFixture(t *testing.T, cli *terminalChat, in io.Reader, signals <-chan os.Signal) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	return cli.run(ctx, in, signals)
}

func TestTerminalChatStreamingNonTTYGolden(t *testing.T) {
	events := []string{"chat", "tool.start", "tool.progress", "tool.result"}
	cli, out, ui := terminalFixture(t, events, []string{"openclaw.changes.list"}, func(p chatPeer, _ int) {
		p.pushes(events...)
		p.ack(p.read("chat.history"), chatEmpty)
		review := p.read("openclaw.changes.list")
		if string(review.Params) != `{"sessionKey":"s"}` {
			t.Fatalf("review params: %s", review.Params)
		}
		p.ack(review, `{"files":[]}`)
		req := p.read("agent")
		if string(req.Params) != `{"message":"Hi","session_id":"s"}` {
			t.Fatalf("agent params: %s", req.Params)
		}
		p.push("chat", `{"sessionKey":"s","runId":"r","seq":1,"state":"delta","deltaText":"wrong"}`)
		p.ack(req, `{"run_id":"r","status":"accepted"}`)
		p.push("tool.start", `{"session_id":"s","tool_name":"lookup"}`)
		p.push("tool.progress", `{"session_id":"s","tool_name":"lookup"}`)
		p.push("tool.result", `{"session_id":"s","tool_name":"lookup","result":"done"}`)
		p.push("chat", `{"sessionKey":"s","runId":"r","seq":2,"state":"delta","replace":true,"deltaText":""}`)
		p.push("chat", `{"sessionKey":"s","runId":"r","seq":4,"state":"delta","deltaText":"Hello"}`)
		p.push("chat", chatFinal)
		p.push("chat", chatFinal)
		p.ack(p.read("chat.history"), chatCommitted)
		p.awaitExit()
	})
	if err := runFixture(t, cli, strings.NewReader("/diff\n/review\nHi\n"), nil); err != nil {
		t.Fatal(err)
	}
	const want = "/diff unsupported: no authorized workspace diff operation is available\n{\n  \"files\": []\n}\n[draft +] wrong\n[tool.start] lookup \n[tool.progress] lookup \n[tool.result] lookup done\n[draft replace] \n[draft +] Hello\n"
	if out.String() != "Hello!\n" || ui.String() != want {
		t.Fatalf("stdout=%q\nstderr=%q", out, ui)
	}
}

func TestTerminalChatAttachResumeDelta(t *testing.T) {
	cli, out, ui := terminalFixture(t, []string{"chat"}, nil, func(p chatPeer, gen int) {
		p.pushes("chat")
		req := p.read("chat.history")
		if gen == 1 {
			p.ack(req, `{"kind":"full","messages":[{"entry_id":"old","role":"assistant","text":"Earlier"}],"deltaCursor":"c0","stateRevision":{"inFlightRun":"active"},"inFlightRun":{"runId":"r"}}`)
			p.push("chat", `{"sessionKey":"s","runId":"r","seq":3,"state":"delta","deltaText":"mid-run"}`)
			// A /resume request proves the prior delta reached the terminal
			// loop before the socket is dropped.
			p.ack(p.read("chat.history"), `{"kind":"delta","messages":[],"deltaCursor":"c0","stateRevision":{"inFlightRun":"active"}}`)
			p.read("chat.history") // second explicit /resume loses its reply
			return
		}
		var params map[string]json.RawMessage
		_ = json.Unmarshal(req.Params, &params)
		if string(params["cursor"]) != `"c0"` || string(params["knownState"]) != `{"inFlightRun":"active"}` {
			t.Fatalf("unfenced reconnect: %s", req.Params)
		}
		p.push("chat", chatFinal)
		p.ack(req, chatCommitted)
		p.awaitExit()
	})
	cli.replay = true
	if err := runFixture(t, cli, strings.NewReader("/resume\n/resume\n"), nil); err != nil {
		t.Fatal(err)
	}
	if out.String() != "Earlier\nHello!\n" || !strings.Contains(ui.String(), "[draft +] mid-run") || !strings.Contains(ui.String(), "draft interrupted") {
		t.Fatalf("stdout=%q stderr=%q", out, ui)
	}
}

func TestTerminalChatCancelThenExit(t *testing.T) {
	signals := make(chan os.Signal, 2)
	cli, _, _ := terminalFixture(t, []string{"chat"}, nil, func(p chatPeer, _ int) {
		p.pushes("chat")
		p.ack(p.read("chat.history"), chatActive)
		signals <- os.Interrupt
		req := p.read("chat.abort")
		if string(req.Params) != `{"session_id":"s"}` {
			t.Fatalf("abort target: %s", req.Params)
		}
		// The second signal exits even while the abort RPC is outstanding.
		signals <- os.Interrupt
		p.awaitExit()
	})
	if err := runFixture(t, cli, strings.NewReader(""), signals); err != nil {
		t.Fatal(err)
	}
}

type promptNotifier struct {
	buf    bytes.Buffer
	prompt chan struct{}
}

func (w *promptNotifier) Write(b []byte) (int, error) {
	if strings.Contains(string(b), "[approval a1]") {
		close(w.prompt)
	}
	return w.buf.Write(b)
}

func TestTerminalChatPromptsInline(t *testing.T) {
	cli, out, _ := terminalFixture(t, []string{"chat", "exec.approval.requested"}, []string{"exec.approval.list", "exec.approval.resolve", "question.list", "question.resolve"}, func(p chatPeer, _ int) {
		p.pushes("chat", "exec.approval.requested")
		p.ack(p.read("chat.history"), chatActive)
		p.ack(p.read("exec.approval.list"), `[]`)
		p.ack(p.read("question.list"), `{"questions":[]}`)
		p.push("exec.approval.requested", `{"id":"a1"}`)
		p.ack(p.read("exec.approval.list"), `[{"id":"a1","sessionKey":"s","command":"pwd","allowedDecisions":["allow-once","deny"]}]`)
		p.ack(p.read("question.list"), `{"questions":[{"id":"q1","sessionKey":"s","status":"pending","questions":[{"questionId":"choice","question":"Which?"}]}]}`)
		req := p.read("exec.approval.resolve")
		if string(req.Params) != `{"decision":"allow-once","id":"a1"}` {
			t.Fatalf("approval: %s", req.Params)
		}
		p.ack(req, `{}`)
		p.ack(p.read("exec.approval.list"), `[]`)
		const pending = `{"questions":[{"id":"q1","sessionKey":"s","status":"pending","questions":[{"questionId":"choice","question":"Which?"}]}]}`
		p.ack(p.read("question.list"), pending)
		req = p.read("question.resolve")
		if string(req.Params) != `{"answers":{"answers":{"choice":["yes"]}},"id":"q1"}` {
			t.Fatalf("answer: %s", req.Params)
		}
		p.ack(req, `{}`)
		p.ack(p.read("exec.approval.list"), `[]`)
		p.ack(p.read("question.list"), `{"questions":[]}`)
		p.push("chat", chatFinal)
		p.ack(p.read("chat.history"), chatCommitted)
		p.awaitExit()
	})
	reader, writer := io.Pipe()
	defer reader.Close()
	defer writer.Close()
	ui := &promptNotifier{prompt: make(chan struct{})}
	cli.ui = ui
	go func() {
		select {
		case <-ui.prompt:
			_, _ = fmt.Fprintln(writer, "/approve a1 allow-once\n/answer q1 {\"choice\":[\"yes\"]}")
		case <-time.After(5 * time.Second): // Failure watchdog, not a readiness cue.
		}
		_ = writer.Close()
	}()
	if err := runFixture(t, cli, reader, nil); err != nil {
		t.Fatal(err)
	}
	if out.String() != "Hello!\n" || !strings.Contains(ui.buf.String(), "[question q1/choice] Which?") {
		t.Fatalf("stdout=%q stderr=%q", out, ui.buf.String())
	}
}

func TestTerminalChatPagedCatchUp(t *testing.T) {
	for _, bridge := range []bool{true, false} {
		t.Run(fmt.Sprintf("bridge=%t", bridge), func(t *testing.T) {
			cli, out, ui := terminalFixture(t, []string{"chat"}, nil, func(p chatPeer, _ int) {
				p.pushes("chat")
				reply := func(cursorKey, cursor, body string) {
					p.t.Helper()
					req := p.read("chat.history")
					var params map[string]json.RawMessage
					if json.Unmarshal(req.Params, &params) != nil || (cursorKey != "" && string(params[cursorKey]) != fmt.Sprintf("%q", cursor)) {
						p.t.Fatalf("unexpected history request: %s", req.Params)
					}
					if cursorKey == "beforeCursor" && (params["cursor"] != nil || params["knownState"] != nil) {
						p.t.Fatalf("older page sent delta state: %s", req.Params)
					}
					p.ack(req, body)
				}
				reply("", "", `{"kind":"full","messages":[{"entry_id":"anchor","role":"assistant","text":"Anchor"}],"deltaCursor":"c0"}`)
				reply("cursor", "c0", `{"kind":"full","messages":[{"entry_id":"new","role":"assistant","text":"New"}],"olderCursor":"p2","deltaCursor":"c1","stateRevision":{"inFlightRun":"head"}}`)
				reply("beforeCursor", "p2", `{"kind":"full","messages":[{"entry_id":"middle","role":"assistant","text":"Middle"},{"entry_id":"new","role":"assistant","text":"New"}],"olderCursor":"p1","deltaCursor":"older"}`)
				first := `{"entry_id":"anchor","role":"assistant","text":"Anchor"}`
				if !bridge {
					first = `{"entry_id":"replacement","role":"assistant","text":"Replacement"}`
				}
				reply("beforeCursor", "p1", `{"kind":"full","messages":[`+first+`,{"entry_id":"old","role":"assistant","text":"Old"}],"deltaCursor":"oldest"}`)
				reply("cursor", "c1", `{"kind":"delta","messages":[],"deltaCursor":"c1"}`)
				p.awaitExit()
			})
			cli.replay = true
			if err := runFixture(t, cli, strings.NewReader("/resume\n/resume\n"), nil); err != nil {
				t.Fatal(err)
			}
			want := "Anchor\nOld\nMiddle\nNew\n"
			if !bridge {
				want = "Anchor\nReplacement\nOld\nMiddle\nNew\n"
			}
			if out.String() != want || strings.Contains(ui.String(), "catch-up incomplete") == bridge {
				t.Fatalf("stdout=%q stderr=%q", out, ui)
			}
		})
	}
}

func TestTerminalChatSecretAnswer(t *testing.T) {
	const pending = `{"questions":[{"id":"q1","sessionKey":"s","status":"pending","questions":[{"questionId":"secret","question":"Value?","isSecret":true}]}]}`
	cli, out, ui := terminalFixture(t, []string{"chat"}, []string{"question.list", "question.resolve"}, func(p chatPeer, _ int) {
		p.pushes("chat")
		p.ack(p.read("chat.history"), chatActive)
		p.ack(p.read("question.list"), pending)
		req := p.read("question.resolve")
		if string(req.Params) != `{"answers":{"answers":{"secret":["fake-value"]}},"id":"q1"}` {
			t.Error("wrong secret answer payload")
		}
		p.ack(req, `{}`)
		p.ack(p.read("question.list"), `{"questions":[]}`)
		p.push("chat", chatFinal)
		p.ack(p.read("chat.history"), chatCommitted)
		p.awaitExit()
	})
	cli.tty = true
	modes := make(chan string, 2)
	cli.secretMode = func() (func() error, error) {
		modes <- "hidden"
		return func() error { modes <- "restored"; return nil }, nil
	}
	in := strings.NewReader("/answer q1 {\"secret\":[\"rejected-inline\"]}\n/answer q1\n{\"secret\":[\"fake-value\"]}\n")
	if err := runFixture(t, cli, in, nil); err != nil {
		t.Fatal(err)
	}
	close(modes)
	if first, second := <-modes, <-modes; first != "hidden" || second != "restored" {
		t.Fatalf("mode transitions: %q, %q", first, second)
	}
	if strings.Contains(out.String()+ui.String(), "fake-value") || strings.Contains(ui.String(), "rejected-inline") ||
		!strings.Contains(ui.String(), "do not enter secret answers inline") || !strings.Contains(ui.String(), "Answer JSON (hidden):") {
		t.Fatal("secret answer was displayed or prompt guidance was missing")
	}
}
