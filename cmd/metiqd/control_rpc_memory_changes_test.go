package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"metiq/internal/gateway/methods"
	"metiq/internal/gateway/protocol"
	"metiq/internal/gateway/sessioncoord"
	gatewayws "metiq/internal/gateway/ws"
	"metiq/internal/memory"
	nostruntime "metiq/internal/nostr/runtime"
	"metiq/internal/store/state"
)

type memoryChangeFrame struct {
	Type, ID, Event string
	OK              bool
	Payload         json.RawMessage
}

func memoryChangeSocket(t *testing.T, ctx context.Context, rt *gatewayws.Runtime, subject string, scopes []string, ready bool) (*websocket.Conn, func(id, method string, params any) memoryChangeFrame) {
	t.Helper()
	headers := http.Header{"X-Metiq-Trusted-Auth": {"true"}, "X-Metiq-Proxy-User": {subject}}
	conn, _, err := websocket.Dial(ctx, "ws://"+rt.Addr()+"/ws", &websocket.DialOptions{HTTPHeader: headers})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.CloseNow() })
	var challenge struct{ Payload struct{ Nonce string } }
	if err := wsjson.Read(ctx, conn, &challenge); err != nil {
		t.Fatal(err)
	}
	request := func(id, method string, params any) memoryChangeFrame {
		t.Helper()
		if err := wsjson.Write(ctx, conn, map[string]any{"type": "req", "id": id, "method": method, "params": params}); err != nil {
			t.Fatal(err)
		}
		for {
			var frame memoryChangeFrame
			if err := wsjson.Read(ctx, conn, &frame); err != nil {
				t.Fatal(err)
			}
			if frame.Event == gatewayws.EventMemoryChanged {
				t.Fatalf("unexpected memory event during %s: %+v", method, frame)
			}
			if frame.ID == id {
				return frame
			}
		}
	}
	hello := request("connect", "connect", map[string]any{
		"minProtocol": 4, "maxProtocol": 4, "client": map[string]string{"id": "metiq-cli", "mode": "local", "version": "fixture", "platform": "test"},
		"role": "operator", "scopes": scopes, "auth": map[string]string{"nonce": challenge.Payload.Nonce},
	})
	var body struct{ Features struct{ Events []string } }
	if !hello.OK || json.Unmarshal(hello.Payload, &body) != nil || slices.Contains(body.Features.Events, gatewayws.EventMemoryChanged) != ready {
		t.Fatalf("unexpected hello: %+v", hello)
	}
	return conn, request
}

func TestMemoryChangedVisibility(t *testing.T) {
	for _, backend := range []string{"sqlite", "json-fts"} {
		t.Run(backend, func(t *testing.T) {
			h, store, admin := memoryEditorFixture(t, backend)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			repo := state.NewDocsRepository(newTestStore(), "memory-changed-fixture")
			const denied = "restricted-session"
			if _, err := repo.PutSession(ctx, denied, state.SessionDoc{Version: 1, SessionID: denied}); err != nil {
				t.Fatal(err)
			}
			if _, err := repo.PutSessionSharing(ctx, denied, state.SessionSharingDoc{SessionID: denied, OwnerSubject: "different-owner", Visibility: sessioncoord.VisibilityDraft}); err != nil {
				t.Fatal(err)
			}
			h.deps.sessionCoordinator = sessioncoord.New(repo, nil)
			rt, err := gatewayws.Start(ctx, gatewayws.RuntimeOptions{
				Addr: "127.0.0.1:0", TrustedProxies: []string{"127.0.0.1"},
				Events: gatewayws.PushEvents(true), MemorySubscription: h.admitMemorySubscription,
				MemoryView: func(p gatewayws.ControlPrincipal) (memory.GraphChangeFingerprint, error) {
					return h.memorySubscriptionView(ctx, p)
				},
				Methods: []string{methods.MethodMemoryGet},
				HandleRequest: func(ctx context.Context, request protocol.RequestFrame) (any, *protocol.ErrorShape) {
					out, err := h.handleMemoryProvider(ctx, nostruntime.ControlRPCInbound{Params: request.Params}, request.Method)
					return out.Result, mapGatewayWSError(err)
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = rt.Shutdown(context.Background()) })
			feed := &memoryChangeFeed{wake: make(chan struct{}, 1)}
			defer h.bindMemoryChangeFeed(feed)()
			read := []string{protocol.MethodScopeOperatorRead}
			resident, call := memoryChangeSocket(t, ctx, rt, admin.Subject, read, true)
			outsider, outsideCall := memoryChangeSocket(t, ctx, rt, strings.Repeat("b", 64), read, true)
			boss, bossCall := memoryChangeSocket(t, ctx, rt, strings.Repeat("c", 64), admin.Scopes, true)
			for _, c := range []func(string, string, any) memoryChangeFrame{call, outsideCall, bossCall} {
				if !c("barrier-subscribe", gatewayws.MethodEventsSubscribe, map[string]any{"events": []string{gatewayws.EventHealth}}).OK {
					t.Fatal("barrier subscribe failed")
				}
			}
			subscribe := func(c func(string, string, any) memoryChangeFrame) bool {
				return c("subscribe", gatewayws.MethodEventsSubscribe, map[string]any{"events": []string{gatewayws.EventMemoryChanged}}).OK
			}
			if !subscribe(call) || subscribe(outsideCall) || !subscribe(bossCall) {
				t.Fatal("subscription admission mismatch")
			}
			// A same-queue barrier proves absence without sleeps or socket deadlines
			// used as assertions. The fixture drives the real consumer synchronously.
			expect := func(c *websocket.Conn, want int) {
				t.Helper()
				got := 0
				for {
					var frame memoryChangeFrame
					if err := wsjson.Read(ctx, c, &frame); err != nil {
						t.Fatal(err)
					}
					if frame.Event == gatewayws.EventHealth {
						break
					}
					if frame.Event == gatewayws.EventMemoryChanged {
						got++
						if string(frame.Payload) != "{}" {
							t.Fatalf("non-empty payload: %s", frame.Payload)
						}
					}
				}
				if got != want {
					t.Fatalf("got %d memory events; want %d", got, want)
				}
			}
			barrier := func(wantResident, wantAdmin int) {
				t.Helper()
				h.deliverMemoryChanges(ctx, rt, feed)
				rt.Broadcast(gatewayws.EventHealth, struct{}{})
				expect(resident, wantResident)
				expect(outsider, 0)
				expect(boss, wantAdmin)
			}
			partition, err := (memory.PartitionBinding{OwnerPubKey: admin.PubKey, AgentID: "main"}).Key(memory.MemoryRecordScopeAgent)
			if err != nil {
				t.Fatal(err)
			}
			write := func(id, session string) error {
				actor := memory.GraphActor{ID: "agent:main", AgentID: "main", PartitionKey: partition, SessionID: session}
				return store.WriteMemoryRecord(memory.WithMemoryWriteActor(ctx, actor), memory.MemoryRecord{ID: id, Text: "fixture " + id})
			}
			create := func(id, session string) {
				t.Helper()
				if err := write(id, session); err != nil {
					t.Fatal(err)
				}
			}
			withoutDraining := func(mutate func() error) {
				t.Helper()
				finished := make(chan error, 1)
				go func() { finished <- mutate() }()
				select {
				case err := <-finished:
					if err != nil {
						t.Fatal(err)
					}
				case <-ctx.Done():
					// Unstick a blocked producer before fixture cleanup.
					feed.drain()
					t.Fatal("writer could not finish with a full mailbox")
				}
			}
			create("permitted", "")
			barrier(1, 1)
			create("not-permitted", denied)
			barrier(0, 1)

			hiddenWriter := memory.GraphActor{ID: "agent:main", AgentID: "main", PartitionKey: partition, SessionID: denied}
			hiddenCtx := memory.WithMemoryWriteActor(ctx, hiddenWriter)
			pinned := false
			fill := func() {
				t.Helper()
				pinned = !pinned
				if _, err := store.UpdateMemoryRecord(hiddenCtx, "not-permitted", map[string]any{"pinned": pinned}); err != nil {
					t.Fatal(err)
				}
				if len(feed.pending) != 1 || feed.pending[0].commit == nil {
					t.Fatal("hidden pin did not publish a commit")
				}
				// Feed an identical visibility witness into each remaining slot.
				// The overflow write itself still goes through the real authority.
				hidden := feed.pending[0]
				for i := 1; i < memoryCommitMailboxLimit; i++ {
					feed.enqueue(hidden)
				}
				if feed.commits != memoryCommitMailboxLimit || len(feed.pending) != memoryCommitMailboxLimit || feed.overflow {
					t.Fatalf("mailbox was not filled exactly: commits=%d pending=%d overflow=%v", feed.commits, len(feed.pending), feed.overflow)
				}
			}
			checkOverflow := func() {
				t.Helper()
				if !feed.overflow || feed.commits != memoryCommitMailboxLimit || len(feed.pending) != memoryCommitMailboxLimit {
					t.Fatalf("overflow retained an extra receipt: commits=%d pending=%d overflow=%v", feed.commits, len(feed.pending), feed.overflow)
				}
			}
			fill()
			withoutDraining(func() error { return write("dropped-private", denied) })
			checkOverflow()
			barrier(0, 1)

			fill()
			actor := memory.GraphActor{ID: "system:test", PartitionKey: partition, Admin: true}
			withoutDraining(func() error {
				ok, err := store.ForgetMemoryRecord(memory.WithMemoryWriteActor(ctx, actor), "permitted", "local_only")
				if err != nil || !ok {
					return fmt.Errorf("hide: %t %v", ok, err)
				}
				return nil
			})
			checkOverflow() // Only snapshot comparison can notify the prior reader.
			barrier(1, 1)
			barrier(0, 0)

			// A transient visible record never appeared in the baseline. Its
			// successful get still makes a subsequent dropped hide observable.
			fill()
			withoutDraining(func() error { return write("read-during-overflow", "") })
			readTransient := call("read-transient", methods.MethodMemoryGet, map[string]any{"agentId": "main", "reference": map[string]string{"providerId": "metiq", "id": "read-during-overflow"}})
			var readResult struct{ Status string }
			if !readTransient.OK || json.Unmarshal(readTransient.Payload, &readResult) != nil || readResult.Status != "ok" {
				t.Fatalf("overflow read fixture failed: %+v", readTransient)
			}
			withoutDraining(func() error {
				ok, err := store.ForgetMemoryRecord(memory.WithMemoryWriteActor(ctx, actor), "read-during-overflow", "local_only")
				if err != nil || !ok {
					return fmt.Errorf("hide after read: %t %v", ok, err)
				}
				return nil
			})
			checkOverflow()
			barrier(1, 1)

			if _, err := h.deps.sessionCoordinator.SetVisibility(ctx, denied, sessioncoord.VisibilityShared, sessioncoord.Actor{Admin: true}); err != nil {
				t.Fatal(err)
			}
			barrier(1, 0)
			create("now-readable", denied)
			barrier(1, 1)
			if _, err := h.deps.userProfiles.EnsureForIdentity(strings.Repeat("b", 64)); err != nil {
				t.Fatal(err)
			}
			barrier(1, 0)
			if response := call("list", gatewayws.MethodEventsList, map[string]any{}); !response.OK || strings.Contains(string(response.Payload), gatewayws.EventMemoryChanged) {
				t.Fatalf("revoked subscription: %+v", response)
			}
			create("after-revocation", "")
			barrier(0, 1)
		})
	}
}

func TestMemoryChangedNotAdvertisedWithoutAuthority(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	rt, err := gatewayws.Start(ctx, gatewayws.RuntimeOptions{Addr: "127.0.0.1:0", TrustedProxies: []string{"127.0.0.1"}, Events: gatewayws.PushEvents(false)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Shutdown(context.Background()) })
	_, call := memoryChangeSocket(t, ctx, rt, "operator", []string{protocol.MethodScopeOperatorRead}, false)
	if call("subscribe", gatewayws.MethodEventsSubscribe, map[string]any{"events": []string{gatewayws.EventMemoryChanged}}).OK {
		t.Fatal("subscribed to unavailable event")
	}
}

func TestMemoryChangedLaterGrantCannotAuthorizeEarlierCommit(t *testing.T) {
	h, store, admin := memoryEditorFixture(t, "sqlite")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	const session = "private-before-grant"
	repo := state.NewDocsRepository(newTestStore(), "memory-overtake-fixture")
	if _, err := repo.PutSession(ctx, session, state.SessionDoc{Version: 1, SessionID: session}); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.PutSessionSharing(ctx, session, state.SessionSharingDoc{SessionID: session, OwnerSubject: "different-owner", Visibility: sessioncoord.VisibilityDraft}); err != nil {
		t.Fatal(err)
	}
	h.deps.sessionCoordinator = sessioncoord.New(repo, nil)
	f := &memoryChangeFeed{wake: make(chan struct{}, 1)}
	defer h.bindMemoryChangeFeed(f)()
	durable := make(chan struct{})
	release := make(chan struct{})
	stop := memory.ObserveGraphCommits(store, func() func(memory.GraphCommit) {
		publish := h.prepareMemoryCommit(f)
		return func(commit memory.GraphCommit) {
			close(durable)
			select {
			case <-release:
				publish(commit)
			case <-ctx.Done():
			}
		}
	})
	defer stop()
	key, err := (memory.PartitionBinding{OwnerPubKey: admin.PubKey, AgentID: "main"}).Key(memory.MemoryRecordScopeAgent)
	if err != nil {
		t.Fatal(err)
	}
	finished := make(chan error, 1)
	go func() {
		actor := memory.GraphActor{ID: "agent:main", AgentID: "main", PartitionKey: key, SessionID: session}
		finished <- store.WriteMemoryRecord(memory.WithMemoryWriteActor(ctx, actor), memory.MemoryRecord{ID: "private", Text: "inaccessible at commit"})
	}()
	select {
	case <-durable:
	case err := <-finished:
		t.Fatalf("commit did not reach the fence: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	_, err = h.deps.sessionCoordinator.SetVisibility(ctx, session, sessioncoord.VisibilityShared, sessioncoord.Actor{Admin: true})
	close(release)
	if got := <-finished; got != nil || err != nil {
		t.Fatalf("commit: %v; sharing: %v", got, err)
	}
	signals, overflow, _ := f.drain()
	if overflow {
		t.Fatal("unexpected overflow")
	}
	if len(signals) != 2 || signals[0].sharing == nil || signals[1].commit == nil {
		t.Fatalf("unexpected signal order: %+v", signals)
	}
	admin.Scopes = []string{protocol.MethodScopeOperatorRead}
	commit := signals[1]
	if !h.canReceiveMemoryCommit(ctx, admin, *commit.commit, nil) {
		t.Fatal("fixture did not grant current access")
	}
	if h.canReceiveMemoryCommit(ctx, admin, *commit.commit, func(session string) bool { return f.commitPolicyCurrent(commit, false, session) }) {
		t.Fatal("a grant after commit authorized an earlier invalidation")
	}
}
