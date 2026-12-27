package relaychat_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	nostr "fiatjaf.com/nostr"
	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	runtime "metiq/internal/nostr/runtime"
	"metiq/internal/testutil"
)

const clientKey = "79be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798"

type relayScript struct {
	ctx  context.Context
	conn *websocket.Conn
}

func (r relayScript) write(frame ...any) error { return wsjson.Write(r.ctx, r.conn, frame) }

func (r relayScript) read(want string) ([]json.RawMessage, error) {
	var frame []json.RawMessage
	if err := wsjson.Read(r.ctx, r.conn, &frame); err != nil {
		return nil, err
	}
	if len(frame) < 2 || string(frame[0]) != `"`+want+`"` {
		return nil, fmt.Errorf("want %s, got %s", want, frame)
	}
	return frame, nil
}

func (r relayScript) auth(url, pub, challenge string, ok bool) error {
	if err := r.write("AUTH", challenge); err != nil {
		return err
	}
	f, err := r.read("AUTH") // Any REQ/EVENT before the matching OK fails the script.
	if err != nil {
		return err
	}
	var ev nostr.Event
	if len(f) != 2 || json.Unmarshal(f[1], &ev) != nil || ev.Kind != 22242 || ev.PubKey.Hex() != pub ||
		!ev.CheckID() || !ev.VerifySignature() || len(ev.Tags) != 2 ||
		!tagged(ev.Tags, "relay", url) || !tagged(ev.Tags, "challenge", challenge) {
		return errors.New("invalid challenge-bound AUTH")
	}
	if err = r.write("OK", strings.Repeat("a", 64), true, "unrelated ACK"); err != nil {
		return err
	}
	return r.write("OK", ev.ID.Hex(), ok, "restricted: second socket denied")
}

func tagged(tags nostr.Tags, name, val string) bool {
	for _, tag := range tags {
		if len(tag) == 2 && tag[0] == name && tag[1] == val {
			return true
		}
	}
	return false
}

func (r relayScript) requireClose() error {
	_, _, err := r.conn.Read(r.ctx)
	if websocket.CloseStatus(err) == websocket.StatusNormalClosure {
		return nil
	}
	return fmt.Errorf("expected client websocket close, got %v", err)
}

func (r relayScript) req(kind int, filterKey, filterValue string, limit int) (string, error) {
	f, err := r.read("REQ")
	if err != nil {
		return "", err
	}
	var id string
	var spec map[string]json.RawMessage
	if len(f) != 3 || json.Unmarshal(f[1], &id) != nil || id == "" || json.Unmarshal(f[2], &spec) != nil {
		return "", errors.New("invalid REQ shape")
	}
	if string(spec["kinds"]) != fmt.Sprintf("[%d]", kind) || string(spec["limit"]) != fmt.Sprint(limit) ||
		string(spec[filterKey]) != fmt.Sprintf("[%q]", filterValue) {
		return "", fmt.Errorf("unscoped REQ: %s", f[2])
	}
	if kind == 1059 {
		var since int64
		now := time.Now().Unix()
		if len(spec) != 4 || json.Unmarshal(spec["since"], &since) != nil || since < now-72*3600-5 || since > now-72*3600 {
			return "", fmt.Errorf("invalid history boundary: %s", f[2])
		}
	} else if len(spec) != 3 {
		return "", fmt.Errorf("invalid discovery filter: %s", f[2])
	}
	return id, nil
}

func (r relayScript) closeSub(id string) error {
	f, err := r.read("CLOSE")
	if err == nil && (len(f) != 2 || string(f[1]) != fmt.Sprintf("%q", id)) {
		return fmt.Errorf("invalid CLOSE: %s", f)
	}
	return err
}

func TestRemoteChatNativeLoopback(t *testing.T) {
	fixture := os.Getenv("METIQ_RELAY_CHAT_FIXTURE")
	if fixture == "" {
		t.Skip("Meson supplies the native fixture executable")
	}
	for _, mode := range []string{"exchange", "cleanup", "reconnect", "ineligible"} {
		t.Run(mode, func(t *testing.T) { runNative(t, fixture, mode) })
	}
}

func runNative(t *testing.T, fixture, mode string) {
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second) // failure watchdog only
	defer cancel()
	daemon := testutil.NewTestKeyPair(t)
	outsider := testutil.NewTestKeyPair(t)
	client, err := nostr.PubKeyFromHex(clientKey)
	if err != nil {
		t.Fatal(err)
	}
	transport := runtime.RemoteChatTransport{PubKey: daemon.PublicKey, Keyer: daemon.Keyer}
	input := make(chan nostr.Event, 1)
	ingress := make(chan nostr.Event, 1)
	var connections atomic.Int32
	// httptest.Server.Close does not wait for hijacked (websocket) handlers,
	// so track them: native handlers must finish (client close observed)
	// before the result is judged, and every handler before the test returns.
	var handlers, nativeHandlers sync.WaitGroup
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		handlers.Add(1)
		defer handlers.Done()
		url := "ws://" + req.Host
		if req.Header.Get("Accept") == "application/nostr+json" {
			w.Header().Set("Content-Type", "application/nostr+json")
			_, _ = fmt.Fprint(w, `{"supported_nips":[42,59],"limitation":{"auth_required":true,"payment_required":`+fmt.Sprint(mode == "ineligible")+`}}`)
			return
		}
		daemonPath := req.URL.Path == "/daemon"
		if !daemonPath {
			nativeHandlers.Add(1)
			defer nativeHandlers.Done()
		}
		conn, err := websocket.Accept(w, req, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.CloseNow()
		r := relayScript{ctx, conn}
		if daemonPath {
			err = serveGoFixture(r, url+"/daemon", daemon.PublicKey.Hex(), ingress)
			if ctx.Err() != nil {
				err = nil // daemon relay is torn down by cancel at test end
			}
		} else {
			n := connections.Add(1)
			err = serveNative(r, url, n, mode, transport, outsider.Keyer, outsider.PublicKey, client, input, ingress)
		}
		if err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	defer handlers.Wait()
	stopped := make(chan struct{})
	if mode == "exchange" {
		go func() {
			defer close(stopped)
			transport.ServeRelay(ctx, "ws"+strings.TrimPrefix(server.URL, "http")+"/daemon", func(ctx context.Context, ev nostr.Event) error {
				select {
				case input <- ev:
				case <-ctx.Done():
				}
				return nil
			})
		}()
	} else {
		close(stopped)
	}
	defer func() { cancel(); <-stopped }()
	cmd := exec.CommandContext(ctx, fixture, mode, "ws"+strings.TrimPrefix(server.URL, "http"), daemon.PublicKey.Hex())
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("native client: %v\n%s", err, output)
	}
	nativeHandlers.Wait()
	want := int32(1)
	if mode == "reconnect" {
		want = 2
	} else if mode == "ineligible" {
		want = 0
	}
	if got := connections.Load(); got != want {
		t.Fatalf("native connections=%d, want %d", got, want)
	}
}

func serveGoFixture(r relayScript, url, pub string, ingress <-chan nostr.Event) error {
	if err := r.auth(url, pub, "go-challenge", true); err != nil {
		return err
	}
	sub, err := r.req(1059, "#p", pub, 256)
	if err != nil {
		return err
	}
	if err = r.write("EOSE", sub); err != nil {
		return err
	}
	select {
	case ev := <-ingress:
		if err = r.write("EVENT", sub, ev); err != nil {
			return err
		}
	case <-r.ctx.Done():
		return r.ctx.Err()
	}
	// The daemon owns the listener; keep the relay open until it shuts down.
	_, _, err = r.conn.Read(r.ctx)
	if r.ctx.Err() != nil || websocket.CloseStatus(err) != -1 {
		return nil
	}
	return fmt.Errorf("daemon listener ended unexpectedly: %v", err)
}

func serveNative(r relayScript, url string, n int32, mode string, daemon runtime.RemoteChatTransport,
	outsider nostr.Keyer, outsiderKey nostr.PubKey, client nostr.PubKey, input <-chan nostr.Event, ingress chan<- nostr.Event) error {
	if n == 2 && mode == "reconnect" {
		if err := r.auth(url, clientKey, "second-connection", false); err != nil {
			return err
		}
		return r.requireClose()
	}
	if n != 1 {
		return fmt.Errorf("unexpected native connection %d", n)
	}
	if err := r.auth(url, clientKey, "native-challenge", true); err != nil {
		return err
	}
	discovery, err := r.req(10002, "authors", daemon.PubKey.Hex(), 1)
	if err != nil {
		return err
	}
	list := nostr.Event{Kind: 10002, CreatedAt: nostr.Now(), Tags: nostr.Tags{{"r", url, "read"}}}
	if err = daemon.Keyer.SignEvent(r.ctx, &list); err != nil {
		return err
	}
	if err = r.write("EVENT", discovery, list); err != nil {
		return err
	}
	if err = r.write("EOSE", discovery); err != nil {
		return err
	}
	if err = r.closeSub(discovery); err != nil {
		return err
	}
	sub, err := r.req(1059, "#p", clientKey, 256)
	if err != nil {
		return err
	}
	switch mode {
	case "cleanup":
		f, err := r.read("EVENT")
		if err != nil {
			return err
		}
		var ev nostr.Event
		if len(f) != 2 || json.Unmarshal(f[1], &ev) != nil || !ev.CheckID() || !ev.VerifySignature() {
			return errors.New("invalid EVENT before cleanup")
		}
		if err = r.write("OK", ev.ID.Hex(), true, "stored: relay only"); err != nil {
			return err
		}
		if err = r.write("EOSE", sub); err != nil {
			return err
		}
		if err = r.closeSub(sub); err != nil {
			return err
		}
		return r.requireClose()
	case "reconnect":
		if err = r.write("CLOSED", sub, "rate-limited: reconnect fixture", "extended parameter"); err != nil {
			return err
		}
		return r.requireClose()
	case "exchange":
		return exchange(r, sub, daemon, outsider, outsiderKey, client, input, ingress)
	default:
		return fmt.Errorf("websocket opened unexpectedly in %s", mode)
	}
}

func exchange(r relayScript, sub string, daemon runtime.RemoteChatTransport, outsider nostr.Keyer, outsiderKey, client nostr.PubKey,
	input <-chan nostr.Event, ingress chan<- nostr.Event) error {
	f, err := r.read("EVENT")
	if err != nil {
		return err
	}
	var outer nostr.Event
	if len(f) != 2 || json.Unmarshal(f[1], &outer) != nil || outer.Kind != 1059 || !outer.CheckID() || !outer.VerifySignature() ||
		!tagged(outer.Tags, "p", daemon.PubKey.Hex()) || len(outer.Tags) != 1 || outer.PubKey == client {
		return errors.New("invalid C gift wrap")
	}
	if err = r.write("OK", outer.ID.Hex(), false, "rate-limited: fixture rejects the ACK"); err != nil {
		return err
	}
	select {
	case ingress <- outer:
	case <-r.ctx.Done():
		return r.ctx.Err()
	}
	var in runtime.RemoteChatInput
	select {
	case ev := <-input:
		in, err = runtime.DecodeRemoteChatInput(ev.Content)
		if err != nil || ev.PubKey != client || in.Session != "session-a" || in.Text != `hello "Go" ☃` {
			return fmt.Errorf("Go did not authenticate expected native input: %v, %+v", err, in)
		}
	case <-r.ctx.Done():
		return r.ctx.Err()
	}
	wrap := func(transport runtime.RemoteChatTransport, runID string, seq uint64, state, text string) (nostr.Event, error) {
		return transport.WrapRun(r.ctx, client, runtime.RemoteChatRun{Version: 1, MessageID: in.MessageID,
			Session: in.Session, RunID: runID, Sequence: seq, State: state, Text: text})
	}
	send := func(transport runtime.RemoteChatTransport, runID string, seq uint64, state, text string) error {
		e, err := wrap(transport, runID, seq, state, text)
		if err != nil {
			return err
		}
		return r.write("EVENT", sub, e)
	}
	if err = send(daemon, "fixture-run", 1, "status", ""); err != nil {
		return err
	}
	if err = r.write("EOSE", sub); err != nil {
		return err
	}
	forge := runtime.RemoteChatTransport{Keyer: outsider, PubKey: outsiderKey}
	if err = send(forge, "fixture-run", 8, "final", "wrong signer"); err != nil {
		return err
	}
	delta, err := wrap(daemon, "fixture-run", 4, "delta", "draft")
	if err != nil {
		return err
	}
	for range 2 {
		if err = r.write("EVENT", sub, delta); err != nil {
			return err
		}
	}
	if err = send(daemon, "fixture-run", 4, "delta", "draft"); err != nil {
		return err
	}
	if err = send(daemon, "other-run", 7, "final", "wrong run"); err != nil {
		return err
	}
	if err = send(daemon, "fixture-run", 3, "final", "hello back"); err != nil {
		return err
	}
	if err = send(daemon, "fixture-run", 5, "delta", "must not reopen"); err != nil {
		return err
	}
	if err = r.write("CLOSED", sub, "restricted: policy fixture: preserve suffix"); err != nil {
		return err
	}
	return r.requireClose()
}
