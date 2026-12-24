package ws

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"metiq/internal/gateway/methods"
	"metiq/internal/gateway/protocol"
)

func TestFIPSPeerNpubGrantsNothing(t *testing.T) {
	const peer = "npub1sjlh2c3x9w7kjsqg2ay080n2lff2uvt325vpan33ke34rn8l5jcqawh57m"
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	disconnected := make(chan ConnectionInfo, 1)
	r, err := Start(ctx, RuntimeOptions{
		ExactMethods: true, Addr: "127.0.0.1:0", Token: "shared", TrustedProxies: []string{"127.0.0.1"},
		Methods:           []string{methods.MethodHealth, methods.MethodSessionsPatch},
		MethodDescriptors: methods.MethodDescriptors([]string{methods.MethodHealth, methods.MethodSessionsPatch}),
		ValidateDeviceToken: func(p protocol.ConnectParams, token string) DeviceTokenDecision {
			if token != "paired" {
				return DeviceTokenDecision{Reason: "not_paired", Code: "DEVICE_AUTH_NOT_PAIRED"}
			}
			return DeviceTokenDecision{OK: true, Role: "operator", Subject: p.Device.ID, Scopes: []string{"operator.read"}}
		},
		HandleRequest: func(ctx context.Context, p protocol.RequestFrame) (any, *protocol.ErrorShape) {
			principal, _ := PrincipalFromContext(ctx)
			return map[string]any{"method": p.Method, "identity": principal.PubKey, "local": LocalConnectionFromContext(ctx)}, nil
		},
		OnDisconnect: func(_ context.Context, info ConnectionInfo) {
			if info.FIPSPeerNpub != "" {
				disconnected <- info
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	fipsCtx, stopFIPS := context.WithCancel(ctx)
	defer stopFIPS()
	srv := httptest.NewUnstartedServer(r.FIPSHandler(func(remote string) string {
		if host, _, _ := net.SplitHostPort(remote); host == "127.0.0.1" {
			return peer
		}
		return ""
	}))
	srv.Config.BaseContext = func(net.Listener) context.Context { return fipsCtx }
	srv.Start()
	defer srv.Close()

	denied := httptest.NewServer(r.FIPSHandler(func(string) string { return "" }))
	defer denied.Close()
	if c, resp, err := websocket.Dial(ctx, strings.Replace(denied.URL, "http", "ws", 1)+"/ws", nil); err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
		if c != nil {
			_ = c.CloseNow()
		}
		t.Fatalf("unlisted peer upgraded: response=%v err=%v", resp, err)
	}

	headers := http.Header{"X-Metiq-Trusted-Auth": {"true"}, "X-Metiq-Proxy-User": {"admin"}, "X-Forwarded-For": {"127.0.0.1"}}
	dial := func(token string, signed bool) (*websocket.Conn, map[string]any, string) {
		conn := dialWSWithHeaders(t, ctx, srv.URL+"/ws", headers)
		t.Cleanup(func() { _ = conn.CloseNow() })
		nonce := readChallengeNonce(t, ctx, conn)
		p := baseNodeConnectParams(nonce)
		p["minProtocol"], p["maxProtocol"] = 4, 4
		p["role"] = "operator"
		p["auth"] = map[string]any{"token": token, "nonce": nonce}
		var id string
		if signed {
			device := signedTestDevice(t, p, "operator", nil, token, nonce)
			p["device"], id = device, device["id"].(string)
		}
		writeConnectCustom(t, ctx, conn, p)
		return conn, readUntilResponse(t, ctx, conn), id
	}
	for _, tc := range []struct {
		token  string
		signed bool
	}{
		{"", false}, {"shared", true}, {"unpaired", true},
	} {
		if _, reply, _ := dial(tc.token, tc.signed); reply["ok"] != false {
			t.Fatalf("unpaired connect admitted: %#v", reply)
		}
	}
	conn, reply, id := dial("paired", true)
	if reply["ok"] != true {
		t.Fatalf("paired connect: %#v", reply)
	}
	call := func(c *websocket.Conn, method string) map[string]any {
		writeJSON(t, ctx, c, map[string]any{"type": "req", "id": "call", "method": method, "params": map[string]any{}})
		return readUntilResponse(t, ctx, c)
	}
	allowed := call(conn, methods.MethodHealth)
	payload, _ := allowed["payload"].(map[string]any)
	if allowed["ok"] != true || payload["local"] != false || payload["identity"] != id {
		t.Fatalf("FIPS altered gateway principal: %#v", allowed)
	}
	if denied := call(conn, methods.MethodSessionsPatch); denied["ok"] != false {
		t.Fatalf("scope escalation: %#v", denied)
	}

	local := dialWS(t, ctx, "http://"+r.Addr()+"/ws")
	defer local.CloseNow()
	writeConnect(t, ctx, local, "shared", readChallengeNonce(t, ctx, local))
	if reply := readUntilResponse(t, ctx, local); reply["ok"] != true {
		t.Fatalf("local auth: %#v", reply)
	}
	stopFIPS()
	select {
	case info := <-disconnected:
		if info.FIPSPeerNpub != peer || info.Principal.PubKey != id {
			t.Fatalf("disconnect metadata: %#v", info)
		}
	case <-ctx.Done():
		t.Fatal("FIPS connection did not disconnect")
	}
	if reply := call(local, methods.MethodHealth); reply["ok"] != true {
		t.Fatalf("local connection affected by FIPS shutdown: %#v", reply)
	}
}
