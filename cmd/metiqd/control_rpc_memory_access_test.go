package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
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
	"metiq/internal/store/state"
)

func TestGraphWorkspaceAdmissionChecksFilesystemOnlyAtBoundaries(t *testing.T) {
	h, _, p := memoryEditorFixture(t, "sqlite")
	p.Scopes = []string{protocol.MethodScopeOperatorRead}
	workspace := "fixture-workspace"
	checks := 0
	lookup := func(state.ConfigDoc, string) string {
		checks++
		return workspace
	}
	partition, err := (memory.PartitionBinding{OwnerPubKey: p.PubKey, WorkspaceID: workspace}).Key(memory.MemoryRecordScopeProject)
	if err != nil {
		t.Fatal(err)
	}
	access, current := h.bindGatewayMemoryAccess(t.Context(), p, "main", lookup, true)
	for i := range 5000 {
		row := memory.MemoryRecord{ID: fmt.Sprint(i), AgentID: "main", Scope: memory.MemoryRecordScopeProject, PartitionKey: partition}
		if !access.Allows(t.Context(), row) {
			t.Fatalf("record %d should be admitted under the pinned workspace", i)
		}
	}
	if !current() || checks != 2 {
		t.Fatalf("graph workspace lookup must run at admission and delivery only; got %d checks", checks)
	}
	workspace = "replacement-workspace"
	if current() {
		t.Fatal("filesystem rebinding must discard an in-flight graph response")
	}
	workspace = "fixture-workspace"
	if _, err := h.deps.userProfiles.EnsureForIdentity(strings.Repeat("b", 64)); err != nil {
		t.Fatal(err)
	}
	row := memory.MemoryRecord{ID: "later", AgentID: "main", Scope: memory.MemoryRecordScopeProject, PartitionKey: partition}
	if access.Allows(t.Context(), row) || current() {
		t.Fatal("a new resident must revoke both per-record admission and final delivery")
	}
}

func TestMemoryAccessDaemonTransitions(t *testing.T) {
	for _, engine := range []string{"sqlite", "json-fts"} {
		t.Run(engine, func(t *testing.T) { testMemoryAccessDaemonTransitions(t, engine) })
	}
}

func testMemoryAccessDaemonTransitions(t *testing.T, engine string) {
	h, store, admin := memoryEditorFixture(t, engine)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cfg := h.memoryConfig()
	cfg.Agents = state.AgentsConfig{{ID: "Build"}}
	h.deps.configState.Set(cfg)
	sessions, err := state.NewSessionStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	const session = "memory-test-session"
	if err := sessions.Put(session, state.SessionEntry{SessionID: session, AgentID: "Build"}); err != nil {
		t.Fatal(err)
	}
	repo := state.NewDocsRepository(newTestStore(), "memory-access-fixture")
	if _, err := repo.PutSession(ctx, session, state.SessionDoc{Version: 1, SessionID: session}); err != nil {
		t.Fatal(err)
	}
	sharing := state.SessionSharingDoc{SessionID: session, OwnerSubject: admin.Subject, Visibility: sessioncoord.VisibilityDraft}
	if _, err := repo.PutSessionSharing(ctx, session, sharing); err != nil {
		t.Fatal(err)
	}
	h.deps.sessionStore = sessions
	h.deps.docsRepo = repo
	h.deps.sessionCoordinator = sessioncoord.New(repo, sessions)

	key, err := (memory.PartitionBinding{SessionID: session}).Key(memory.MemoryRecordScopeSession)
	if err != nil {
		t.Fatal(err)
	}
	actor := memory.GraphActor{ID: "agent:Build", AgentID: "Build", SessionID: session, PartitionKey: key}
	if err := store.WriteMemoryRecord(memory.WithMemoryWriteActor(ctx, actor), memory.MemoryRecord{ID: "session-note", Scope: memory.MemoryRecordScopeSession, Text: "unique needle session", AgentID: "caller-spoof"}); err != nil {
		t.Fatal(err)
	}
	put, err := memoryEditorCall(gatewayws.ContextWithConnectionID(ctx, "seed"), h, admin, methods.MethodMemoryPut, `{"scope":"user","text":"unique needle resident"}`)
	if err != nil {
		t.Fatal(err)
	}
	current := put.(methods.MemoryPutResult).Record
	legacyKey, err := (memory.PartitionBinding{OwnerPubKey: admin.PubKey}).Key(memory.MemoryRecordScopeUser)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.WriteMemoryRecord(memory.WithMemoryWriteActor(ctx, memory.GraphActor{ID: "system:legacy", PartitionKey: legacyKey}), memory.MemoryRecord{ID: "legacy", Scope: memory.MemoryRecordScopeUser, Text: "unique needle legacy", Keywords: []string{"memory_agent:build"}}); err != nil {
		t.Fatal(err)
	}

	supported := []string{methods.MethodMemorySearch, methods.MethodMemoryGet, methods.MethodMemoryList}
	rt, err := gatewayws.Start(ctx, gatewayws.RuntimeOptions{Addr: "127.0.0.1:0", Path: "/ws", Methods: supported, ExactMethods: true,
		TrustedProxies: []string{"127.0.0.1"},
		HandleRequest: func(ctx context.Context, req protocol.RequestFrame) (any, *protocol.ErrorShape) {
			p, _ := gatewayws.PrincipalFromContext(ctx)
			out, err := h.Handle(ctx, gatewayControlRPCInbound(p, req))
			if err != nil {
				return nil, mapGatewayWSError(err)
			}
			return out.Result, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		stop, done := context.WithTimeout(context.Background(), time.Second)
		defer done()
		if err := rt.Shutdown(stop); err != nil {
			t.Error(err)
		}
	})
	headers := http.Header{"X-Metiq-Trusted-Auth": []string{"true"}, "X-Metiq-Proxy-User": []string{admin.Subject}}
	conn, _, err := websocket.Dial(ctx, "ws://"+rt.Addr()+"/ws", &websocket.DialOptions{HTTPHeader: headers})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	var challenge struct{ Payload struct{ Nonce string } }
	if err := wsjson.Read(ctx, conn, &challenge); err != nil || challenge.Payload.Nonce == "" {
		t.Fatalf("challenge: %+v %v", challenge, err)
	}
	type reply struct {
		Type, ID string
		OK       bool
		Payload  json.RawMessage
		Error    *protocol.ErrorShape
	}
	read := func(id string) reply {
		t.Helper()
		for {
			var frame reply
			if err := wsjson.Read(ctx, conn, &frame); err != nil {
				t.Fatal(err)
			}
			if frame.ID == id {
				return frame
			}
		}
	}
	if err := wsjson.Write(ctx, conn, map[string]any{"type": "req", "id": "connect", "method": "connect", "params": map[string]any{
		"minProtocol": 4, "maxProtocol": 4, "client": map[string]string{"id": "metiq-cli", "mode": "local", "version": "fixture", "platform": "test"},
		"role": "operator", "scopes": []string{"operator.read"}, "auth": map[string]string{"nonce": challenge.Payload.Nonce},
	}}); err != nil {
		t.Fatal(err)
	}
	if got := read("connect"); !got.OK {
		t.Fatalf("connect: %+v", got)
	}
	sequence := 0
	call := func(method string, params any) reply {
		t.Helper()
		sequence++
		id := fmt.Sprint(sequence)
		if err := wsjson.Write(ctx, conn, map[string]any{"type": "req", "id": id, "method": method, "params": params}); err != nil {
			t.Fatal(err)
		}
		return read(id)
	}
	get := func(id, agent, revision, want string) {
		t.Helper()
		params := map[string]any{"reference": methods.MemoryReference{ProviderID: "metiq", ID: id, Revision: revision}}
		if agent != "" {
			params["agentId"] = agent
		}
		got := call(methods.MethodMemoryGet, params)
		if !got.OK {
			t.Fatalf("get %s: %+v", id, got)
		}
		var body struct{ Status string }
		if err := json.Unmarshal(got.Payload, &body); err != nil || body.Status != want {
			t.Fatalf("get %s: %s (%v), want %s", id, got.Payload, err, want)
		}
	}
	search := func(agent string, want ...string) {
		t.Helper()
		params := map[string]any{"query": "unique needle", "limit": 20}
		if agent != "" {
			params["agentId"] = agent
		}
		got := call(methods.MethodMemorySearch, params)
		if !got.OK {
			t.Fatalf("search: %+v error=%+v", got, got.Error)
		}
		var body methods.MemorySearchResponse
		if err := json.Unmarshal(got.Payload, &body); err != nil {
			t.Fatal(err)
		}
		have := map[string]bool{}
		for _, r := range body.Results {
			have[r.MemoryID] = true
		}
		if len(have) != len(want) {
			t.Fatalf("search results %v, want %v", have, want)
		}
		for _, id := range want {
			if !have[id] {
				t.Fatalf("missing %s in %v", id, have)
			}
		}
	}

	get(current.ID, "", current.Reference.Revision, "ok")
	get("session-note", "", "", "ok")
	search("", current.ID, "session-note", "legacy")
	if _, err := h.deps.sessionCoordinator.AssignOwner(ctx, session, "human", "someone-else", sessioncoord.Actor{Admin: true}); err != nil {
		t.Fatal(err)
	}
	get("session-note", "", "", "not_found")
	search("", current.ID, "legacy")

	cfg.Agents = append(cfg.Agents, state.AgentConfig{ID: "build"})
	h.deps.configState.Set(cfg)
	if got := call(methods.MethodMemorySearch, map[string]string{"query": "needle"}); got.OK {
		t.Fatal("multi-agent search accepted missing agentId")
	}
	get(current.ID, "Build", current.Reference.Revision, "ok")
	get(current.ID, "build", "", "not_found")
	get("legacy", "Build", "", "not_found")
	if n, err := memory.AmbiguousGraphAgentCount(ctx, store, []string{"Build", "build"}); err != nil || n != 1 {
		t.Fatalf("quarantine report: %d %v", n, err)
	}
	search("Build", current.ID)
	search("build")
	edited, err := memoryEditorCall(gatewayws.ContextWithConnectionID(ctx, "seed"), h, admin, methods.MethodMemoryPut, fmt.Sprintf(`{"agentId":"Build","id":%q,"text":"unique needle current"}`, current.ID))
	if err != nil {
		t.Fatal(err)
	}
	next := edited.(methods.MemoryPutResult).Record
	get(current.ID, "Build", current.Reference.Revision, "not_found")
	get(next.ID, "Build", next.Reference.Revision, "ok")
	if _, err := h.deps.userProfiles.EnsureForIdentity(strings.Repeat("b", 64)); err != nil {
		t.Fatal(err)
	}
	search("Build")
	if got := call(methods.MethodMemoryGet, map[string]any{"agentId": "Build", "reference": next.Reference}); got.OK {
		t.Fatal("non-admin retained private admission after sole-resident revocation")
	}
	if _, err := h.handleMemorySearch(ctx, gatewayControlRPCInbound(gatewayws.ControlPrincipal{}, protocol.RequestFrame{Method: methods.MethodMemorySearch, Params: json.RawMessage(`{"query":"needle","agentId":"Build"}`)})); err == nil {
		t.Fatal("unauthenticated search succeeded")
	}
}
