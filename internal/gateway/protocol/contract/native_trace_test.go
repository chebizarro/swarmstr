package contract_test

import (
	"context"
	"encoding/json"
	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"metiq/internal/gateway/protocol/contractfixture"
)

func driveNativeTrace(t *testing.T, ctx context.Context, endpoint string, steps []traceStep,
	observations map[int]map[string]chan struct{}) {
	t.Helper()
	n := contractfixture.StartNative(t, ctx, strings.Repeat("00", 32))
	calls := map[string]int{}
	generation := 0
	defer func() { n.Close() }()
	for i, s := range steps {
		want := s.Error
		var r contractfixture.NativeReply
		switch s.Op {
		case "profileSave", "profileLoad", "profileRemove":
			r = n.Do(s.Op, map[string]any{"params": s.Params, "id": s.ID})
			if s.Payload != nil && !sameJSON(s.Payload, r.Value) {
				t.Fatalf("step %d: wanted profile %s, got %s", i, s.Payload, r.Value)
			}
		case "restart":
			if len(calls) != 0 {
				t.Fatal("restart with unawaited calls")
			}
			n.Close()
			n = contractfixture.StartNative(t, ctx, strings.Repeat("00", 32))
		case "capture", "quitCapture":
			r = n.Do(s.Op, map[string]any{"params": s.Params})
		case "dial":
			generation++
			role, scopes := s.Role, []string{"operator.read", "operator.admin", "operator.approvals", "operator.write"}
			if role == "node" {
				scopes = nil
			} else {
				role = "operator"
			}
			r = n.Do("dial", map[string]any{"endpoint": endpoint, "role": role, "scopes": scopes,
				"auth": map[string]string{"token": "trace"}})
			if s.Min != 0 || s.Max != 0 {
				// This trace also drives the configurable legacy CLI. The
				// desktop must still ask for v4 and reject the legacy daemon.
				want = "protocol"
			}
			if want == "" {
				var hello struct {
					Protocol int
					Auth     struct {
						Role   string
						Scopes []string
					}
				}
				if json.Unmarshal(r.Value, &hello) != nil || hello.Protocol != 4 ||
					hello.Auth.Role != role || !reflect.DeepEqual(hello.Auth.Scopes, s.Scopes) {
					t.Fatalf("step %d: wrong native hello: %s (%s)", i, r.Value, r.Error)
				}
			}
		case "subscribe":
			r = n.Do("subscribe", map[string]any{"events": s.Events, "buffer": s.Buffer})
		case "start", "call", "await":
			if s.Op == "await" {
				r = n.Await(calls[s.ID])
				delete(calls, s.ID)
			} else {
				args := map[string]any{"method": s.Method}
				if s.Params != nil {
					args["params"] = s.Params
				}
				if s.Binary != nil {
					args["binary"] = *s.Binary
				}
				id := n.Send("call", args)
				if s.Op == "start" {
					calls[s.ID] = id
					continue
				}
				r = n.Await(id)
			}
			if r.Error == "" {
				f := n.Frame(r.Value)
				if !f.OK {
					r.Error = f.Error.Code
				}
				if s.Payload != nil && !sameJSON(s.Payload, f.Payload) {
					t.Fatalf("step %d: wanted %s, got %s", i, s.Payload, f.Payload)
				}
			}
		case "seen":
			gen := s.Generation
			if gen == 0 {
				gen = generation
			}
			select {
			case <-observations[gen][s.ID]:
			case <-ctx.Done():
				t.Fatalf("missing native server observation %d:%s", gen, s.ID)
			}
		case "event":
			raw := n.Require("event", nil)
			var ev struct {
				Frame       json.RawMessage
				Text, State string
				Terminal    bool
			}
			if err := json.Unmarshal(raw, &ev); err != nil {
				t.Fatal(err)
			}
			f := n.Frame(ev.Frame)
			if f.Event != s.Event || s.Payload != nil && !sameJSON(f.Payload, s.Payload) ||
				s.Event == "chat" && (ev.Text != s.Text || ev.State != s.State || ev.Terminal != s.Terminal) {
				t.Fatalf("step %d: unexpected native event %s", i, raw)
			}
		case "history":
			f := n.Frame(n.Require("history", map[string]any{"session": s.Session}))
			var h struct {
				Kind     string
				Messages []json.RawMessage
			}
			if !f.OK || json.Unmarshal(f.Payload, &h) != nil || h.Kind != s.Kind || len(h.Messages) != s.Count {
				t.Fatalf("unexpected native history: %s", f.Payload)
			}
		case "closed":
			raw := n.Require("closed", nil)
			var reason string
			if json.Unmarshal(raw, &reason) != nil || reason == "" || want != "" && want != reason {
				t.Fatalf("expected close %q, got %s", want, raw)
			}
			continue
		case "interrupt":
			raw := n.Require("interrupt", nil)
			var interrupted bool
			if json.Unmarshal(raw, &interrupted) != nil || interrupted != s.Interrupted {
				t.Fatalf("unexpected native interruption %s", raw)
			}
		case "stale":
			r, want = n.Do("stale", nil), "closed"
		case "close":
			n.Require("close", nil)
		default:
			t.Fatalf("unknown native trace step %q", s.Op)
		}
		if r.Error != want {
			t.Fatalf("step %d (%s): want %q, got %q", i, s.Op, want, r.Error)
		}
	}
}

func TestNativeGatewayClientCancelledWaiter(t *testing.T) {
	if os.Getenv("METIQ_CONFORMANCE_NATIVE") == "" {
		t.Skip("run scripts/client-conformance.sh c")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	firstSeen := make(chan struct{})
	finish := make(chan error, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			finish <- err
			return
		}
		defer ws.CloseNow()
		err = serveTrace(ctx, ws, []traceStep{
			{Op: "push", Event: "connect.challenge", Payload: json.RawMessage(`{"nonce":"cancellation-fixture","ts":1000}`)},
			{Op: "expect", ID: "connect", Method: "connect"},
			{Op: "hello", ID: "connect", Scopes: []string{"operator.read"}},
			{Op: "expect", ID: "first", Method: "sessions.list"},
			{Op: "expect", ID: "second", Method: "sessions.list"},
			{Op: "reply", ID: "first", Payload: json.RawMessage(`{"sessions":[{"key":"cancelled"}]}`)},
			{Op: "reply", ID: "second", Payload: json.RawMessage(`{"sessions":[{"key":"live"}]}`)},
		}, map[string]chan struct{}{"connect": make(chan struct{}), "first": firstSeen, "second": make(chan struct{})}, true)
		if err == nil {
			err = wsjson.Write(ctx, ws, map[string]any{"type": "res", "id": "not-pending", "ok": true})
		}
		finish <- err
		_, _, _ = ws.Read(ctx)
	}))
	defer func() { cancel(); server.Close() }()
	n := contractfixture.StartNative(t, ctx, strings.Repeat("00", 32))
	n.Require("dial", map[string]any{"endpoint": "ws" + strings.TrimPrefix(server.URL, "http"),
		"scopes": []string{"operator.read"}, "auth": map[string]string{"token": "trace"}})
	id := n.Send("call", map[string]any{"method": "sessions.list", "cancelKey": "first"})
	select {
	case <-firstSeen:
	case <-ctx.Done():
		t.Fatal("first request did not reach the server")
	}
	n.Require("cancel", map[string]any{"key": "first"})
	if r := n.Await(id); r.Error != "cancelled" {
		t.Fatalf("expected cancellation, got %v", r)
	}
	frame := n.Frame(n.Require("call", map[string]any{"method": "sessions.list"}))
	if !frame.OK || !sameJSON(frame.Payload, json.RawMessage(`{"sessions":[{"key":"live"}]}`)) {
		t.Fatalf("cancelled response contaminated live call: %s", frame.Payload)
	}
	if state := n.Require("closed", nil); string(state) != `"protocol"` {
		t.Fatalf("unknown response ID did not invalidate the generation: %s", state)
	}
	select {
	case err := <-finish:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	n.Require("close", nil)
	n.Close()
}
