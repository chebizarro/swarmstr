package main

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"metiq/internal/gateway/methods"
	"metiq/internal/gateway/protocol"
	"metiq/internal/gateway/ws"
)

func TestMemorySyncPairingCLI(t *testing.T) {
	for _, tc := range []struct {
		args    []string
		method  string
		params  map[string]string
		compare bool
	}{
		{[]string{"connect", "--bunker", "bunker://fixture"}, methods.MethodMemorySyncConnectStart, map[string]string{"signerUri": "bunker://fixture"}, false},
		{[]string{"connect"}, methods.MethodMemorySyncConnectStart, nil, false},
		{[]string{"pair"}, methods.MethodMemorySyncPairStart, nil, true},
		{[]string{"pair", "--accept", "nostrpair://fixture"}, methods.MethodMemorySyncPairAccept, map[string]string{"uri": "nostrpair://fixture"}, true},
		{[]string{"disconnect"}, methods.MethodMemorySyncDisconnect, nil, false},
		{[]string{"devices"}, methods.MethodMemorySyncDevicesList, nil, false},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			const token = "fixture-gateway-bearer-token"
			const pass = "fixture hidden passphrase"
			input, writer, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer input.Close()
			_, _ = writer.WriteString("yes\n" + pass + "\n")
			_ = writer.Close()
			before := os.Stdin
			os.Stdin = input
			defer func() { os.Stdin = before }()
			calls := make(chan protocol.RequestFrame, 2)
			rt, err := ws.Start(t.Context(), ws.RuntimeOptions{
				Addr: "127.0.0.1:0", Token: token, Methods: methods.WithMemoryPairingMethods(nil), Events: ws.PushEvents(false, true),
				HandleRequest: func(ctx context.Context, req protocol.RequestFrame) (any, *protocol.ErrorShape) {
					calls <- req
					emit := ws.MemoryPairingEmitter(ctx)
					result := map[string]any{}
					if tc.method == methods.MethodMemorySyncConnectStart {
						result["connectId"] = "test-id"
						if tc.params == nil {
							result["uri"] = "nostrconnect://fixture"
						}
					}
					if tc.compare {
						result["pairingId"] = "test-id"
					}
					event := methods.MemorySyncPairingEvent{ID: "test-id", Kind: "pair", State: "complete", Relays: []string{"wss://relay.example"}}
					switch req.Method {
					case methods.MethodMemorySyncPairStart, methods.MethodMemorySyncPairAccept:
						event.State, event.Code = "compare", "123456"
					case methods.MethodMemorySyncConnectStart:
						event.Kind = "connect"
					case methods.MethodMemorySyncDisconnect, methods.MethodMemorySyncDevicesList:
						return result, nil
					}
					if !emit(event) {
						t.Error("could not deliver fixture event")
					}
					return result, nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer rt.Shutdown(context.Background())
			args := append([]string{"sync"}, tc.args...)
			args = append(args, "--ws-url", "ws://"+rt.Addr()+"/ws", "--token", token)
			out, err := captureStdout(t, func() error { return runMemory(args) })
			if err != nil || strings.Contains(out, pass) {
				t.Fatalf("command failed or exposed a secret: %v", err)
			}
			req := <-calls
			if req.Method != tc.method {
				t.Fatalf("command called %s", req.Method)
			}
			var fields map[string]string
			if err := json.Unmarshal(req.Params, &fields); err != nil {
				t.Fatal(err)
			}
			for k, v := range tc.params {
				if fields[k] != v {
					t.Fatalf("wrong field %s", k)
				}
			}
			if tc.compare {
				req = <-calls
				if req.Method != methods.MethodMemorySyncPairConfirm {
					t.Fatalf("confirmation called %s", req.Method)
				}
				confirm, err := methods.DecodeMemoryPairingParams(req.Method, req.Params)
				if err != nil || !confirm.Matches || confirm.Passphrase != pass {
					t.Fatal("failed to send confirmation")
				}
			}
		})
	}
}
