package ws

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/coder/websocket"
	"metiq/internal/gateway/methods"
	"metiq/internal/gateway/protocol"
)

func TestScopeUpgradeObservationCancelsOnDisconnect(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	started := make(chan struct{})
	ended := make(chan error, 1)
	names := []string{methods.MethodDeviceScopesWaitUpgrade, methods.MethodChatHistory}
	r := &Runtime{
		opts: RuntimeOptions{Token: "secret", Version: "test", HandshakeTTL: time.Second, MaxPayloadSize: 1 << 20, Methods: names, ChatHistoryDelta: true,
			HandleRequest: func(ctx context.Context, req protocol.RequestFrame) (any, *protocol.ErrorShape) {
				if req.Method == methods.MethodDeviceScopesWaitUpgrade {
					close(started)
					<-ctx.Done()
					ended <- ctx.Err()
				}
				return nil, nil
			},
		},
		methodDescriptors: map[string]protocol.MethodDescriptor{
			methods.MethodDeviceScopesWaitUpgrade: methods.MethodDescriptor(methods.MethodDeviceScopesWaitUpgrade),
			methods.MethodChatHistory:             methods.MethodDescriptor(methods.MethodChatHistory),
		},
		clients: map[string]*client{}, rateState: map[string]rateWindow{},
	}
	srv := httptest.NewServer(http.HandlerFunc(r.handleWS))
	defer srv.Close()
	conn := dialWS(t, ctx, srv.URL)
	defer conn.CloseNow()
	writeConnect(t, ctx, conn, "secret", readChallengeNonce(t, ctx, conn))
	hello := readUntilResponse(t, ctx, conn)
	if hello["ok"] != true || hello["payload"].(map[string]any)["features"].(map[string]any)["chatHistoryDelta"] != true {
		t.Fatalf("unexpected hello: %#v", hello)
	}
	writeJSON(t, ctx, conn, map[string]any{"type": "req", "id": "wait", "method": methods.MethodDeviceScopesWaitUpgrade, "params": map[string]any{"requestId": "fixture"}})
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("observation never started")
	}
	writeJSON(t, ctx, conn, map[string]any{"type": "req", "id": "history", "method": methods.MethodChatHistory})
	response := readUntilResponse(t, ctx, conn)
	if response["id"] != "history" || response["ok"] != true {
		t.Fatalf("wait blocked another request: %#v", response)
	}
	if err := conn.Close(websocket.StatusNormalClosure, "done"); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-ended:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("observation survived disconnect")
	}
}
