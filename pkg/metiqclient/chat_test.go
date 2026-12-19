package metiqclient_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/coder/websocket"

	"metiq/pkg/metiqclient"
)

func TestCancelWaiterKeepsConnection(t *testing.T) {
	received := make(chan struct{})
	ctx, opts := fixture(t, func(ctx context.Context, conn *websocket.Conn) error {
		if err := hello(ctx, conn, false); err != nil {
			return err
		}
		late, err := receive(ctx, conn, "chat.send")
		if err != nil {
			return err
		}
		close(received)
		next, err := receive(ctx, conn, "chat.history")
		if err != nil {
			return err
		}
		if err := respond(ctx, conn, late.ID, "late"); err != nil {
			return err
		}
		return respond(ctx, conn, next.ID, "next")
	})
	c, err := metiqclient.Dial(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	callCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	result := make(chan error, 1)
	go func() { _, err := c.Call(callCtx, "chat.send", nil); result <- err }()
	select {
	case <-received:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	cancel()
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Fatalf("unexpected cancel outcome: %v", err)
	}
	if raw, err := c.Call(ctx, "chat.history", nil); err != nil || string(raw) != `"next"` {
		t.Fatalf("next call: %s %v", raw, err)
	}
}

func TestChatHistoryReconciliation(t *testing.T) {
	for _, delta := range []bool{false, true} {
		t.Run(fmt.Sprintf("advertised=%t", delta), func(t *testing.T) {
			ctx, opts := fixture(t, func(ctx context.Context, conn *websocket.Conn) error {
				if err := hello(ctx, conn, delta); err != nil {
					return err
				}
				sub, err := receive(ctx, conn, "events.subscribe")
				if err != nil {
					return err
				}
				if err := respond(ctx, conn, sub.ID, map[string]any{"events": []string{"chat"}}); err != nil {
					return err
				}
				request, err := receive(ctx, conn, "chat.history")
				if err != nil {
					return err
				}
				var p map[string]json.RawMessage
				if err := json.Unmarshal(request.Params, &p); err != nil {
					return err
				}
				if string(p["sessionKey"]) != `"session"` {
					return fmt.Errorf("wrong session: %s", request.Params)
				}
				if !delta {
					if len(p) != 1 {
						return fmt.Errorf("unexpected delta params: %s", request.Params)
					}
					return respond(ctx, conn, request.ID, map[string]any{"entries": []string{"snapshot"}})
				}
				if string(p["cursor"]) != `"old"` || string(p["knownState"]) != `{"commands":"rev"}` {
					return fmt.Errorf("wrong delta params: %s", request.Params)
				}
				return respond(ctx, conn, request.ID, map[string]any{"kind": "delta", "deltaCursor": "new", "messages": []string{"append"}, "pendingInputs": []string{}, "inFlightRun": nil, "activity": map[string]any{}})
			})
			c, err := metiqclient.Dial(ctx, opts)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			if _, err := c.Subscribe(ctx, metiqclient.SubscriptionSpec{Events: []string{"chat"}}); err != nil {
				t.Fatal(err)
			}
			h, err := c.ChatHistory(ctx, "session", &metiqclient.ChatHistory{SessionKey: "session", DeltaCursor: "old", StateRevision: json.RawMessage(`{"commands":"rev"}`)})
			if err != nil {
				t.Fatal(err)
			}
			if (h.Kind == "delta") != delta || len(h.Messages) != 1 || (delta && (h.DeltaCursor != "new" || h.PendingInputs == nil || h.InFlightRun == nil || h.Activity == nil)) {
				t.Fatalf("unexpected history: %+v", h)
			}
		})
	}
}

func TestChatPreview(t *testing.T) {
	decode := func(fields string) metiqclient.ChatEvent {
		t.Helper()
		e, err := metiqclient.DecodeChatEvent(metiqclient.Event{Name: "chat", Payload: json.RawMessage(`{"sessionKey":"s","runId":"r",` + fields + `}`)})
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	var p metiqclient.ChatPreview
	status := decode(`"state":"status","seq":0,"phase":"retrying","attempt":2`)
	if status.Phase != "retrying" || status.Attempt == nil || *status.Attempt != 2 || !p.Apply(status) {
		t.Fatalf("status: %+v", status)
	}
	if !p.Apply(decode(`"state":"delta","seq":2,"deltaText":"old"`)) || !p.Apply(decode(`"state":"delta","seq":5,"replace":true,"deltaText":"new"`)) || p.Text != "new" || p.Apply(status) {
		t.Fatalf("preview: %+v", p)
	}
	interrupted := p
	interrupted.Interrupt()
	final := decode(`"state":"final","seq":6,"yielded":true`)
	if !interrupted.Interrupted || interrupted.Apply(final) || interrupted.Terminal {
		t.Fatalf("interrupted: %+v", interrupted)
	}
	if final.Yielded == nil || !*final.Yielded || !p.Apply(final) {
		t.Fatalf("final: %+v", final)
	}
	aborted := decode(`"state":"aborted","seq":7,"localModelMayStillBeFinishing":true`)
	if aborted.LocalModelMayStillBeFinishing == nil || !*aborted.LocalModelMayStillBeFinishing || p.Apply(aborted) || p.Last.State != "final" {
		t.Fatalf("first terminal was not retained: %+v", p)
	}
	failed := decode(`"state":"error","seq":8,"errorKind":"provider"`)
	if failed.ErrorKind != "provider" || failed.Yielded != nil {
		t.Fatalf("error: %+v", failed)
	}
}

func TestChatStatusNestedRetry(t *testing.T) {
	event := metiqclient.Event{Name: "chat", Payload: json.RawMessage(`{"sessionKey":"s","runId":"r","state":"status","phase":"starting_model","retry":{"attempt":2,"maxAttempts":3,"reason":"rate_limit","retryAt":10}}`)}
	got, err := metiqclient.DecodeChatEvent(event)
	if err != nil || got.Attempt == nil || *got.Attempt != 2 || got.MaxAttempts == nil || *got.MaxAttempts != 3 || got.Reason != "rate_limit" || got.RetryAt == nil || *got.RetryAt != 10 {
		t.Fatalf("retry=%+v err=%v", got, err)
	}
}
