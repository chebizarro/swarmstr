package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/nip44"
	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"metiq/internal/config"
	"metiq/internal/memory"
	"metiq/internal/nostr/nip46"
	"metiq/internal/nostr/nipae"
	"metiq/internal/nostr/nostrhex"
	"metiq/internal/store/state"
)

type graphSignerFixture struct {
	agent, transport nostr.SecretKey
	owner, client    nostr.PubKey
	replies          chan nostr.Event
	unanswered       chan nip46.Request
	mode             atomic.Int32 // normal, missing derive, offline, revoked
}

func (f *graphSignerFixture) Subscribe(_ context.Context, _ []string, _ nostr.Filter) nip46.Subscription {
	return nip46.Subscription{Events: f.replies}
}

func (f *graphSignerFixture) Publish(ctx context.Context, _ []string, event nostr.Event) error {
	if !event.CheckID() || !event.VerifySignature() || event.PubKey != f.client {
		return fmt.Errorf("bad signer request event")
	}
	key, err := nip44.GenerateConversationKey(f.client, f.transport)
	if err != nil {
		return err
	}
	body, err := nip44.Decrypt(event.Content, key)
	if err != nil {
		return err
	}
	var req nip46.Request
	if len(body) > nip46.MaxRequestBytes || json.Unmarshal([]byte(body), &req) != nil {
		return fmt.Errorf("invalid or oversized request")
	}
	r := nip46.Response{ID: req.ID}
	if f.mode.Load() == 2 {
		select {
		case f.unanswered <- req:
		case <-ctx.Done():
			return ctx.Err()
		}
		return nil // relay OK is not a signer reply
	}
	if f.mode.Load() == 3 {
		r.Error = "session revoked"
	} else {
		switch req.Method {
		case nip46.MethodConnect:
			r.Result = "ack"
		case nip46.MethodGetPublicKey:
			r.Result = f.agent.Public().Hex()
		case nip46.MethodSwitchRelays:
			r.Result = "null"
		case nip46.MethodSignEvent:
			if len(req.Params) != 1 {
				return fmt.Errorf("sign_event batched")
			}
			var event nostr.Event
			if err := json.Unmarshal([]byte(req.Params[0]), &event); err != nil {
				return err
			}
			if err := event.Sign(f.agent); err != nil {
				return err
			}
			signed, err := json.Marshal(event)
			if err != nil {
				return err
			}
			r.Result = string(signed)
		case nip46.MethodNIP44Derive, nip46.MethodNIP44Encrypt, nip46.MethodNIP44Decrypt:
			want := 2
			if req.Method == nip46.MethodNIP44Derive {
				want = 3
			}
			if len(req.Params) != want {
				return fmt.Errorf("%s batched", req.Method)
			}
			peer, err := nostrhex.PubKey(req.Params[0])
			if err != nil || peer != f.owner {
				return fmt.Errorf("unexpected peer")
			}
			kc, err := nip44.GenerateConversationKey(peer, f.agent)
			if err != nil {
				return err
			}
			switch req.Method {
			case nip46.MethodNIP44Derive:
				if req.Params[1] != nipae.DerivationLabel {
					return fmt.Errorf("unexpected derivation label")
				}
				if f.mode.Load() == 1 {
					r.Error = "unsupported NIP-46 method"
				} else {
					r.Result, err = nipae.DeriveAddress(kc, req.Params[2])
				}
			case nip46.MethodNIP44Encrypt:
				r.Result, err = nip44.Encrypt(req.Params[1], kc)
			case nip46.MethodNIP44Decrypt:
				r.Result, err = nip44.Decrypt(req.Params[1], kc)
			}
			if err != nil {
				return err
			}
		default:
			return fmt.Errorf("unexpected method %s", req.Method)
		}
	}
	decoded, err := json.Marshal(r)
	if err != nil {
		return err
	}
	enc, err := nip44.Encrypt(string(decoded), key)
	if err != nil {
		return err
	}
	reply := nostr.Event{Kind: nip46.Kind, CreatedAt: nostr.Now(), Tags: nostr.Tags{{"p", f.client.Hex()}}, Content: enc}
	if err := reply.Sign(f.transport); err != nil {
		return err
	}
	select {
	case f.replies <- reply:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func graphTestBunker(t *testing.T, ctx context.Context, agent nostr.SecretKey, owner nostr.PubKey) (*graphSignerFixture, *nip46.Client, string) {
	t.Helper()
	client := nostr.Generate()
	f := &graphSignerFixture{agent: agent, transport: nostr.Generate(), client: client.Public(), owner: owner, replies: make(chan nostr.Event, 16), unanswered: make(chan nip46.Request, 16)}
	uri := "bunker://" + f.transport.Public().Hex() + "?relay=" + url.QueryEscape("wss://fixture.example")
	c, err := nip46.ConnectBunker(ctx, client, uri, f, nip46.PermissionSet{}, nip46.ClientMetadata{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	return f, c, uri
}

// Run the signer over actual NIP-46 relay frames for the daemon integration
// case. This private fixture has a different transport key from its agent.
func graphTestBunkerRelay(t *testing.T, ctx context.Context, agent nostr.SecretKey, owner nostr.PubKey) (nostr.Keyer, config.BootstrapConfig) {
	t.Helper()
	client := nostr.Generate()
	f := &graphSignerFixture{agent: agent, transport: nostr.Generate(), client: client.Public(), owner: owner, replies: make(chan nostr.Event, 1)}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer ws.CloseNow()
		var sub json.RawMessage
		for ctx.Err() == nil {
			frame, err := syncTestFrame(ctx, ws, "")
			if err != nil {
				return
			}
			switch string(frame[0]) {
			case `"REQ"`:
				if len(frame) != 3 {
					t.Error("incorrect signer REQ")
					return
				}
				var filter nostr.Filter
				if json.Unmarshal(frame[2], &filter) != nil || len(filter.Authors) != 1 || filter.Authors[0] != f.transport.Public() ||
					len(filter.Tags["p"]) != 1 || filter.Tags["p"][0] != f.client.Hex() {
					t.Error("unscoped signer REQ")
					return
				}
				sub = frame[1]
				if wsjson.Write(ctx, ws, []any{"EOSE", sub}) != nil {
					return
				}
			case `"EVENT"`:
				if len(sub) == 0 {
					t.Error("NIP-46 request sent before response REQ")
					return
				}
				var event nostr.Event
				if json.Unmarshal(frame[1], &event) != nil {
					t.Error("invalid signer EVENT")
					return
				}
				if err := f.Publish(ctx, nil, event); err != nil {
					t.Error(err)
					return
				}
				if wsjson.Write(ctx, ws, []any{"OK", event.ID, true, ""}) != nil {
					return
				}
				select {
				case reply := <-f.replies:
					if wsjson.Write(ctx, ws, []any{"EVENT", sub, reply}) != nil {
						return
					}
				case <-ctx.Done():
					return
				}
			case `"CLOSE"`:
				return
			default:
				t.Errorf("unexpected signer relay frame %s", frame[0])
				return
			}
		}
	}))
	t.Cleanup(server.Close)
	cfg := config.BootstrapConfig{
		SignerURL:      "bunker://" + f.transport.Public().Hex() + "?relay=" + url.QueryEscape("ws"+strings.TrimPrefix(server.URL, "http")),
		NIP46ClientKey: hex.EncodeToString(client[:]),
	}
	signer, err := config.ResolveSigner(ctx, cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(signer.(*nip46.Client).Close)
	return signer, cfg
}

func graphRemoteTestRecord(t *testing.T, ctx context.Context, store *memory.SQLiteBackend, owner nostr.PubKey, id string) {
	t.Helper()
	part, err := (memory.PartitionBinding{OwnerPubKey: owner.Hex(), AgentID: "main"}).Key("agent")
	if err != nil {
		t.Fatal(err)
	}
	rec := memory.MemoryRecord{ID: id, Type: "fact", Scope: "agent", Text: "private fixture " + id, OriginClass: memory.MemoryOriginOwner, SessionKind: memory.MemorySessionInteractive, Pinned: true, Confidence: .9}
	if _, err := store.ApplyGraphMutation(ctx, memory.GraphMutation{Change: memory.CreateGraphRecord{Record: rec}}, memory.GraphActor{ID: "owner", AgentID: "main", PartitionKey: part, Admin: true, ManualOperator: true, Now: time.Now()}); err != nil {
		t.Fatal(err)
	}
}

func TestMemorySyncRemoteBunkerPublishesToLocalReplica(t *testing.T) {
	agent, owner := nostr.Generate(), nostr.Generate().Public()
	remoteStore, _, _, _ := syncTestStore(t, agent, owner)
	_, local, localStore, bind := syncTestStore(t, agent, owner)
	bind()
	// Opening the SQLite fixtures is not part of the wire deadline.
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	client, boot := graphTestBunkerRelay(t, ctx, agent, owner)
	type stream struct {
		socket *websocket.Conn
		id     json.RawMessage
	}
	peerReady := make(chan stream, 1)
	peerTarget := make(chan stream, 1)
	published := make(chan []nostr.Event, 1)
	sourceDone := make(chan struct{})
	var sockets atomic.Int32
	relay, result := syncTestRelay(t, ctx, "[42,70]", agent.Public(), func(sock *websocket.Conn) error {
		n := sockets.Add(1)
		id, err := syncTestLive(ctx, sock, local)
		if err != nil {
			return err
		}
		if n == 1 {
			// The receiver opened its live REQ first, but it also starts one
			// history REQ per filter. Complete those through EOSE and CLOSE
			// before starting the other peer. Otherwise reconciliation hangs
			// in the fixture until the publisher happens to shut it down.
			for _, want := range local.Filters(false) {
				want.Limit = 100 // The fixture's advertised max_limit.
				f, err := syncTestFrame(ctx, sock, "REQ")
				if err != nil {
					return err
				}
				var got nostr.Filter
				if len(f) != 3 || json.Unmarshal(f[2], &got) != nil || !reflect.DeepEqual(got, want) {
					return fmt.Errorf("unexpected receiver history REQ %s; want %+v", f, want)
				}
				if err := wsjson.Write(ctx, sock, []any{"EOSE", f[1]}); err != nil {
					return err
				}
				closed, err := syncTestFrame(ctx, sock, "CLOSE")
				if err != nil {
					return err
				}
				if string(closed[1]) != string(f[1]) {
					return fmt.Errorf("incorrect receiver history CLOSE %s for %s", closed[1], f[1])
				}
			}
			peerReady <- stream{sock, id}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-sourceDone:
			}
			return wsjson.Write(ctx, sock, []any{"CLOSED", id, "blocked: fixture finished"})
		}
		var target stream
		select {
		case <-ctx.Done():
			return ctx.Err()
		case target = <-peerTarget:
		}
		var events []nostr.Event
		heads, log := 0, 0
		for heads < 2 || log < 1 {
			frame, err := syncTestFrame(ctx, sock, "")
			if err != nil {
				return err
			}
			switch string(frame[0]) {
			case `"REQ"`:
				if err := wsjson.Write(ctx, sock, []any{"EOSE", frame[1]}); err != nil {
					return err
				}
			case `"CLOSE"`:
			case `"EVENT"`:
				var e nostr.Event
				if err := json.Unmarshal(frame[1], &e); err != nil {
					return err
				}
				if !e.CheckID() || !e.VerifySignature() || e.PubKey != agent.Public() {
					return fmt.Errorf("bad memory event")
				}
				if e.Kind == local.Filters(false)[0].Kinds[0] {
					heads++
				} else {
					log++
				}
				events = append(events, e)
				if err := wsjson.Write(ctx, sock, []any{"OK", e.ID, true, ""}); err != nil {
					return err
				}
				if err := wsjson.Write(ctx, target.socket, []any{"EVENT", target.id, e}); err != nil {
					return err
				}
			default:
				return fmt.Errorf("unexpected relay frame %s", frame[0])
			}
		}
		published <- events
		close(sourceDone)
		return wsjson.Write(ctx, sock, []any{"CLOSED", id, "blocked: fixture finished"})
	})
	receiver, err := startMemorySync(ctx, local, localStore, []string{relay}, "")
	if err != nil {
		t.Fatal(err)
	}
	defer receiver.close()
	select {
	case peer := <-peerReady:
		peerTarget <- peer
	case err := <-result:
		t.Fatalf("relay exited before receiver reconciliation: %v", err)
	case <-ctx.Done():
		t.Fatalf("receiver reconciliation: %v", ctx.Err())
	}
	cfg := state.ConfigDoc{Extra: map[string]any{"memory": map[string]any{"graph_sync": map[string]any{"enabled": true, "relays": []string{relay}}}}}
	service := startDaemonMemorySync(ctx, memory.NewHybridIndex(nil, remoteStore), boot, client, agent.Public(), owner, newRuntimeConfigStore(cfg), nil)
	defer service.close()
	if service.worker == nil {
		t.Fatalf("remote worker did not start: %+v", service.status)
	}
	graphRemoteTestRecord(t, ctx, remoteStore, owner, "from-bunker")
	events := syncWait(t, ctx, published)
	for range 2 {
		if err := syncWait(t, ctx, result); err != nil {
			t.Fatal(err)
		}
	}
	syncWait(t, ctx, receiver.relays[relay].done)
	held, err := localStore.SyncEvents(ctx, local.Space)
	if err != nil || len(held) != len(events) {
		t.Fatalf("local ledger: %v, %d (wanted %d)", err, len(held), len(events))
	}
	for _, item := range held {
		if item.State != "applied" {
			t.Fatalf("local receiver did not apply %+v", item)
		}
	}
	status, err := service.worker.snapshot(ctx)
	if err != nil || status.KeyHolder != "remote" || !status.CanDerive || status.Signer != 0 || status.SignerReachable == nil || !*status.SignerReachable {
		t.Fatalf("unexpected signer health %+v, %v", status, err)
	}
}

func TestMemorySyncRemoteSealedUnverifiedAndRefused(t *testing.T) {
	// The signer and transport are in-process. Preserve their deadlines and
	// correlated resend semantics without timing race-instrumented SQLite,
	// signing, or host scheduling against the protocol clock.
	synctest.Test(t, testMemorySyncRemoteSealedUnverifiedAndRefused)
}

func testMemorySyncRemoteSealedUnverifiedAndRefused(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	agent, owner := nostr.Generate(), nostr.Generate().Public()
	fixture, client, _ := graphTestBunker(t, ctx, agent, owner)
	holder := &remoteMemoryKey{client: client, recovery: client.RequestRecovery()}
	authority, local, localStore, _ := syncTestStore(t, agent, owner)
	_, detach, err := memory.EnableGraphSyncPublishing(ctx, memory.NewHybridIndex(nil, authority), local, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer detach()
	graphRemoteTestRecord(t, ctx, authority, owner, "source")
	events, err := localStore.SyncEvents(ctx, local.Space)
	if err != nil || len(events) != 2 {
		t.Fatalf("source: %d %v", len(events), err)
	}

	path := filepath.Join(t.TempDir(), "remote.sqlite")
	store, err := memory.OpenSQLiteBackend(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { store.Close() }()
	codec := &memory.MemorySyncCodec{Space: local.Space, Keys: holder, RemoteKeyHolder: true, LocalAgentID: "main"}
	_, unhook, err := memory.EnableGraphSyncPublishing(ctx, memory.NewHybridIndex(nil, store), codec, nil)
	if err != nil {
		t.Fatal(err)
	}
	graphRemoteTestRecord(t, ctx, store, owner, "waiting")
	unhook()
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = memory.OpenSQLiteBackend(path)
	if err != nil {
		t.Fatal(err)
	}
	_, unhook, err = memory.EnableGraphSyncPublishing(ctx, memory.NewHybridIndex(nil, store), codec, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer unhook()

	fixture.mode.Store(2)
	for _, e := range events {
		r, err := codec.ApplyRemoteEvent(ctx, *e.Event, time.Now())
		if err != nil || r.Disposition != "sealed" {
			t.Fatalf("incoming result: %+v %v", r, err)
		}
	}
	wait := make(chan error, 1)
	go func() { wait <- codec.RetryHeldSyncEvents(ctx, time.Now()) }()
	if req := syncWait(t, ctx, fixture.unanswered); req.Method != nip46.MethodNIP44Decrypt {
		t.Fatalf("wanted decrypt, got %s", req.Method)
	}
	stalled, err := store.SyncReplicaStatus(ctx, codec.Space)
	if err != nil || stalled.Signer != 1 || stalled.Sealed != 2 {
		t.Fatalf("stalled: %+v %v", stalled, err)
	}
	fixture.mode.Store(1)
	holder.recovery.Resend()
	if err := syncWait(t, ctx, wait); err != nil {
		t.Fatal(err)
	}
	missing, err := store.SyncReplicaStatus(ctx, codec.Space)
	if err != nil || missing.Unverified != 1 || missing.Sealed != 0 || missing.Signer != 1 || !holder.unsupported.Load() || holder.canDerive.Load() {
		t.Fatalf("unsupported: %+v %v", missing, err)
	}
	healthWorker := &memorySyncWorker{store: store, codec: codec, remote: holder}
	if health, err := healthWorker.snapshot(ctx); err != nil || health.Reason != "nip44_derive_unavailable" || health.CanDerive {
		t.Fatalf("missing derivation not reported in health: %+v %v", health, err)
	}

	if err := codec.DrainSignerWork(ctx, nil, holder.canDerive.Load, holder.canPublish); err != nil {
		t.Fatal(err)
	}
	if pending, err := store.SyncReplicaStatus(ctx, codec.Space); err != nil || pending.Signer != 1 || pending.Unverified != 1 {
		t.Fatalf("read-only drain changed waiting work: %+v %v", pending, err)
	}
	fixture.mode.Store(0)
	if err := codec.RetryHeldSyncEvents(ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := codec.DrainSignerWork(ctx, nil, holder.canDerive.Load, holder.canPublish); err != nil {
		t.Fatal(err)
	}
	resumed, err := store.SyncReplicaStatus(ctx, codec.Space)
	if err != nil || resumed.Unverified != 0 || resumed.Sealed != 0 || resumed.Signer != 0 || !holder.canDerive.Load() {
		t.Fatalf("resumed: %+v %v", resumed, err)
	}
	for _, item := range events {
		if item.Kind != local.Filters(false)[0].Kinds[0] {
			continue
		}
		wrong := *item.Event
		for i, tag := range wrong.Tags {
			if tag[0] == "d" {
				wrong.Tags[i] = nostr.Tag{"d", strings.Repeat("0", 64)}
			}
		}
		if err := wrong.Sign(agent); err != nil {
			t.Fatal(err)
		}
		if _, err := codec.ApplyRemoteEvent(ctx, wrong, time.Now()); err != nil {
			t.Fatal(err)
		}
		if err := codec.RetryHeldSyncEvents(ctx, time.Now()); err != nil {
			t.Fatal(err)
		}
		observed, err := store.SyncEvents(ctx, codec.Space)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, e := range observed {
			if e.ID == wrong.ID.Hex() {
				found = true
				if e.State != "invalid" || e.Event != nil {
					t.Fatalf("unchecked address retained: %+v", e)
				}
			}
		}
		if !found {
			t.Fatal("bad address was not recorded for deduplication")
		}
	}
	fixture.mode.Store(3)
	for _, attempt := range []struct {
		name string
		run  func() error
	}{
		{"derive", func() error { _, err := holder.Derive(ctx, owner, nipae.CoreSlug); return err }},
		{"decrypt", func() error { _, err := holder.Decrypt(ctx, owner, events[0].Event.Content); return err }},
		{"encrypt", func() error { _, err := holder.Encrypt(ctx, owner, "fixture"); return err }},
		{"sign", func() error { event := *events[0].Event; return holder.Sign(ctx, &event) }},
		{"relay AUTH", func() error {
			return holder.Sign(ctx, &nostr.Event{Kind: nostr.KindClientAuthentication, CreatedAt: nostr.Now(), Tags: nostr.Tags{{"relay", "wss://relay.example"}, {"challenge", "revoked"}}})
		}},
	} {
		if err := attempt.run(); err != memory.ErrSyncKeyUnavailable {
			t.Fatalf("revoked signer accepted %s: %v", attempt.name, err)
		}
	}
	if health, err := healthWorker.snapshot(ctx); err != nil || health.Reason != "signer_refused" || health.CanDerive || holder.canPublish() {
		t.Fatalf("revoked signer not refused: %+v %v", health, err)
	}
}
