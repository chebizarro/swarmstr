package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/nip44"
	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"metiq/internal/config"
	"metiq/internal/gateway/methods"
	"metiq/internal/gateway/protocol"
	"metiq/internal/gateway/ws"
	"metiq/internal/memory"
	"metiq/internal/nostr/nip46"
	"metiq/internal/nostr/nipab"
	"metiq/internal/nostr/nipae"
	"metiq/internal/secrets"
	"metiq/internal/store/state"
)

const pairTestPerms = "sign_event:30174,sign_event:78,sign_event:5,sign_event:22242,nip44_encrypt,nip44_decrypt,nip44_derive:agent-memory/v1/d-tag"

type pairTestPeer struct {
	sock *websocket.Conn
	sub  map[string][]nostr.Filter
}
type pairTestRelay struct {
	mu        sync.Mutex
	ctx       context.Context
	peers     map[*pairTestPeer]struct{}
	history   []nostr.Event
	published chan nostr.Event
	signer    func(nostr.Event) []nostr.Event
	url       string
}

func startPairTestRelay(t *testing.T, ctx context.Context) *pairTestRelay {
	t.Helper()
	r := &pairTestRelay{ctx: ctx, peers: map[*pairTestPeer]struct{}{}, published: make(chan nostr.Event, 64)}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Header.Get("Upgrade") == "" {
			w.Header().Set("Content-Type", "application/nostr+json")
			fmt.Fprint(w, `{"supported_nips":[11,42,70],"limitation":{"max_limit":100}}`)
			return
		}
		sock, err := websocket.Accept(w, req, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer sock.CloseNow()
		peer := &pairTestPeer{sock: sock, sub: map[string][]nostr.Filter{}}
		r.mu.Lock()
		r.peers[peer] = struct{}{}
		r.mu.Unlock()
		defer func() { r.mu.Lock(); delete(r.peers, peer); r.mu.Unlock() }()
		if wsjson.Write(ctx, sock, []any{"AUTH", "fixture challenge"}) != nil {
			return
		}
		var authed nostr.PubKey
		for ctx.Err() == nil {
			f, err := syncTestFrame(ctx, sock, "")
			if err != nil {
				return
			}
			r.mu.Lock()
			stay := func() bool {
				defer r.mu.Unlock()
				switch string(f[0]) {
				case `"AUTH"`:
					var e nostr.Event
					if json.Unmarshal(f[1], &e) != nil || e.Kind != nostr.KindClientAuthentication || !e.CheckID() || !e.VerifySignature() {
						t.Error("invalid pairing relay AUTH")
						return false
					}
					authed = e.PubKey
					return wsjson.Write(ctx, sock, []any{"OK", e.ID, true, ""}) == nil
				case `"REQ"`:
					var id string
					if json.Unmarshal(f[1], &id) != nil {
						t.Error("invalid REQ")
						return false
					}
					if authed == nostr.ZeroPK {
						return wsjson.Write(ctx, sock, []any{"CLOSED", id, "auth-required: authenticate first"}) == nil
					}
					var filters, historyFilters []nostr.Filter
					for _, b := range f[2:] {
						var filter nostr.Filter
						if json.Unmarshal(b, &filter) != nil {
							t.Error("bad relay filter")
							return false
						}
						filters = append(filters, filter)
						var limit struct{ Limit *int }
						_ = json.Unmarshal(b, &limit)
						if limit.Limit == nil || *limit.Limit > 0 {
							historyFilters = append(historyFilters, filter)
						}
					}
					peer.sub[id] = filters
					for _, e := range r.history {
						if slices.ContainsFunc(historyFilters, func(f nostr.Filter) bool { return f.Matches(e) }) &&
							wsjson.Write(ctx, sock, []any{"EVENT", id, e}) != nil {
							return false
						}
					}
					return wsjson.Write(ctx, sock, []any{"EOSE", id}) == nil
				case `"CLOSE"`:
					var id string
					_ = json.Unmarshal(f[1], &id)
					delete(peer.sub, id)
					return true
				case `"EVENT"`:
					var e nostr.Event
					if json.Unmarshal(f[1], &e) != nil || !e.CheckID() || !e.VerifySignature() {
						t.Error("invalid relay EVENT")
						return false
					}
					if authed != e.PubKey {
						return wsjson.Write(ctx, sock, []any{"OK", e.ID, false, "auth-required: event author"}) == nil
					}
					if wsjson.Write(ctx, sock, []any{"OK", e.ID, true, ""}) != nil {
						return false
					}
					if e.Kind != nipab.Kind && e.Kind != nip46.Kind {
						r.history = append(r.history, e)
						select {
						case r.published <- e:
						default:
						}
					}
					r.publishLocked(e)
					if r.signer != nil && e.Kind == nip46.Kind {
						for _, reply := range r.signer(e) {
							r.publishLocked(reply)
						}
					}
					return true
				default:
					t.Errorf("unexpected relay frame %s", f[0])
					return false
				}
			}()
			if !stay {
				return
			}
		}
	}))
	r.url = "ws" + strings.TrimPrefix(server.URL, "http")
	t.Cleanup(server.Close)
	return r
}
func (r *pairTestRelay) publish(e nostr.Event) { r.mu.Lock(); defer r.mu.Unlock(); r.publishLocked(e) }
func (r *pairTestRelay) publishLocked(e nostr.Event) {
	for peer := range r.peers {
		for id, fs := range peer.sub {
			if slices.ContainsFunc(fs, func(f nostr.Filter) bool { return f.Matches(e) }) {
				_ = wsjson.Write(r.ctx, peer.sock, []any{"EVENT", id, e})
			}
		}
	}
}

type pairTestProfile struct {
	state   *runtimeConfigStore
	service *memorySyncService
	store   *memory.SQLiteBackend
	rt      *ws.Runtime
}

func newPairTestProfile(t *testing.T, ctx context.Context, key nostr.SecretKey, owner nostr.PubKey, replication string, enabled bool) pairTestProfile {
	t.Helper()
	store, _, _, _ := syncTestStore(t, key, owner)
	vault := secrets.NewStore([]string{filepath.Join(t.TempDir(), "unused.env")})
	vault.SetBackend(&gatewayProtectedBackend{})
	ns, err := vault.OpenProtectedJSONNamespace(memoryPairingNamespace)
	if err != nil {
		t.Fatal(err)
	}
	local := newRuntimeConfigStore(state.ConfigDoc{Extra: map[string]any{"memory": map[string]any{"graph_sync": map[string]any{"enabled": enabled, "relays": []string{replication}}}}})
	var cfgMu sync.Mutex
	pair := &memoryPairing{vault: ns, commit: func(ctx context.Context, build func(state.ConfigDoc) (state.ConfigDoc, error)) error {
		cfgMu.Lock()
		defer cfgMu.Unlock()
		next, err := build(local.Get())
		if err == nil {
			local.Set(next)
		}
		return err
	}}
	svc := startDaemonMemorySync(ctx, memory.NewHybridIndex(nil, store), config.BootstrapConfig{PrivateKey: key.Hex()}, nil, key.Public(), owner, local, nil, pair)
	t.Cleanup(svc.close)
	gw, err := ws.Start(ctx, ws.RuntimeOptions{Addr: "127.0.0.1:0", TrustedProxies: []string{"127.0.0.1"},
		Events: ws.PushEvents(false, pair.ready()), Methods: methods.WithMemoryPairingMethods(nil),
		HandleRequest: memorySyncGateway(svc, false, func(context.Context, protocol.RequestFrame) (any, *protocol.ErrorShape) { return []string{}, nil }),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = gw.Shutdown(context.Background()) })
	return pairTestProfile{local, svc, store, gw}
}

type pairTestSocket struct {
	t        *testing.T
	ctx      context.Context
	sock     *websocket.Conn
	event    []methods.MemorySyncPairingEvent
	captured [][]byte
}

func newPairTestSocket(t *testing.T, ctx context.Context, p pairTestProfile, scopes ...string) *pairTestSocket {
	t.Helper()
	headers := http.Header{"X-Metiq-Trusted-Auth": {"true"}, "X-Metiq-Proxy-User": {"pair-operator"}}
	sock, _, err := websocket.Dial(ctx, "ws://"+p.rt.Addr()+"/ws", &websocket.DialOptions{HTTPHeader: headers})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sock.CloseNow() })
	c := &pairTestSocket{t: t, ctx: ctx, sock: sock}
	var challenge struct{ Payload struct{ Nonce string } }
	if err := wsjson.Read(ctx, sock, &challenge); err != nil {
		t.Fatal(err)
	}
	res := c.call("connect", map[string]any{"minProtocol": 4, "maxProtocol": 4, "client": map[string]string{"id": "metiq-cli", "mode": "local", "version": "fixture", "platform": "test"}, "role": "operator", "scopes": scopes, "auth": map[string]string{"nonce": challenge.Payload.Nonce}})
	if !res.OK {
		t.Fatalf("hello: %+v", res.Error)
	}
	return c
}
func (c *pairTestSocket) read() (protocol.ResponseFrame, *methods.MemorySyncPairingEvent) {
	c.t.Helper()
	_, raw, err := c.sock.Read(c.ctx)
	if err != nil {
		c.t.Fatal(err)
	}
	c.captured = append(c.captured, raw)
	x, err := protocol.ParseGatewayFrame(raw)
	if err != nil {
		c.t.Fatal(err)
	}
	switch f := x.(type) {
	case protocol.ResponseFrame:
		return f, nil
	case protocol.EventFrame:
		if f.Event == ws.EventMemorySyncPairing {
			var e methods.MemorySyncPairingEvent
			if err := json.Unmarshal(f.Payload, &e); err != nil {
				c.t.Fatal(err)
			}
			return protocol.ResponseFrame{}, &e
		}
	}
	return protocol.ResponseFrame{}, nil
}
func (c *pairTestSocket) call(method string, params any) protocol.ResponseFrame {
	c.t.Helper()
	if err := wsjson.Write(c.ctx, c.sock, map[string]any{"type": "req", "id": "request", "method": method, "params": params}); err != nil {
		c.t.Fatal(err)
	}
	for {
		r, e := c.read()
		if e != nil {
			c.event = append(c.event, *e)
		}
		if r.ID == "request" {
			return r
		}
	}
}
func pairDecode[T any](t *testing.T, f protocol.ResponseFrame) T {
	t.Helper()
	var v T
	if !f.OK {
		t.Fatalf("request failed: %+v", f.Error)
	}
	if json.Unmarshal(f.Payload, &v) != nil {
		t.Fatalf("invalid reply %s", f.Payload)
	}
	return v
}
func (c *pairTestSocket) until(id, state string) methods.MemorySyncPairingEvent {
	c.t.Helper()
	for {
		if len(c.event) == 0 {
			_, e := c.read()
			if e == nil {
				continue
			}
			c.event = append(c.event, *e)
		}
		e := c.event[0]
		c.event = c.event[1:]
		if e.ID != id {
			continue
		}
		if e.State == state {
			return e
		}
		if e.State == "failed" || e.State == "complete" {
			c.t.Fatalf("unexpected state %+v; wanted %s", e, state)
		}
	}
}

type pairLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *pairLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}
func (b *pairLogBuffer) contains(p string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.Contains(b.buf.String(), p)
}

func observePairHead(t *testing.T, p pairTestProfile) <-chan struct{} {
	t.Helper()
	wake := make(chan struct{}, 1)
	unlink := memory.ObserveGraphCommits(memory.NewHybridIndex(nil, p.store), func() func(memory.GraphCommit) {
		return func(memory.GraphCommit) {
			select {
			case wake <- struct{}{}:
			default:
			}
		}
	})
	t.Cleanup(unlink)
	return wake
}
func waitPairHead(t *testing.T, ctx context.Context, p pairTestProfile, wake <-chan struct{}, text string) {
	t.Helper()
	for {
		records, err := p.store.QueryMemoryRecords(ctx, memory.MemoryQuery{Query: text, Scopes: []string{"agent"}, Limit: 32})
		if err != nil {
			t.Fatal(err)
		}
		if slices.ContainsFunc(records, func(v memory.MemoryCard) bool { return v.Text == text }) {
			return
		}
		select {
		case <-wake:
		case <-ctx.Done():
			readCtx := context.WithoutCancel(ctx)
			spaces, _ := memory.MemorySyncSpaces(readCtx, p.store)
			for _, space := range spaces {
				status, _ := p.store.SyncReplicaStatus(readCtx, space)
				events, _ := p.store.SyncEvents(readCtx, space)
				var seen []string
				for _, e := range events {
					seen = append(seen, fmt.Sprintf("%d:%s", e.Kind, e.State))
				}
				t.Logf("replica %+v; status %+v; dispositions %v", space, status, seen)
			}
			t.Fatalf("head %q did not reconcile (query had %d records): %v", text, len(records), ctx.Err())
		}
	}
}

func TestMemoryPairingKeyCopyReconciles(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	capture := &pairLogBuffer{}
	before := log.Writer()
	log.SetOutput(capture)
	defer log.SetOutput(before)
	agent, owner := nostr.Generate(), nostr.Generate().Public()
	relay := startPairTestRelay(t, ctx)
	source := newPairTestProfile(t, ctx, agent, owner, relay.url, false)
	targetKey := nostr.Generate()
	target := newPairTestProfile(t, ctx, targetKey, owner, relay.url, false)
	wake := observePairHead(t, target)
	a := newPairTestSocket(t, ctx, source, protocol.MethodScopeOperatorAdmin)
	b := newPairTestSocket(t, ctx, target, protocol.MethodScopeOperatorAdmin)
	spy := newPairTestSocket(t, ctx, source, protocol.MethodScopeOperatorAdmin)
	start := pairDecode[methods.MemorySyncPairResult](t, a.call(methods.MethodMemorySyncPairStart, map[string]string{"label": "travel laptop"}))
	accept := pairDecode[methods.MemorySyncPairResult](t, b.call(methods.MethodMemorySyncPairAccept, map[string]string{"uri": start.URI}))
	x := a.until(start.PairingID, "compare")
	y := b.until(accept.PairingID, "compare")
	if x.Code == "" || x.Code != y.Code || !slices.Equal(x.Relays, []string{relay.url}) {
		t.Fatal("invalid comparison or ceremony relays")
	}
	const pass = "pairing-passphrase-canary-kopy-18"
	confirm := func(c *pairTestSocket, id string) {
		pairDecode[methods.MemorySyncStateResult](t, c.call(methods.MethodMemorySyncPairConfirm, map[string]any{"pairingId": id, "matches": true, "passphrase": pass}))
	}
	if spy.call(methods.MethodMemorySyncPairConfirm, map[string]any{"pairingId": start.PairingID, "matches": true, "passphrase": pass}).OK {
		t.Fatal("other socket confirmed invitation")
	}
	confirm(a, start.PairingID)
	_ = syncWait(t, ctx, relay.published)
	graphRemoteTestRecord(t, ctx, source.store, owner, "copied-head")
	codec := &memory.MemorySyncCodec{Space: memory.MemorySpace{Agent: agent.Public(), Owner: owner}, Keys: nipae.NewLocalKeyHolder(agent)}
	var published nostr.ID
	for published == (nostr.ID{}) {
		event := syncWait(t, ctx, relay.published)
		head, err := codec.DecodeHead(ctx, event, time.Now())
		if err == nil && head.Value != nil && *head.Value == "private fixture copied-head" {
			published = event.ID
		}
	}
	confirm(b, accept.PairingID)
	a.until(start.PairingID, "complete")
	b.until(accept.PairingID, "complete")
	if cfg, err := config.MemoryGraphSyncFromConfig(source.state.Get()); err != nil || !cfg.Enabled {
		t.Fatal("pairing did not enable source sync")
	}
	waitPairHead(t, ctx, target, wake, "private fixture copied-head")
	events, err := target.store.SyncEvents(ctx, codec.Space)
	if err != nil || !slices.ContainsFunc(events, func(e memory.SyncStoredEvent) bool { return e.ID == published.Hex() && e.State == "applied" }) {
		t.Fatal("receiver did not apply the same head event")
	}
	got := pairDecode[methods.MemorySyncDevicesResult](t, a.call(methods.MethodMemorySyncDevicesList, map[string]any{}))
	if len(got.Devices) != 1 || got.Devices[0].Label != "travel laptop" || got.Devices[0].ID != start.PairingID {
		t.Fatalf("wrong devices: %+v", got)
	}
	_ = pairDecode[methods.MemorySyncDevicesResult](t, spy.call(methods.MethodMemorySyncDevicesList, map[string]any{}))
	if len(spy.event) != 0 {
		t.Fatal("pairing event leaked to a second admin connection")
	}
	cfg, err := config.MemoryGraphSyncFromConfig(target.state.Get())
	if err != nil || !cfg.Enabled || cfg.KeyHolder == "" {
		t.Fatal("key copy did not enable sync")
	}
	named, err := target.service.pairing.key(ctx, cfg.KeyHolder)
	if err != nil || named.Secret != agent || named.Owner != owner || target.service.pairing.defaultAgent != targetKey.Public() {
		t.Fatal("wrong protected memory identity")
	}
	result := pairDecode[methods.MemorySyncStateResult](t, b.call(methods.MethodMemorySyncDisconnect, map[string]any{}))
	if result.State != "disconnected" {
		t.Fatal(result)
	}
	if _, err := target.service.pairing.key(ctx, cfg.KeyHolder); err == nil {
		t.Fatal("copied key survived disconnect")
	}
	cfg, err = config.MemoryGraphSyncFromConfig(target.state.Get())
	if err != nil || cfg.Enabled || cfg.KeyHolder != "" {
		t.Fatal("disconnect did not turn sync off")
	}
	waitPairHead(t, ctx, target, wake, "private fixture copied-head")
	for _, c := range []*pairTestSocket{a, b, spy} {
		for _, raw := range c.captured {
			if bytes.Contains(raw, []byte(pass)) || bytes.Contains(raw, []byte("ncryptsec")) {
				t.Fatal("secret appeared on gateway wire")
			}
		}
	}
	if capture.contains(pass) {
		t.Fatal("passphrase reached daemon logs")
	}
}

func pairTestSignerReply(t *testing.T, key nostr.SecretKey, peer nostr.PubKey, r nip46.Response) nostr.Event {
	t.Helper()
	conv, err := nip44.GenerateConversationKey(peer, key)
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := nip44.Encrypt(string(body), conv)
	if err != nil {
		t.Fatal(err)
	}
	// A signer can have a slower clock than the daemon without its reply
	// being stale. The relay applies the actual REQ's timestamp filter.
	e := nostr.Event{Kind: nip46.Kind, CreatedAt: nostr.Now() - 30, Tags: nostr.Tags{{"p", peer.Hex()}}, Content: sealed}
	if err := e.Sign(key); err != nil {
		t.Fatal(err)
	}
	return e
}

func installPairTestSigner(t *testing.T, ctx context.Context, r *pairTestRelay, key, remote nostr.SecretKey, owner nostr.PubKey) <-chan nostr.PubKey {
	t.Helper()
	logout := make(chan nostr.PubKey, 1)
	expected, _ := nip46.ParsePermissions(pairTestPerms)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.signer = func(e nostr.Event) []nostr.Event {
		if !slices.ContainsFunc(e.Tags, func(t nostr.Tag) bool { return len(t) == 2 && t[0] == "p" && t[1] == remote.Public().Hex() }) {
			return nil
		}
		conv, err := nip44.GenerateConversationKey(e.PubKey, remote)
		if err != nil {
			t.Error(err)
			return nil
		}
		plain, err := nip44.Decrypt(e.Content, conv)
		var req nip46.Request
		if err != nil || json.Unmarshal([]byte(plain), &req) != nil {
			t.Error("invalid remote signer request")
			return nil
		}
		switch req.Method {
		case nip46.MethodConnect:
			if len(req.Params) < 3 || req.Params[2] != expected.String() {
				t.Error("bunker requested non-memory permissions")
			}
		case nip46.MethodLogout:
			select {
			case logout <- e.PubKey:
			default:
			}
			return []nostr.Event{pairTestSignerReply(t, remote, e.PubKey, nip46.Response{ID: req.ID, Result: "ack"})}
		}
		f := &graphSignerFixture{agent: key, transport: remote, client: e.PubKey, owner: owner, replies: make(chan nostr.Event, 1)}
		if err := f.Publish(ctx, nil, e); err != nil {
			t.Error(err)
			return nil
		}
		reply := <-f.replies
		if req.Method == nip46.MethodGetPublicKey {
			challenge := pairTestSignerReply(t, remote, e.PubKey, nip46.Response{ID: req.ID, Result: "auth_url", Error: "https://signer.example/approve"})
			return []nostr.Event{challenge, reply}
		}
		return []nostr.Event{reply}
	}
	return logout
}

func TestMemoryPairingSignerReconciles(t *testing.T) {
	for _, mode := range []string{"bunker", "generated"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			agent, owner, remote := nostr.Generate(), nostr.Generate().Public(), nostr.Generate()
			replication := startPairTestRelay(t, ctx)
			signerRelay := replication
			if mode == "bunker" {
				signerRelay = startPairTestRelay(t, ctx)
			}
			logout := installPairTestSigner(t, ctx, signerRelay, agent, remote, owner)
			source := newPairTestProfile(t, ctx, agent, owner, replication.url, true)
			targetKey := nostr.Generate()
			target := newPairTestProfile(t, ctx, targetKey, owner, replication.url, false)
			wake := observePairHead(t, target)
			graphRemoteTestRecord(t, ctx, source.store, owner, "remote-head")
			b := newPairTestSocket(t, ctx, target, protocol.MethodScopeOperatorAdmin)
			req := map[string]string{}
			if mode == "bunker" {
				req["signerUri"] = "bunker://" + remote.Public().Hex() + "?relay=" + url.QueryEscape(signerRelay.url)
			}
			start := pairDecode[methods.MemorySyncConnectResult](t, b.call(methods.MethodMemorySyncConnectStart, req))
			if !slices.Equal(start.Relays, []string{signerRelay.url}) {
				t.Fatal("wrong signer ceremony relays")
			}
			if mode == "generated" {
				token, err := nip46.ParseNostrConnectURL(start.URI)
				expected, _ := nip46.ParsePermissions(pairTestPerms)
				if err != nil || token.Permissions.String() != expected.String() {
					t.Fatal("generated invitation scope is not memory-only")
				}
				signerRelay.publish(pairTestSignerReply(t, remote, token.ClientPubKey, nip46.Response{ID: "nostrconnect", Result: token.Secret}))
			} else if start.URI != "" {
				t.Fatal("pasted bunker returned another URI")
			}
			auth := b.until(start.ConnectID, "authorize")
			if auth.AuthURL != "https://signer.example/approve" {
				t.Fatal("missing signer authorization URL")
			}
			b.until(start.ConnectID, "complete")
			waitPairHead(t, ctx, target, wake, "private fixture remote-head")
			cfg, err := config.MemoryGraphSyncFromConfig(target.state.Get())
			if err != nil || !cfg.Enabled || cfg.KeyHolder == "" || !slices.Equal(cfg.Relays, []string{replication.url}) {
				t.Fatal("incorrect replication settings")
			}
			named, err := target.service.pairing.key(ctx, cfg.KeyHolder)
			if err != nil || named.Agent != agent.Public() || !named.remote() || *named.Signer != remote.Public() || named.Secret == agent || !slices.Equal(named.RPCRelays, []string{signerRelay.url}) || target.service.pairing.defaultAgent != targetKey.Public() {
				t.Fatal("incorrect protected signer connection")
			}
			if denied := b.call(methods.MethodMemorySyncPairStart, map[string]any{}); denied.OK || denied.Error == nil || denied.Error.Message != errMemoryPairLocal.Error() {
				t.Fatalf("remote signer key export did not report local-key requirement: %+v", denied)
			}
			result := pairDecode[methods.MemorySyncStateResult](t, b.call(methods.MethodMemorySyncDisconnect, map[string]any{}))
			if result.State != "disconnected" || syncWait(t, ctx, logout) != named.Secret.Public() {
				t.Fatal("did not log out memory-only session")
			}
			if _, err = target.service.pairing.key(ctx, cfg.KeyHolder); err == nil {
				t.Fatal("disconnected signer credentials survived")
			}
			waitPairHead(t, ctx, target, wake, "private fixture remote-head")
			// The durable replica still holds the original agent space after disconnect.
			foreign := nostr.Generate()
			_ = installPairTestSigner(t, ctx, signerRelay, foreign, remote, owner)
			req["signerUri"] = "bunker://" + remote.Public().Hex() + "?relay=" + url.QueryEscape(signerRelay.url)
			denied := pairDecode[methods.MemorySyncConnectResult](t, b.call(methods.MethodMemorySyncConnectStart, req))
			if e := b.until(denied.ConnectID, "failed"); e.Reason != "different_memory_space" {
				t.Fatalf("wrong refusal: %+v", e)
			}
			after, err := config.MemoryGraphSyncFromConfig(target.state.Get())
			if err != nil || after.Enabled || after.KeyHolder != "" {
				t.Fatal("foreign signer changed device state")
			}
		})
	}
}

func TestMemoryPairingRelaySelection(t *testing.T) {
	configured := []string{"wss://configured.example"}
	explicit := []string{"wss://request.example"}
	replication := []string{"ws://127.0.0.1:3111", "wss://one.example", "wss://two.example", "wss://three.example"}
	for _, tc := range []struct{ request, config, want []string }{
		{explicit, configured, explicit},
		{nil, configured, configured},
		{nil, nil, replication[:3]},
	} {
		got, err := memoryPairChooseRelays(tc.request, config.MemoryGraphSyncConfig{PairingRelays: tc.config}, replication)
		if err != nil || !slices.Equal(got, tc.want) {
			t.Fatalf("got %v (%v), want %v", got, err, tc.want)
		}
		got[0] = "changed"
		if slices.Equal(got, tc.want) {
			t.Fatal("selection shares mutable config backing array")
		}
	}
	if _, err := memoryPairChooseRelays(nil, config.MemoryGraphSyncConfig{}, nil); !errors.Is(err, errMemoryPairRelays) {
		t.Fatalf("missing-relay error = %v", err)
	}
}
