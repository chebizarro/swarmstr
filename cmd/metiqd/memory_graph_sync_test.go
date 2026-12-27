package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"fiatjaf.com/nostr"
	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"metiq/internal/gateway/methods"
	"metiq/internal/gateway/protocol"
	"metiq/internal/gateway/ws"
	"metiq/internal/memory"
	"metiq/internal/nostr/nip77"
	"metiq/internal/nostr/nipae"
	"metiq/internal/nostr/relaypool"
	nostruntime "metiq/internal/nostr/runtime"
	"metiq/internal/store/state"
)

func syncTestStore(t *testing.T, key nostr.SecretKey, owner nostr.PubKey) (*memory.SQLiteBackend, *memory.MemorySyncCodec, memory.SyncReplicaStore, func()) {
	t.Helper()
	store, err := memory.OpenSQLiteBackend(filepath.Join(t.TempDir(), "memory.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	c := &memory.MemorySyncCodec{Space: memory.MemorySpace{Agent: nostr.GetPublicKey(key), Owner: owner}, Keys: nipae.NewLocalKeyHolder(key), LocalAgentID: "main"}
	return store, c, store, func() { c.Objects = store }
}

func syncTestRelay(t *testing.T, ctx context.Context, nips string, agent nostr.PubKey, serve func(*websocket.Conn) error) (string, <-chan error) {
	t.Helper()
	return syncTestRelayWithLimit(t, ctx, nips, 100, agent, serve)
}

var syncTestRelaySequence atomic.Uint64

func syncTestRelayWithLimit(t *testing.T, ctx context.Context, nips string, limit int, agent nostr.PubKey, serve func(*websocket.Conn) error) (string, <-chan error) {
	t.Helper()
	result := make(chan error, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Upgrade") == "" {
			w.Header().Set("Content-Type", "application/nostr+json")
			fmt.Fprintf(w, `{"supported_nips":%s,"limitation":{"max_limit":%d}}`, nips, limit)
			return
		}
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			result <- err
			return
		}
		defer c.CloseNow()
		result <- func() error {
			if err := wsjson.Write(ctx, c, []any{"AUTH", "memory test"}); err != nil {
				return err
			}
			auth, err := syncTestFrame(ctx, c, "AUTH")
			if err != nil {
				return err
			}
			var proof nostr.Event
			if err := json.Unmarshal(auth[1], &proof); err != nil || proof.PubKey != agent || proof.Kind != nostr.KindClientAuthentication || !proof.CheckID() || !proof.VerifySignature() {
				return fmt.Errorf("unexpected AUTH proof")
			}
			if err := wsjson.Write(ctx, c, []any{"OK", proof.ID, true, ""}); err != nil {
				return err
			}
			return serve(c)
		}()
	}))
	t.Cleanup(server.Close)
	// NIP-11 caches by full URL beyond this server's lifetime. A reused
	// ephemeral port must not inherit a previous fixture's NIPs or limits.
	return fmt.Sprintf("ws%s/memory-fixture/%d", strings.TrimPrefix(server.URL, "http"), syncTestRelaySequence.Add(1)), result
}

func syncTestFrame(ctx context.Context, c *websocket.Conn, label string) ([]json.RawMessage, error) {
	var frame []json.RawMessage
	if err := wsjson.Read(ctx, c, &frame); err != nil {
		return nil, err
	}
	if len(frame) < 2 || (label != "" && string(frame[0]) != fmt.Sprintf("%q", label)) {
		return nil, fmt.Errorf("expected %s, got %s", label, frame)
	}
	return frame, nil
}

func syncTestLive(ctx context.Context, c *websocket.Conn, codec *memory.MemorySyncCodec) (json.RawMessage, error) {
	id, err := syncTestLiveRequest(ctx, c, codec)
	if err != nil {
		return nil, err
	}
	return id, wsjson.Write(ctx, c, []any{"EOSE", id})
}

func syncTestLiveRequest(ctx context.Context, c *websocket.Conn, codec *memory.MemorySyncCodec) (json.RawMessage, error) {
	frame, err := syncTestFrame(ctx, c, "REQ")
	if err != nil {
		return nil, err
	}
	if len(frame) != 4 {
		return nil, fmt.Errorf("live REQ must contain two filters")
	}
	for i, want := range codec.Filters(true) {
		var got nostr.Filter
		if err := json.Unmarshal(frame[i+2], &got); err != nil || !reflect.DeepEqual(got, want) {
			return nil, fmt.Errorf("live filter got %s, want %+v", frame[i+2], want)
		}
	}
	return frame[1], nil
}

func syncWait[T any](t *testing.T, ctx context.Context, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-ctx.Done():
		t.Fatal(ctx.Err())
		var zero T
		return zero
	}
}

type previousSyncFixtureTransport struct{}

func (previousSyncFixtureTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(
		`{"supported_nips":[42,70],"limitation":{"max_limit":2}}`))}, nil
}

func TestMemorySyncInclusivePageReportsDenseSecond(t *testing.T) {
	key, owner := nostr.Generate(), nostr.GetPublicKey(nostr.Generate())
	_, codec, store, bind := syncTestStore(t, key, owner)
	bind()
	const second nostr.Timestamp = 1790000000
	const relayLimit = 8 // Deliberately below the worker's fallback limit of 100.
	// Sign 101 matching events in one second. The relay exposes the same
	// full page at its advertised limit; the remainder cannot be discovered.
	events := make([]nostr.Event, 101)
	for i := range events {
		e := nostr.Event{Kind: codec.Filters(true)[0].Kinds[0], CreatedAt: second, Content: fmt.Sprint(i), Tags: nostr.Tags{{"p", owner.Hex()}, {"-"}}}
		if err := e.Sign(key); err != nil {
			t.Fatal(err)
		}
		events[i] = e
	}
	// Keep the live REQ open until history has closed and the worker has
	// reported its outcome. Then require a live CLOSE on shutdown.
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	historyDone := make(chan struct{})
	release := make(chan struct{})
	url, result := syncTestRelayWithLimit(t, ctx, "[42,70]", relayLimit, codec.Space.Agent, func(c *websocket.Conn) error {
		live, err := syncTestLive(ctx, c, codec)
		if err != nil {
			return err
		}
		reads := 0
		for reads < 3 {
			f, err := syncTestFrame(ctx, c, "")
			if err != nil {
				return err
			}
			if string(f[0]) == `"CLOSE"` {
				continue
			}
			if string(f[0]) != `"REQ"` || len(f) != 3 {
				return fmt.Errorf("expected history REQ")
			}
			var filter nostr.Filter
			if err := json.Unmarshal(f[2], &filter); err != nil {
				return err
			}
			if filter.Since != 0 || filter.Limit != relayLimit || (reads == 1 && filter.Until != second) {
				return fmt.Errorf("unexpected history filter: %s", f[2])
			}
			if reads < 2 {
				for _, e := range events[:relayLimit] {
					if err := wsjson.Write(ctx, c, []any{"EVENT", f[1], e}); err != nil {
						return err
					}
				}
			}
			reads++
			if err := wsjson.Write(ctx, c, []any{"EOSE", f[1]}); err != nil {
				return err
			}
		}
		// Receive the final history CLOSE before letting the test request shutdown.
		if _, err := syncTestFrame(ctx, c, "CLOSE"); err != nil {
			return err
		}
		close(historyDone)
		select {
		case <-release:
		case <-ctx.Done():
			return ctx.Err()
		}
		f, err := syncTestFrame(ctx, c, "CLOSE")
		if err != nil || string(f[1]) != string(live) {
			return fmt.Errorf("live CLOSE: %v %s", err, f)
		}
		return nil
	})
	// Model a previous fixture with a different limit on the same port.
	// Prime its host-only cache key without relying on kernel port reuse.
	host, _, _ := strings.Cut(strings.TrimPrefix(url, "ws://"), "/")
	oldClient := &http.Client{Transport: previousSyncFixtureTransport{}}
	if _, err := nostruntime.RelayInfoWithClient(ctx, oldClient, "ws://"+host, time.Minute); err != nil {
		t.Fatal(err)
	}
	w, err := startMemorySync(ctx, codec, store, []string{url}, "")
	if err != nil {
		t.Fatal(err)
	}
	defer w.close()
	select {
	case <-historyDone:
	case err := <-result:
		t.Fatalf("relay exited before the history barrier: %v", err)
	case <-ctx.Done():
		t.Fatalf("waiting for history CLOSE: %v", ctx.Err())
	}
	for {
		status, err := w.snapshot(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if status.Incomplete && status.Relays[0].Incomplete && status.Relays[0].Reason == "history_incomplete" {
			break
		}
		select {
		case <-w.relays[url].statusChanged:
		case err := <-result:
			t.Fatalf("relay exited before reporting the history gap: %v", err)
		case <-ctx.Done():
			t.Fatalf("waiting for history gap: %v (last relay status: %+v)", ctx.Err(), status.Relays[0])
		}
	}
	close(release)
	w.close()
	if err := syncWait(t, ctx, result); err != nil {
		t.Fatal(err)
	}
	stored, err := store.SyncEvents(ctx, codec.Space)
	if err != nil || len(stored) != relayLimit {
		t.Fatalf("deduplicated history: got %d stored IDs, want %d: %v", len(stored), relayLimit, err)
	}
	for _, e := range stored {
		if e.State != "invalid" || e.Event != nil {
			t.Fatalf("invalid ciphertext was retained: %s state=%s", e.ID, e.State)
		}
	}
}

func TestMemorySyncTruncatedHistoryAcrossRelays(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	key, owner := nostr.Generate(), nostr.GetPublicKey(nostr.Generate())
	source, send, sourceStore, _ := syncTestStore(t, key, owner)
	_, detach, err := memory.EnableGraphSyncPublishing(ctx, memory.NewHybridIndex(nil, source), send, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer detach()
	part, err := (memory.PartitionBinding{OwnerPubKey: owner.Hex(), AgentID: "main"}).Key("agent")
	if err != nil {
		t.Fatal(err)
	}
	base := time.Now().Add(-time.Hour).Truncate(time.Second)
	for i := range 3 {
		id := fmt.Sprint(i)
		rec := memory.MemoryRecord{ID: id, Type: "fact", Scope: "agent", Text: "old record " + id, OriginClass: memory.MemoryOriginOwner, SessionKind: memory.MemorySessionInteractive, Pinned: true}
		actor := memory.GraphActor{ID: "fixture", AgentID: "main", PartitionKey: part, Admin: true, ManualOperator: true, Now: base.Add(time.Duration(i) * time.Second)}
		if _, err := source.ApplyGraphMutation(ctx, memory.GraphMutation{Change: memory.CreateGraphRecord{Record: rec}}, actor); err != nil {
			t.Fatal(err)
		}
	}
	stored, err := sourceStore.SyncEvents(ctx, send.Space)
	if err != nil || len(stored) != 6 {
		t.Fatalf("source replica has %d events: %v", len(stored), err)
	}
	slices.SortFunc(stored, func(a, b memory.SyncStoredEvent) int { return int(b.At - a.At) })
	_, recv, recvStore, bind := syncTestStore(t, key, owner)
	bind()
	relay := func(c *websocket.Conn) error {
		live, err := syncTestLive(ctx, c, recv)
		if err != nil {
			return err
		}
		for _, want := range recv.Filters(false) {
			for page := range 3 {
				f, err := syncTestFrame(ctx, c, "REQ")
				if err != nil {
					return err
				}
				var got nostr.Filter
				if len(f) != 3 || json.Unmarshal(f[2], &got) != nil {
					return fmt.Errorf("invalid history request %s", f)
				}
				want.Limit = 2
				if page > 0 {
					want.Until = nostr.Timestamp(base.Unix()) + nostr.Timestamp(2-page)
				}
				if !reflect.DeepEqual(got, want) {
					return fmt.Errorf("history page %d: got %+v; want %+v", page, got, want)
				}
				count := 0
				for _, item := range stored {
					if count == 2 {
						break
					}
					if got.Matches(*item.Event) {
						if err := wsjson.Write(ctx, c, []any{"EVENT", f[1], item.Event}); err != nil {
							return err
						}
						count++
					}
				}
				if err := wsjson.Write(ctx, c, []any{"EOSE", f[1]}); err != nil {
					return err
				}
				if f, err := syncTestFrame(ctx, c, "CLOSE"); err != nil {
					return fmt.Errorf("history cleanup: %s: %w", f, err)
				}
			}
		}
		return wsjson.Write(ctx, c, []any{"CLOSED", live, "blocked: fixture complete"})
	}
	a, ar := syncTestRelayWithLimit(t, ctx, "[42,70]", 2, recv.Space.Agent, relay)
	b, br := syncTestRelayWithLimit(t, ctx, "[42,70]", 2, recv.Space.Agent, relay)
	worker, err := startMemorySync(ctx, recv, recvStore, []string{a, b}, "")
	if err != nil {
		t.Fatal(err)
	}
	defer worker.close()
	for _, r := range []<-chan error{ar, br} {
		if err := syncWait(t, ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	for _, url := range []string{a, b} {
		syncWait(t, ctx, worker.relays[url].done)
	}
	applied, err := recvStore.SyncEvents(ctx, recv.Space)
	if err != nil || len(applied) != len(stored) {
		t.Fatalf("received %d events: %v", len(applied), err)
	}
	for _, e := range applied {
		if e.State != "applied" || !slices.ContainsFunc(stored, func(s memory.SyncStoredEvent) bool { return s.ID == e.ID }) {
			t.Fatalf("unexpected replica outcome %+v", e)
		}
	}
}

func TestMemorySyncBacklogAfterPeerLive(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	key, owner := nostr.Generate(), nostr.GetPublicKey(nostr.Generate())
	source, send, sendStore, _ := syncTestStore(t, key, owner)
	_, recv, recvStore, bind := syncTestStore(t, key, owner)
	bind()
	type listener struct {
		socket *websocket.Conn
		live   json.RawMessage
	}
	ready := make(chan listener, 1)
	peerForSource := make(chan listener, 1)
	backlog := make(chan struct{})
	var sockets atomic.Int32
	var gotHead, gotVersion atomic.Bool
	url, result := syncTestRelay(t, ctx, "[42,70]", recv.Space.Agent, func(c *websocket.Conn) error {
		n := sockets.Add(1)
		live, err := syncTestLive(ctx, c, recv)
		if err != nil {
			return err
		}
		for range 2 {
			for {
				f, err := syncTestFrame(ctx, c, "")
				if err != nil {
					return err
				}
				if string(f[0]) == `"CLOSE"` {
					continue
				}
				if string(f[0]) != `"REQ"` {
					return fmt.Errorf("expected history, got %s", f)
				}
				if err := wsjson.Write(ctx, c, []any{"EOSE", f[1]}); err != nil {
					return err
				}
				break
			}
		}
		if n == 1 {
			ready <- listener{c, live}
			select {
			case <-backlog:
			case <-ctx.Done():
				return ctx.Err()
			}
			// A terminal frame arrives after both events on the receiver's live REQ.
			return wsjson.Write(ctx, c, []any{"CLOSED", live, "blocked: fixture complete"})
		}
		var peer listener
		select {
		case peer = <-peerForSource:
		case <-ctx.Done():
			return ctx.Err()
		}
		for !gotHead.Load() || !gotVersion.Load() {
			f, err := syncTestFrame(ctx, c, "")
			if err != nil {
				return err
			}
			if string(f[0]) == `"CLOSE"` {
				continue
			}
			if string(f[0]) != `"EVENT"` {
				return fmt.Errorf("expected backlog EVENT, got %s", f)
			}
			var e nostr.Event
			if err := json.Unmarshal(f[1], &e); err != nil {
				return err
			}
			if !slices.ContainsFunc(e.Tags, func(tag nostr.Tag) bool { return len(tag) == 1 && tag[0] == "-" }) || !e.CheckID() || !e.VerifySignature() {
				return fmt.Errorf("invalid protected EVENT")
			}
			if e.Kind == send.Filters(false)[0].Kinds[0] {
				gotHead.Store(true)
			} else {
				gotVersion.Store(true)
			}
			if err := wsjson.Write(ctx, c, []any{"OK", e.ID, true, "duplicate: already held"}); err != nil {
				return err
			}
			if err := wsjson.Write(ctx, peer.socket, []any{"EVENT", peer.live, e}); err != nil {
				return err
			}
		}
		close(backlog)
		return wsjson.Write(ctx, c, []any{"CLOSED", live, "blocked: fixture complete"})
	})
	receiver, err := startMemorySync(ctx, recv, recvStore, []string{url}, "")
	if err != nil {
		t.Fatal(err)
	}
	defer receiver.close()
	peerForSource <- syncWait(t, ctx, ready)
	var sourceWorker *memorySyncWorker
	_, detach, err := memory.EnableGraphSyncPublishing(ctx, memory.NewHybridIndex(nil, source), send, func() {
		if sourceWorker != nil {
			sourceWorker.committed()
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer detach()
	part, err := (memory.PartitionBinding{OwnerPubKey: owner.Hex(), AgentID: "main"}).Key("agent")
	if err != nil {
		t.Fatal(err)
	}
	rec := memory.MemoryRecord{ID: "original", Type: "fact", Scope: "agent", Text: "replicated private backlog", OriginClass: memory.MemoryOriginOwner, SessionKind: memory.MemorySessionInteractive, Pinned: true, Confidence: .9}
	_, err = source.ApplyGraphMutation(ctx, memory.GraphMutation{Change: memory.CreateGraphRecord{Record: rec}}, memory.GraphActor{ID: "owner", AgentID: "main", PartitionKey: part, Admin: true, ManualOperator: true, Now: time.Now().Add(-24 * time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	local, err := sendStore.SyncEvents(ctx, send.Space)
	if err != nil || len(local) != 2 {
		t.Fatalf("mutation did not atomically persist publications: %v, %d", err, len(local))
	}
	for _, item := range local {
		ok, err := send.CanRepublishSyncEvent(ctx, *item.Event, time.Now())
		if err != nil || !ok {
			t.Fatalf("new local event not publishable: kind=%d ok=%t err=%v", item.Kind, ok, err)
		}
	}
	sourceWorker, err = startMemorySync(ctx, send, sendStore, []string{url}, "")
	if err != nil {
		t.Fatal(err)
	}
	defer sourceWorker.close()
	for range 2 {
		if err := syncWait(t, ctx, result); err != nil {
			t.Fatal(err)
		}
	}
	syncWait(t, ctx, receiver.relays[url].done)
	syncWait(t, ctx, sourceWorker.relays[url].done)
	remote, err := recvStore.SyncEvents(ctx, recv.Space)
	if err != nil || len(remote) != 2 {
		t.Fatalf("peer missed late publication: %v, %d", err, len(remote))
	}
	for i := range local {
		if local[i].ID != remote[i].ID || remote[i].State != "applied" {
			t.Fatalf("peer did not apply same event %s: %v", local[i].ID, remote[i].State)
		}
	}
	outcomes, err := sendStore.SyncOutcomes(ctx, send.Space)
	if err != nil || len(outcomes) != 2 {
		t.Fatalf("missing publication outcomes: %v, %d", err, len(outcomes))
	}
	for _, o := range outcomes {
		if !o.Accepted || !strings.HasPrefix(o.Reason, "duplicate:") {
			t.Fatalf("did not preserve accepted duplicate OK: %+v", o)
		}
	}
}

func TestMemorySyncNegSplitsAndClosesDuringHistory(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	key, owner := nostr.Generate(), nostr.GetPublicKey(nostr.Generate())
	_, codec, store, bind := syncTestStore(t, key, owner)
	bind()
	inHistory := make(chan struct{})
	url, result := syncTestRelay(t, ctx, "[42,70,77]", codec.Space.Agent, func(c *websocket.Conn) error {
		live, err := syncTestLive(ctx, c, codec)
		if err != nil {
			return err
		}
		read := func() (nip77.Frame, error) {
			raw, err := syncTestFrame(ctx, c, "NEG-OPEN")
			if err != nil {
				return nip77.Frame{}, err
			}
			data, _ := json.Marshal(raw)
			return nip77.DecodeFrame(data)
		}
		first, err := read()
		if err != nil {
			return err
		}
		if first.Filter.Since != 0 || first.Filter.Until <= 0 {
			return fmt.Errorf("initial reconciliation must bound history without a resume cursor")
		}
		limit := uint64(1)
		reject, err := nip77.ErrorFrame(first.ID, "blocked: too many records", &limit)
		if err != nil {
			return err
		}
		data, err := nip77.EncodeFrame(reject)
		if err != nil {
			return err
		}
		if err := c.Write(ctx, websocket.MessageText, data); err != nil {
			return err
		}
		lower, err := read()
		if err != nil {
			return err
		}
		if lower.Filter.Until <= 0 || lower.Filter.Since != 0 {
			return fmt.Errorf("wrong lower historical range: %+v", lower.Filter)
		}
		responder, err := nip77.NewSession(nil, nip77.SessionOptions{})
		if err != nil {
			return err
		}
		step, err := responder.Reconcile(lower.Message)
		if err != nil {
			return err
		}
		msg, err := nip77.MessageFrame(lower.ID, step.Next)
		if err != nil {
			return err
		}
		data, err = nip77.EncodeFrame(msg)
		if err != nil {
			return err
		}
		if err := c.Write(ctx, websocket.MessageText, data); err != nil {
			return err
		}
		if _, err := syncTestFrame(ctx, c, "NEG-CLOSE"); err != nil {
			return err
		}
		upper, err := read()
		if err != nil {
			return err
		}
		if upper.Filter.Since != lower.Filter.Until+1 || upper.Filter.Until < upper.Filter.Since {
			return fmt.Errorf("non-contiguous upper historical range: %+v", upper.Filter)
		}
		close(inHistory)
		// No NEG completion or timeout: shutdown has to cancel this exchange and
		// close both subscriptions on the same socket.
		seen := map[string]string{}
		for range 2 {
			f, err := syncTestFrame(ctx, c, "")
			if err != nil {
				return err
			}
			seen[string(f[0])] = string(f[1])
		}
		if seen[`"CLOSE"`] != string(live) || seen[`"NEG-CLOSE"`] != fmt.Sprintf("%q", upper.ID) {
			return fmt.Errorf("wrong shutdown frames: %v", seen)
		}
		return nil
	})
	w, err := startMemorySync(ctx, codec, store, []string{url}, "")
	if err != nil {
		t.Fatal(err)
	}
	defer w.close()
	syncWait(t, ctx, inHistory)
	w.close()
	if err := syncWait(t, ctx, result); err != nil {
		t.Fatal(err)
	}
}

func TestMemorySyncPublishRejectionFrames(t *testing.T) {
	for _, tc := range []struct {
		prefix           string
		retry, recovered bool
	}{
		{"rate-limited", true, false}, {"error", true, false},
		{"auth-required", false, true}, {"auth-required", false, false},
		{"blocked", false, false}, {"restricted", false, false},
		{"invalid", false, false}, {"pow", false, false},
	} {
		name := tc.prefix
		if tc.recovered {
			name += "-recovered"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			key, owner := nostr.Generate(), nostr.GetPublicKey(nostr.Generate())
			authority, codec, store, _ := syncTestStore(t, key, owner)
			_, detach, err := memory.EnableGraphSyncPublishing(ctx, memory.NewHybridIndex(nil, authority), codec, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer detach()
			graphRemoteTestRecord(t, ctx, authority, owner, "publisher")
			events, err := store.SyncEvents(ctx, codec.Space)
			if err != nil || len(events) != 2 {
				t.Fatalf("backlog: %v %v", events, err)
			}
			id := events[0].ID
			message := tc.prefix + ": fixture rejects protected publication"
			finished := make(chan struct{})
			finish := sync.OnceFunc(func() { close(finished) })
			defer finish()
			url, result := syncTestRelay(t, ctx, "[42,70]", codec.Space.Agent, func(c *websocket.Conn) error {
				checkPublish := func() (nostr.Event, error) {
					var event nostr.Event
					f, err := syncTestFrame(ctx, c, "EVENT")
					if err != nil {
						return event, err
					}
					if json.Unmarshal(f[1], &event) != nil || event.ID.Hex() != id || !event.CheckID() || !event.VerifySignature() || !slices.ContainsFunc(event.Tags, func(tag nostr.Tag) bool { return len(tag) == 1 && tag[0] == "-" }) {
						return event, fmt.Errorf("not the original protected signed event: %s", f)
					}
					return event, nil
				}
				event, err := checkPublish()
				if err != nil {
					return err
				}
				if tc.prefix == "auth-required" {
					if err := wsjson.Write(ctx, c, []any{"AUTH", "replacement"}); err != nil {
						return err
					}
				}
				if err := wsjson.Write(ctx, c, []any{"OK", event.ID, false, message}); err != nil {
					return err
				}
				if tc.prefix == "auth-required" {
					f, err := syncTestFrame(ctx, c, "AUTH")
					if err != nil {
						return err
					}
					var proof nostr.Event
					if json.Unmarshal(f[1], &proof) != nil || proof.Kind != nostr.KindClientAuthentication || proof.PubKey != codec.Space.Agent || !proof.CheckID() || !proof.VerifySignature() {
						return fmt.Errorf("invalid replacement AUTH: %s", f)
					}
					if err := wsjson.Write(ctx, c, []any{"OK", proof.ID, true, ""}); err != nil {
						return err
					}
					if _, err := checkPublish(); err != nil {
						return err
					}
					reason := message
					if tc.recovered {
						reason = "duplicate: already stored"
					}
					if err := wsjson.Write(ctx, c, []any{"OK", event.ID, tc.recovered, reason}); err != nil {
						return err
					}
				}
				select {
				case <-finished:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			})
			pool, err := relaypool.NewAuthenticatedPool(func(_ context.Context, e *nostr.Event) error { return e.Sign(key) })
			if err != nil {
				t.Fatal(err)
			}
			defer func() { pool.Close("fixture complete") }()
			var outcome syncHistoryResult
			err = pool.WithAuthenticatedRelay(ctx, url, func(transport *relaypool.AuthenticatedRelay) error {
				h := newSyncGeneration(ctx, &memorySyncRelay{url: url, worker: &memorySyncWorker{store: store, codec: codec}}, transport, &nostruntime.RelayInformation{})
				defer h.cancel()
				skip := map[string]bool{events[1].ID: true}
				outcome = h.publish(ctx, skip, false, true)
				if tc.prefix == "auth-required" && !tc.recovered {
					repeated := h.publish(ctx, skip, false, true)
					if !repeated.degraded || repeated.reason != "auth-required" || repeated.reconnect || !repeated.next.IsZero() {
						return fmt.Errorf("retry escaped the current AUTH generation: %+v", repeated)
					}
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			outcomes, err := store.SyncOutcomes(ctx, codec.Space)
			if err != nil || len(outcomes) != 1 {
				t.Fatalf("outcomes: %+v %v", outcomes, err)
			}
			p := outcomes[0]
			wantReason := message
			if tc.recovered {
				wantReason = "duplicate: already stored"
			}
			if p.EventID != id || p.Accepted != tc.recovered || p.Reason != wantReason || (p.DueAt != nil) != tc.retry || outcome.reconnect || outcome.degraded != (!tc.retry && !tc.recovered) {
				t.Fatalf("outcome: %+v; action: %+v", p, outcome)
			}
			if tc.retry && outcome.next.IsZero() {
				t.Fatal("retry not armed")
			}
			if !tc.retry && !tc.recovered && outcome.reason != tc.prefix {
				t.Fatalf("degraded reason: %s", outcome.reason)
			}
			finish()
			if err := syncWait(t, ctx, result); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestMemorySyncRetryKeepsPermanentOutcome(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	key, owner := nostr.Generate(), nostr.GetPublicKey(nostr.Generate())
	source, codec, store, _ := syncTestStore(t, key, owner)
	_, detach, err := memory.EnableGraphSyncPublishing(ctx, memory.NewHybridIndex(nil, source), codec, func() {})
	if err != nil {
		t.Fatal(err)
	}
	defer detach()
	part, err := (memory.PartitionBinding{OwnerPubKey: owner.Hex(), AgentID: "main"}).Key("agent")
	if err != nil {
		t.Fatal(err)
	}
	rec := memory.MemoryRecord{ID: "retry-fixture", Type: "fact", Scope: "agent", Text: "retry fixture", OriginClass: memory.MemoryOriginOwner, SessionKind: memory.MemorySessionInteractive, Pinned: true}
	_, err = source.ApplyGraphMutation(ctx, memory.GraphMutation{Change: memory.CreateGraphRecord{Record: rec}}, memory.GraphActor{ID: "test", AgentID: "main", PartitionKey: part, Admin: true, ManualOperator: true})
	if err != nil {
		t.Fatal(err)
	}
	events, err := store.SyncEvents(ctx, codec.Space)
	if err != nil || len(events) != 2 {
		t.Fatalf("missing backlog: %v %d", err, len(events))
	}
	transient, permanent := events[0].ID, events[1].ID
	initialHistory := make(chan struct{})
	retryCalled := make(chan struct{})
	url, result := syncTestRelay(t, ctx, "[42,70]", codec.Space.Agent, func(c *websocket.Conn) error {
		live, err := syncTestLive(ctx, c, codec)
		if err != nil {
			return err
		}
		for range 2 {
			req, err := syncTestFrame(ctx, c, "REQ")
			if err != nil {
				return err
			}
			if err := wsjson.Write(ctx, c, []any{"EOSE", req[1]}); err != nil {
				return err
			}
			if _, err := syncTestFrame(ctx, c, "CLOSE"); err != nil {
				return err
			}
		}
		close(initialHistory)
		frame, err := syncTestFrame(ctx, c, "EVENT")
		if err != nil {
			return err
		}
		select {
		case <-retryCalled:
		default:
			return fmt.Errorf("publication bypassed pending retry cooldown")
		}
		var evt nostr.Event
		if err := json.Unmarshal(frame[1], &evt); err != nil {
			return err
		}
		if evt.ID.Hex() != transient {
			return fmt.Errorf("retry published a permanent rejection")
		}
		if err := wsjson.Write(ctx, c, []any{"OK", evt.ID, true, ""}); err != nil {
			return err
		}
		return wsjson.Write(ctx, c, []any{"CLOSED", live, "restricted: fixture complete"})
	})
	due := time.Now().Add(time.Hour)
	for _, o := range []memory.SyncRelayOutcome{
		{RelayURL: url, EventID: permanent, Attempts: 1, Reason: "pow: refused"},
		{RelayURL: url, EventID: transient, Attempts: 1, Reason: "rate-limited: fixture", DueAt: &due},
	} {
		if err := store.RecordSyncOutcome(ctx, codec.Space, o); err != nil {
			t.Fatal(err)
		}
	}
	w, err := startMemorySync(ctx, codec, store, []string{url}, "")
	if err != nil {
		t.Fatal(err)
	}
	defer w.close()
	syncWait(t, ctx, initialHistory)
	gateway := memorySyncGateway(&memorySyncService{worker: w}, true, nil)
	reader := ws.ContextWithControlPrincipal(ctx, ws.ControlPrincipal{Authenticated: true, Role: "operator", Scopes: []string{protocol.MethodScopeOperatorRead}})
	req := protocol.RequestFrame{Method: methods.MethodMemorySyncRetry, Params: json.RawMessage(fmt.Sprintf(`{"relay":%q}`, url))}
	if _, failure := gateway(reader, req); failure == nil {
		t.Fatal("reader could retry publications")
	}
	admin := ws.ContextWithControlPrincipal(ctx, ws.ControlPrincipal{Authenticated: true, Role: "operator", Scopes: []string{protocol.MethodScopeOperatorAdmin}})
	close(retryCalled)
	if _, failure := gateway(admin, req); failure != nil {
		t.Fatalf("admin retry refused: %+v", failure)
	}
	if err := syncWait(t, ctx, result); err != nil {
		t.Fatal(err)
	}
	syncWait(t, ctx, w.relays[url].done)
	outcomes, err := store.SyncOutcomes(ctx, codec.Space)
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range outcomes {
		if o.EventID == permanent && (o.Accepted || o.Attempts != 1 || o.Reason != "pow: refused") {
			t.Fatalf("permanent outcome changed: %+v", o)
		}
		if o.EventID == transient && (!o.Accepted || o.Attempts != 2 || o.DueAt != nil) {
			t.Fatalf("transient outcome not requeued: %+v", o)
		}
	}
}

func TestMemorySyncReconnectReconciles(t *testing.T) {
	for _, trigger := range []string{"disconnect", "unknown-closed"} {
		t.Run(trigger, func(t *testing.T) { testMemorySyncReconnect(t, trigger) })
	}
}

func testMemorySyncReconnect(t *testing.T, trigger string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	key, owner := nostr.Generate(), nostr.GetPublicKey(nostr.Generate())
	_, codec, store, bind := syncTestStore(t, key, owner)
	bind()
	var generations atomic.Int32
	liveAccepted, releaseEOSE := make(chan struct{}), make(chan struct{})
	url, result := syncTestRelay(t, ctx, "[42,70]", codec.Space.Agent, func(c *websocket.Conn) error {
		generation := generations.Add(1)
		live, err := syncTestLiveRequest(ctx, c, codec)
		if err != nil {
			return err
		}
		if generation == 1 {
			close(liveAccepted)
			select {
			case <-releaseEOSE:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		if err := wsjson.Write(ctx, c, []any{"EOSE", live}); err != nil {
			return err
		}
		for range 2 {
			req, err := syncTestFrame(ctx, c, "REQ")
			if err != nil {
				return err
			}
			var f nostr.Filter
			if err := json.Unmarshal(req[2], &f); err != nil {
				return err
			}
			if f.Since != 0 {
				return fmt.Errorf("reconnected history used a since cursor")
			}
			if err := wsjson.Write(ctx, c, []any{"EOSE", req[1]}); err != nil {
				return err
			}
			if _, err := syncTestFrame(ctx, c, "CLOSE"); err != nil {
				return err
			}
		}
		if generation == 1 {
			if trigger == "disconnect" {
				return nil
			}
			return wsjson.Write(ctx, c, []any{"CLOSED", live, "fixture-unrecognized: reconnect"})
		}
		return wsjson.Write(ctx, c, []any{"CLOSED", live, "invalid: stop fixture"})
	})
	w, err := startMemorySync(ctx, codec, store, []string{url}, "")
	if err != nil {
		t.Fatal(err)
	}
	defer w.close()
	syncWait(t, ctx, liveAccepted)
	for {
		status, err := w.snapshot(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if status.Relays[0].Reason == "awaiting_live_eose" && status.Relays[0].Incomplete {
			break
		}
		syncWait(t, ctx, w.relays[url].statusChanged)
	}
	close(releaseEOSE)
	for range 2 {
		if err := syncWait(t, ctx, result); err != nil {
			t.Fatal(err)
		}
	}
	syncWait(t, ctx, w.relays[url].done)
	if generations.Load() != 2 {
		t.Fatalf("unexpected generations: %d", generations.Load())
	}
}

func TestMemorySyncReauthRestartsActiveNegentropy(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	key, owner := nostr.Generate(), nostr.GetPublicKey(nostr.Generate())
	_, codec, store, bind := syncTestStore(t, key, owner)
	bind()
	url, result := syncTestRelay(t, ctx, "[42,70,77]", codec.Space.Agent, func(c *websocket.Conn) error {
		live, err := syncTestLive(ctx, c, codec)
		if err != nil {
			return err
		}
		neg, err := syncTestFrame(ctx, c, "NEG-OPEN")
		if err != nil {
			return err
		}
		if err := wsjson.Write(ctx, c, []any{"AUTH", "during-neg"}); err != nil {
			return err
		}
		if err := wsjson.Write(ctx, c, []any{"EOSE", live}); err != nil {
			return err
		}
		var proof nostr.Event
		for range 3 {
			f, err := syncTestFrame(ctx, c, "")
			if err != nil {
				return err
			}
			switch string(f[0]) {
			case `"CLOSE"`:
				if string(f[1]) != string(live) {
					return fmt.Errorf("wrong retired live REQ: %s", f)
				}
			case `"NEG-CLOSE"`:
				if string(f[1]) != string(neg[1]) {
					return fmt.Errorf("wrong retired NEG exchange: %s", f)
				}
			case `"AUTH"`:
				if json.Unmarshal(f[1], &proof) != nil || proof.PubKey != codec.Space.Agent || proof.Kind != nostr.KindClientAuthentication || !proof.CheckID() || !proof.VerifySignature() {
					return fmt.Errorf("invalid AUTH: %s", f)
				}
			default:
				return fmt.Errorf("application frame before AUTH OK: %s", f)
			}
		}
		if proof.ID == (nostr.ID{}) {
			return fmt.Errorf("missing replacement AUTH")
		}
		if err := wsjson.Write(ctx, c, []any{"OK", proof.ID, true, ""}); err != nil {
			return err
		}
		next, err := syncTestLive(ctx, c, codec)
		if err != nil || string(next) == string(live) {
			return fmt.Errorf("missing fresh live request: %s %v", next, err)
		}
		if _, err := syncTestFrame(ctx, c, "NEG-OPEN"); err != nil {
			return err
		}
		if err := wsjson.Write(ctx, c, []any{"CLOSED", next, "blocked: fixture complete"}); err != nil {
			return err
		}
		_, err = syncTestFrame(ctx, c, "NEG-CLOSE")
		return err
	})
	worker, err := startMemorySync(ctx, codec, store, []string{url}, "")
	if err != nil {
		t.Fatal(err)
	}
	defer worker.close()
	if err := syncWait(t, ctx, result); err != nil {
		t.Fatal(err)
	}
	syncWait(t, ctx, worker.relays[url].done)
}

func TestMemorySyncNegTransfersBothDirections(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	key, owner := nostr.Generate(), nostr.GetPublicKey(nostr.Generate())
	_, codec, store, bind := syncTestStore(t, key, owner)
	bind()
	_, remote, _, bindRemote := syncTestStore(t, key, owner)
	bindRemote()
	if err := codec.RefreshSyncCore(ctx, state.AgentConfig{ID: "main", Name: "fixture core"}); err != nil {
		t.Fatal(err)
	}
	local, err := store.SyncEvents(ctx, codec.Space)
	if err != nil || len(local) != 1 {
		t.Fatalf("local core ledger: %v %d", err, len(local))
	}
	partition, err := remote.ResolvePartition(memory.SyncPartition{Scope: "agent"})
	if err != nil {
		t.Fatal(err)
	}
	in := memory.SyncRecordInput{
		Record:  memory.MemoryRecord{ID: "v", LineageID: "l", PartitionKey: partition, Type: "fact", Scope: "agent", Text: "relay-only record", OriginClass: memory.MemoryOriginOwner, SessionKind: memory.MemorySessionInteractive},
		Lineage: memory.MemoryLineage{ID: "l", HeadRecordID: "v", PartitionKey: partition, Pinned: true},
	}
	now := time.Now()
	incoming, err := remote.BuildVersionLog(ctx, memory.SyncLogInput{ID: "version", CreatedAt: now}, in, now)
	if err != nil {
		t.Fatal(err)
	}
	url, result := syncTestRelay(t, ctx, "[42,70,77]", codec.Space.Agent, func(c *websocket.Conn) error {
		live, err := syncTestLive(ctx, c, codec)
		if err != nil {
			return err
		}
		for range 2 {
			fields, err := syncTestFrame(ctx, c, "NEG-OPEN")
			if err != nil {
				return err
			}
			raw, _ := json.Marshal(fields)
			open, err := nip77.DecodeFrame(raw)
			if err != nil {
				return err
			}
			var records []nip77.Record
			if open.Filter.Matches(incoming) {
				records = append(records, nip77.Record{Timestamp: incoming.CreatedAt, ID: incoming.ID})
			}
			session, err := nip77.NewSession(records, nip77.SessionOptions{})
			if err != nil {
				return err
			}
			message := open.Message
			for {
				step, err := session.Reconcile(message)
				if err != nil {
					return err
				}
				reply, err := nip77.MessageFrame(open.ID, step.Next)
				if err != nil {
					return err
				}
				data, err := nip77.EncodeFrame(reply)
				if err != nil {
					return err
				}
				if err := c.Write(ctx, websocket.MessageText, data); err != nil {
					return err
				}
				f, err := syncTestFrame(ctx, c, "")
				if err != nil {
					return err
				}
				if string(f[0]) == `"NEG-CLOSE"` {
					break
				}
				raw, _ := json.Marshal(f)
				neg, err := nip77.DecodeFrame(raw)
				if err != nil {
					return err
				}
				message = neg.Message
			}
			if len(records) != 0 {
				f, err := syncTestFrame(ctx, c, "REQ")
				if err != nil {
					return err
				}
				var query nostr.Filter
				if err := json.Unmarshal(f[2], &query); err != nil || len(query.IDs) != 1 || query.IDs[0] != incoming.ID || !query.Matches(incoming) {
					return fmt.Errorf("remote-only fetch was not ID scoped")
				}
				if err := wsjson.Write(ctx, c, []any{"EVENT", f[1], incoming}); err != nil {
					return err
				}
				if err := wsjson.Write(ctx, c, []any{"EOSE", f[1]}); err != nil {
					return err
				}
				if _, err := syncTestFrame(ctx, c, "CLOSE"); err != nil {
					return err
				}
			}
		}
		f, err := syncTestFrame(ctx, c, "EVENT")
		if err != nil {
			return err
		}
		var uploaded nostr.Event
		if err := json.Unmarshal(f[1], &uploaded); err != nil || uploaded.ID.Hex() != local[0].ID {
			return fmt.Errorf("local-only event was not uploaded")
		}
		if err := wsjson.Write(ctx, c, []any{"OK", uploaded.ID, true, ""}); err != nil {
			return err
		}
		return wsjson.Write(ctx, c, []any{"CLOSED", live, "blocked: fixture complete"})
	})
	w, err := startMemorySync(ctx, codec, store, []string{url}, "")
	if err != nil {
		t.Fatal(err)
	}
	defer w.close()
	if err := syncWait(t, ctx, result); err != nil {
		t.Fatal(err)
	}
	syncWait(t, ctx, w.relays[url].done)
	items, err := store.SyncEvents(ctx, codec.Space)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(items, func(v memory.SyncStoredEvent) bool { return v.ID == incoming.ID.Hex() && v.State == "applied" }) {
		t.Fatalf("remote-only event was not applied: %v", items)
	}
	outcomes, err := store.SyncOutcomes(ctx, codec.Space)
	if err != nil || len(outcomes) != 1 || !outcomes[0].Accepted {
		t.Fatalf("local-only EVENT was not acknowledged: %v, %+v", err, outcomes)
	}
}
