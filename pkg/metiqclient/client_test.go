package metiqclient_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"metiq/internal/gateway/protocol"
	"metiq/pkg/metiqclient"
)

func fixture(t *testing.T, script func(context.Context, *websocket.Conn) error) (context.Context, metiqclient.Options) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err == nil {
			defer conn.CloseNow()
			err = script(ctx, conn)
		}
		if err != nil {
			t.Errorf("gateway fixture: %v", err)
		}
	}))
	t.Cleanup(func() { cancel(); srv.Close() })
	return ctx, metiqclient.Options{
		Endpoint: "ws" + strings.TrimPrefix(srv.URL, "http"),
		Client:   metiqclient.ClientMetadata{ID: "test", Version: "test", Platform: "test", Mode: "cli"},
	}
}

func receive(ctx context.Context, conn *websocket.Conn, method string) (protocol.RequestFrame, error) {
	var f protocol.RequestFrame
	if err := wsjson.Read(ctx, conn, &f); err != nil {
		return f, err
	}
	if f.Type != "req" || f.ID == "" || (method != "" && f.Method != method) {
		return f, fmt.Errorf("unexpected request: %+v, wanted %q", f, method)
	}
	return f, nil
}

func push(ctx context.Context, conn *websocket.Conn, name string, payload any) error {
	return wsjson.Write(ctx, conn, map[string]any{"type": "event", "event": name, "payload": payload})
}

func respond(ctx context.Context, conn *websocket.Conn, id string, payload any) error {
	return wsjson.Write(ctx, conn, map[string]any{"type": "res", "id": id, "ok": true, "payload": payload, "futureField": true})
}

func hello(ctx context.Context, conn *websocket.Conn, delta bool) error {
	if err := push(ctx, conn, "connect.challenge", map[string]string{"nonce": "challenge"}); err != nil {
		return err
	}
	req, err := receive(ctx, conn, "connect")
	if err != nil {
		return err
	}
	var p protocol.ConnectParams
	if err := json.Unmarshal(req.Params, &p); err != nil || p.Auth == nil || p.Auth.Nonce != "challenge" || p.MinProtocol != 4 || p.MaxProtocol != 4 {
		return fmt.Errorf("invalid connect params: %s (%v)", req.Params, err)
	}
	if err := push(ctx, conn, "presence.updated", nil); err != nil {
		return err
	}
	return respond(ctx, conn, req.ID, map[string]any{
		"type": "hello-ok", "protocol": 4, "server": map[string]string{"connId": "fixture"},
		"features": map[string]any{"methods": []string{"events.subscribe", "chat.history"}, "events": []string{"chat"}, "chatHistoryDelta": delta},
		"auth":     map[string]any{"role": "operator", "scopes": []string{"operator.read"}},
		"snapshot": strings.Repeat("x", 64<<10), // exceeds the WS library's default ceiling
	})
}

func TestV4HandshakeAndInterleavedEvents(t *testing.T) {
	ctx, opts := fixture(t, func(ctx context.Context, conn *websocket.Conn) error {
		if err := hello(ctx, conn, false); err != nil {
			return err
		}
		sub, err := receive(ctx, conn, "events.subscribe")
		if err != nil {
			return err
		}
		if err := push(ctx, conn, "chat", 1); err != nil {
			return err
		}
		if err := respond(ctx, conn, sub.ID, map[string]any{"events": []string{"chat"}}); err != nil {
			return err
		}
		a, err := receive(ctx, conn, "")
		if err != nil {
			return err
		}
		b, err := receive(ctx, conn, "")
		if err != nil {
			return err
		}
		if a.ID == b.ID || a.Method == b.Method {
			return fmt.Errorf("duplicate requests: %v %v", a, b)
		}
		if err := respond(ctx, conn, b.ID, b.Method); err != nil {
			return err
		}
		if err := push(ctx, conn, "chat", 2); err != nil {
			return err
		}
		if err := respond(ctx, conn, a.ID, a.Method); err != nil {
			return err
		}
		unsub, err := receive(ctx, conn, "events.unsubscribe")
		if err != nil {
			return err
		}
		return respond(ctx, conn, unsub.ID, map[string]any{"events": []string{}})
	})
	c, err := metiqclient.Dial(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	f := c.Features()
	if f.Protocol != 4 || f.Role != "operator" || len(f.Scopes) != 1 || f.Scopes[0] != "operator.read" {
		t.Fatalf("unexpected features: %+v", f)
	}
	sub, err := c.Subscribe(ctx, metiqclient.SubscriptionSpec{Events: []string{"chat"}})
	if err != nil {
		t.Fatal(err)
	}
	calls := make(chan error, 2)
	for _, method := range []string{"first", "second"} {
		go func() {
			raw, err := c.Call(ctx, method, nil)
			if err == nil && string(raw) != fmt.Sprintf("%q", method) {
				err = fmt.Errorf("%s got %s", method, raw)
			}
			calls <- err
		}()
	}
	for range 2 {
		if err := <-calls; err != nil {
			t.Fatal(err)
		}
	}
	for _, want := range []string{"1", "2"} {
		select {
		case ev := <-sub.Events:
			if ev.Name != "chat" || string(ev.Payload) != want {
				t.Fatalf("got %+v, want chat %s", ev, want)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	if err := sub.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestReconnectDoesNotReplayMutation(t *testing.T) {
	var connections atomic.Int32
	firstID := make(chan string, 1)
	ctx, opts := fixture(t, func(ctx context.Context, conn *websocket.Conn) error {
		generation := connections.Add(1)
		if err := hello(ctx, conn, false); err != nil {
			return err
		}
		if generation == 1 {
			mutation, err := receive(ctx, conn, "chat.send")
			if err == nil {
				firstID <- mutation.ID
			}
			return err // peer loses the connection after receiving the mutation
		}
		read, err := receive(ctx, conn, "chat.history")
		if err != nil {
			return err
		} // any replay would be first on the wire
		select {
		case id := <-firstID:
			if id == read.ID {
				return fmt.Errorf("request ID reused: %s", id)
			}
		case <-ctx.Done():
			return ctx.Err()
		}
		return respond(ctx, conn, read.ID, map[string]any{"messages": []string{}})
	})
	old, err := metiqclient.Dial(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	if _, err := old.Call(ctx, "chat.send", nil); !errors.Is(err, metiqclient.ErrIndeterminate) {
		t.Fatalf("mutation outcome: %v", err)
	}
	if state := old.State(); state.Connected || !state.ResyncRequired {
		t.Fatalf("not marked for resync: %+v", state)
	}
	c, err := metiqclient.Dial(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.ChatHistory(ctx, "session", nil); err != nil {
		t.Fatal(err)
	}
	if connections.Load() != 2 {
		t.Fatalf("unexpected generation count: %d", connections.Load())
	}
}

func TestOverflowAndMalformedResponseRequireResync(t *testing.T) {
	for _, mode := range []string{"overflow", "missing ok"} {
		t.Run(mode, func(t *testing.T) {
			ctx, opts := fixture(t, func(ctx context.Context, conn *websocket.Conn) error {
				if err := hello(ctx, conn, false); err != nil {
					return err
				}
				sub, err := receive(ctx, conn, "events.subscribe")
				if err != nil {
					return err
				}
				if err := respond(ctx, conn, sub.ID, map[string]any{"events": []string{"chat"}}); err != nil {
					return err
				}
				call, err := receive(ctx, conn, "status.get")
				if err != nil {
					return err
				}
				if mode == "missing ok" {
					return wsjson.Write(ctx, conn, map[string]string{"type": "res", "id": call.ID})
				}
				if err := push(ctx, conn, "chat", 1); err != nil {
					return err
				}
				return push(ctx, conn, "chat", 2)
			})
			c, err := metiqclient.Dial(ctx, opts)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			sub, err := c.Subscribe(ctx, metiqclient.SubscriptionSpec{Events: []string{"chat"}, BufferSize: 1})
			if err != nil {
				t.Fatal(err)
			}
			want := metiqclient.ErrOverflow
			if mode == "missing ok" {
				want = metiqclient.ErrProtocol
			}
			if _, err := c.Call(ctx, "status.get", nil); !errors.Is(err, metiqclient.ErrIndeterminate) || !errors.Is(err, want) {
				t.Fatalf("unexpected call outcome: %v", err)
			}
			if state := sub.State(); !state.ResyncRequired || !errors.Is(state.Err, want) {
				t.Fatalf("unexpected state: %+v", state)
			}
		})
	}
}
