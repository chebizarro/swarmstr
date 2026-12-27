package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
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

type graphDaemonFixture struct {
	handler         controlRPCHandler
	t               *testing.T
	ctx             context.Context
	endpoint, owner string
	store           *memory.HybridIndex
	authority       memory.GraphStore
	maxFrame        int64
}

func startGraphDaemon(t *testing.T, backend string, maxFrame int64, clocks ...func() time.Time) *graphDaemonFixture {
	t.Helper()
	h, store, admin := memoryEditorFixture(t, backend)
	sessions, err := state.NewSessionStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	repo := state.NewDocsRepository(newTestStore(), "graph-fixture")
	h.deps.sessionStore = sessions
	h.deps.docsRepo = repo
	h.deps.sessionCoordinator = sessioncoord.New(repo, sessions)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(cancel)
	names := memoryEditorGatewayMethods(gatewayWSMethods(h.deps.configState.Get()), store)
	clock := time.Now
	if len(clocks) > 0 {
		clock = clocks[0]
	}
	cache := newMemoryRecentCache(clock)
	rt, err := gatewayws.Start(ctx, gatewayws.RuntimeOptions{Addr: "127.0.0.1:0", Methods: names, MethodDescriptors: methods.MethodDescriptors(names), ExactMethods: true, MemoryHistory: true,
		MaxPayloadSize: maxFrame, TrustedProxies: []string{"127.0.0.1"},
		HandleRequest: gatewayWSControlHandler(func(ctx context.Context, in nostruntime.ControlRPCInbound) (nostruntime.ControlRPCResult, error) {
			return h.Handle(context.WithValue(ctx, memoryRecentCacheKey{}, cache), in)
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		stop, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := rt.Shutdown(stop); err != nil {
			t.Error(err)
		}
	})
	return &graphDaemonFixture{handler: h, t: t, ctx: ctx, endpoint: "ws://" + rt.Addr() + "/ws", owner: admin.Subject, store: store, authority: memory.MemoryEditorAuthority(store).(memory.GraphStore), maxFrame: maxFrame}
}

type graphSocket struct {
	f    *graphDaemonFixture
	conn *websocket.Conn
	seq  int
}

func (f *graphDaemonFixture) dial(scope string) *graphSocket {
	f.t.Helper()
	headers := http.Header{"X-Metiq-Trusted-Auth": {"true"}, "X-Metiq-Proxy-User": {f.owner}}
	c, _, err := websocket.Dial(f.ctx, f.endpoint, &websocket.DialOptions{HTTPHeader: headers})
	if err != nil {
		f.t.Fatal(err)
	}
	c.SetReadLimit(1 << 20) // hello-ok advertises the complete daemon catalog.
	f.t.Cleanup(func() { _ = c.CloseNow() })
	var challenge struct{ Payload struct{ Nonce string } }
	if err := wsjson.Read(f.ctx, c, &challenge); err != nil || challenge.Payload.Nonce == "" {
		f.t.Fatalf("challenge: %+v %v", challenge, err)
	}
	s := &graphSocket{f: f, conn: c}
	scopes := []string{scope}
	if scope == "operator.admin" {
		scopes = append(scopes, "operator.read")
	}
	hello := s.call("connect", map[string]any{"minProtocol": 4, "maxProtocol": 4, "client": map[string]string{"id": "metiq-cli", "mode": "local", "version": "test", "platform": "test"}, "role": "operator", "scopes": scopes, "auth": map[string]string{"nonce": challenge.Payload.Nonce}})
	if !hello.OK {
		f.t.Fatalf("connect: %+v", hello.Error)
	}
	return s
}
func (s *graphSocket) call(method string, params any) protocol.ResponseFrame {
	s.f.t.Helper()
	s.seq++
	body, err := json.Marshal(params)
	if err != nil {
		s.f.t.Fatal(err)
	}
	id := fmt.Sprint(s.seq)
	if err := wsjson.Write(s.f.ctx, s.conn, protocol.RequestFrame{Type: "req", ID: id, Method: method, Params: body}); err != nil {
		s.f.t.Fatal(err)
	}
	for {
		_, raw, err := s.conn.Read(s.f.ctx)
		if err != nil {
			s.f.t.Fatal(err)
		}
		var frame protocol.ResponseFrame
		if err := json.Unmarshal(raw, &frame); err != nil {
			s.f.t.Fatal(err)
		}
		if frame.Type == "res" && frame.ID == id {
			if frame.OK && s.seq > 1 && s.f.maxFrame > 0 && int64(len(raw)) >= s.f.maxFrame {
				s.f.t.Fatalf("response is %d bytes (limit %d)", len(raw), s.f.maxFrame)
			}
			return frame
		}
	}
}
func graphPayload[T any](t *testing.T, frame protocol.ResponseFrame) T {
	t.Helper()
	var v T
	if !frame.OK {
		t.Fatalf("request failed: %+v", frame.Error)
	}
	if err := json.Unmarshal(frame.Payload, &v); err != nil {
		t.Fatal(err)
	}
	return v
}
func graphErrorCode(t *testing.T, f protocol.ResponseFrame, want string) {
	t.Helper()
	if f.OK || f.Error == nil || f.Error.Code != protocol.ErrorCodeInvalidRequest {
		t.Fatalf("expected INVALID_REQUEST/%s: %+v", want, f.Error)
	}
	value, _ := json.Marshal(f.Error.Details)
	var detail map[string]any
	_ = json.Unmarshal(value, &detail)
	if detail["code"] != want {
		t.Fatalf("details=%s, want %s", value, want)
	}
}
func (f *graphDaemonFixture) record(id, agent string, tags ...string) memory.MemoryRecord {
	f.t.Helper()
	key, _ := (memory.PartitionBinding{OwnerPubKey: f.owner}).Key(memory.MemoryRecordScopeUser)
	actor := memory.GraphActor{ID: "agent:" + agent, AgentID: agent, PartitionKey: key}
	if err := f.store.WriteMemoryRecord(memory.WithMemoryWriteActor(f.ctx, actor), memory.MemoryRecord{ID: id, Scope: memory.MemoryRecordScopeUser, Text: "record " + id, Tags: tags}); err != nil {
		f.t.Fatal(err)
	}
	r, ok, err := f.store.GetMemoryRecord(f.ctx, id)
	if err != nil || !ok {
		f.t.Fatalf("seed record: %v, %v", ok, err)
	}
	return r
}
func (f *graphDaemonFixture) link(id string, src, dst memory.MemoryRecord, evidence []memory.GraphEvidence) memory.MemoryLinkRevision {
	f.t.Helper()
	actor := memory.GraphActor{ID: "operator:fixture", Admin: true, PartitionKey: src.PartitionKey}
	l := memory.MemoryLink{LinkID: id, Kind: memory.LinkSupports, SrcLineageID: src.LineageID, DstLineageID: dst.LineageID, PartitionKey: src.PartitionKey, Producer: actor.ID, AssertionKey: id}
	rev := memory.MemoryLinkRevision{LinkID: id, RevisionID: id + "-rev", Confidence: 1, State: memory.LinkActive, CreatedAt: time.Now(), Provenance: memory.GraphProvenance{SourceClass: memory.GraphSourceOperator, ActorID: actor.ID, Evidence: evidence}}
	if _, err := f.authority.ApplyGraphMutation(f.ctx, memory.GraphMutation{Change: memory.PutGraphLink{Link: l, Revision: rev}}, actor); err != nil {
		f.t.Fatal(err)
	}
	return rev
}
func graphRoot(id string) map[string]any {
	return map[string]any{"agentId": "main", "root": methods.MemoryGraphRef{Kind: "lineage", ID: id}}
}
func graphBackends(t *testing.T, fn func(*testing.T, string)) {
	for _, b := range []string{"sqlite", "json-fts"} {
		t.Run(b, func(t *testing.T) { fn(t, b) })
	}
}

// Simulate a forget committing while the second filesystem lookup is in
// progress. Neither a first page nor a continuation may deliver that proof.
func TestMemoryGraphForgetDuringWorkspaceValidation(t *testing.T) {
	graphBackends(t, func(t *testing.T, engine string) {
		for _, page := range []string{"initial", "continuation"} {
			t.Run(page, func(t *testing.T) {
				f := startGraphDaemon(t, engine, 0)
				row := f.record("forget-workspace", "main")
				f.record("other-workspace", "main")
				p := gatewayws.ControlPrincipal{Authenticated: true, Role: "operator", Subject: f.owner, PubKey: f.owner, Scopes: []string{protocol.MethodScopeOperatorAdmin, protocol.MethodScopeOperatorRead}}
				ctx := gatewayws.ContextWithControlPrincipal(gatewayws.ContextWithConnectionID(f.ctx, "workspace-proof"), p)
				ctx = context.WithValue(ctx, memoryRecentCacheKey{}, newMemoryRecentCache(time.Now))
				params := map[string]any{"agentId": "main", "limit": 1}
				call := func(lookup func(state.ConfigDoc, string) string) (nostruntime.ControlRPCResult, error) {
					raw, err := json.Marshal(params)
					if err != nil {
						t.Fatal(err)
					}
					return f.handler.handleMemoryGraphWithWorkspace(ctx, nostruntime.ControlRPCInbound{Params: raw}, lookup)
				}
				if page == "continuation" {
					first, err := call(f.handler.memoryWorkspaceID)
					if err != nil {
						t.Fatal(err)
					}
					cursor := first.Result.(methods.MemoryGraphResult).NextCursor
					if cursor == "" {
						t.Fatal("expected continuation from first page")
					}
					params["cursor"] = cursor
				}
				calls := 0
				out, err := call(func(cfg state.ConfigDoc, id string) string {
					calls++
					if calls == 2 {
						actor := memory.GraphActor{ID: "operator:fixture", Admin: true, ManualOperator: true, AgentID: "main"}
						if _, retired, err := memory.ForgetMemoryVersion(ctx, f.store, f.handler.gatewayMemoryAccess(ctx, p, "main"), actor, row.ID, row.TextRevision()); err != nil || !retired {
							t.Fatalf("forget did not retire the head: %v, %v", retired, err)
						}
					}
					return f.handler.memoryWorkspaceID(cfg, id)
				})
				if calls != 2 || err == nil || out.Result != nil || (page == "continuation" && !errors.Is(err, errMemoryCursorStale)) {
					t.Fatalf("stale graph response: workspace checks=%d, payload type=%T, error=%v", calls, out.Result, err)
				}
			})
		}
	})
}

func TestMemoryGraphHidesEdgeToInvisibleRecord(t *testing.T) {
	graphBackends(t, func(t *testing.T, b string) {
		f := startGraphDaemon(t, b, 0)
		root := f.record("root", "main")
		hidden := f.record("hidden", "other")
		visible := f.record("visible", "main")
		f.link("hidden-edge", root, hidden, nil)
		f.link("hidden-evidence", root, visible, []memory.GraphEvidence{{RecordID: hidden.ID, Role: memory.EvidenceSupport}})
		f.link("visible-edge", root, visible, nil)
		c := f.dial("operator.read")
		page := graphPayload[methods.MemoryGraphResult](t, c.call(methods.MethodMemoryGraphGet, graphRoot(root.LineageID)))
		if len(page.Nodes) != 2 || len(page.Edges) != 1 || page.Edges[0].ID != "visible-edge" || page.Truncated || page.NextCursor != "" {
			t.Fatalf("wrong authorized page: %+v", page)
		}
		actual := c.call(methods.MethodMemoryGraphGet, graphRoot(hidden.LineageID))
		missing := c.call(methods.MethodMemoryGraphGet, graphRoot("missing"))
		if !actual.OK || !missing.OK || string(actual.Payload) != string(missing.Payload) || string(actual.Payload) != `{"nodes":[],"edges":[],"truncated":false}` {
			t.Fatalf("hidden/missing mismatch: %+v vs %+v", actual, missing)
		}
	})
}

func TestMemoryGraphPagesLargeNeighbourhood(t *testing.T) {
	graphBackends(t, func(t *testing.T, b string) {
		f := startGraphDaemon(t, b, 0)
		root := f.record("hub", "main")
		const total = 38
		for i := 0; i < total; i++ {
			peer := f.record(fmt.Sprintf("peer-%02d", i), "main")
			if i%2 == 0 {
				f.link(fmt.Sprintf("edge-%02d", i), root, peer, nil)
			} else {
				f.link(fmt.Sprintf("edge-%02d", i), peer, root, nil)
			}
		}
		c := f.dial("operator.read")
		params := graphRoot(root.LineageID)
		params["limit"] = 7
		page := graphPayload[methods.MemoryGraphResult](t, c.call(methods.MethodMemoryGraphGet, params))
		first := page.NextCursor
		if first == "" || !page.Truncated {
			t.Fatal("expected cursor and visible fan-out truncation")
		}
		params["cursor"] = first
		cross := f.dial("operator.read")
		graphErrorCode(t, cross.call(methods.MethodMemoryGraphGet, params), "MEMORY_CURSOR_STALE")
		params["depth"] = 2
		graphErrorCode(t, c.call(methods.MethodMemoryGraphGet, params), "MEMORY_CURSOR_STALE")
		delete(params, "depth")
		var ids []string
		for i := 0; page.NextCursor != ""; i++ {
			if i > 20 {
				t.Fatal("cursor did not reach completion")
			}
			params["cursor"] = page.NextCursor
			page = graphPayload[methods.MemoryGraphResult](t, c.call(methods.MethodMemoryGraphGet, params))
			refs := map[methods.MemoryGraphRef]bool{}
			for _, n := range page.Nodes {
				refs[n.MemoryGraphRef] = true
			}
			for _, e := range page.Edges {
				if !refs[e.Source] || !refs[e.Target] {
					t.Fatalf("missing endpoint stubs: %+v", e)
				}
				ids = append(ids, e.ID)
			}
			if !page.Truncated {
				t.Fatal("lost truncation indicator on continuation")
			}
		}
		want := make([]string, 32)
		for i := range want {
			want[i] = fmt.Sprintf("edge-%02d", i)
		}
		if !slices.Equal(ids, want) {
			t.Fatalf("unstable, missing or repeated edges: got %v want %v", ids, want)
		}
		f.record("new-head", "main")
		params["cursor"] = first
		graphErrorCode(t, c.call(methods.MethodMemoryGraphGet, params), "MEMORY_CURSOR_STALE")
	})
}

func TestMemoryLinkRequiresAdmin(t *testing.T) {
	graphBackends(t, func(t *testing.T, b string) {
		f := startGraphDaemon(t, b, 0)
		src, dst := f.record("source", "main"), f.record("target", "main")
		reader := f.dial("operator.read")
		for method, params := range map[string]any{
			methods.MethodMemoryLinkPut:       map[string]any{"agentId": "main", "sourceId": src.LineageID, "targetId": dst.LineageID, "type": "supports"},
			methods.MethodMemoryLinkRemove:    map[string]any{"agentId": "main", "id": "x", "expectedRevision": "r"},
			methods.MethodMemoryEntityResolve: map[string]any{"agentId": "main", "operation": "undo", "decisionId": "x"},
		} {
			graphErrorCode(t, reader.call(method, params), "METHOD_SCOPE_REQUIRED")
		}
		graphErrorCode(t, reader.call(methods.MethodMemoryGraphGet, map[string]any{"agentId": "main", "includeProposed": true}), "MEMORY_FORBIDDEN")
		// The dispatcher must still enforce admin if the transport doesn't
		// enforce method scopes for this principal.
		principal := gatewayws.ControlPrincipal{Role: "operator", Authenticated: true, Subject: f.owner, PubKey: f.owner, Scopes: []string{"operator.read"}}
		ctx := gatewayws.ContextWithConnectionID(f.ctx, "unenforced")
		_, err := memoryEditorCall(ctx, f.handler, principal, methods.MethodMemoryLinkPut, fmt.Sprintf(`{"agentId":"main","sourceId":%q,"targetId":%q,"type":"supports"}`, src.LineageID, dst.LineageID))
		if !errors.Is(err, errMemoryEditorForbidden) {
			t.Fatalf("handler did not require admin: %v", err)
		}

	})
}

func TestMemoryLinkEditSupersedesNotRewrites(t *testing.T) {
	graphBackends(t, func(t *testing.T, b string) {
		f := startGraphDaemon(t, b, 0)
		src, dst := f.record("source", "main"), f.record("target", "main")
		c := f.dial("operator.admin")
		first := graphPayload[methods.MemoryLinkPutResult](t, c.call(methods.MethodMemoryLinkPut, map[string]any{"agentId": "main", "sourceId": src.LineageID, "targetId": dst.LineageID, "type": "supports", "confidence": 0.8})).Edge
		req := map[string]any{"agentId": "main", "id": first.ID, "expectedRevision": first.Revision, "confidence": 0.4}
		second := graphPayload[methods.MemoryLinkPutResult](t, c.call(methods.MethodMemoryLinkPut, req)).Edge
		if second.ID != first.ID || second.Revision == first.Revision || second.Confidence != 0.4 || second.Source != first.Source || second.Target != first.Target || second.Provenance.Actor != first.Provenance.Actor {
			t.Fatalf("unexpected successor: %+v -> %+v", first, second)
		}
		stale := c.call(methods.MethodMemoryLinkPut, req)
		if stale.OK || stale.Error == nil || stale.Error.Code != protocol.ErrorCodeInvalidRequest {
			t.Fatalf("stale update: %+v", stale.Error)
		}
		raw, _ := json.Marshal(stale.Error.Details)
		var details map[string]any
		_ = json.Unmarshal(raw, &details)
		if details["resource"] != "memory.link" || details["expected_event"] != first.Revision || details["current_event"] != second.Revision {
			t.Fatalf("wrong conflict: %s", raw)
		}
		current := graphPayload[methods.MemoryGraphResult](t, c.call(methods.MethodMemoryGraphGet, graphRoot(src.LineageID)))
		if len(current.Edges) != 1 || current.Edges[0].Revision != second.Revision {
			t.Fatalf("wrong current graph: %+v", current)
		}
		remove := map[string]any{"agentId": "main", "id": first.ID, "expectedRevision": second.Revision}
		removed := graphPayload[methods.MemoryLinkRemoveResult](t, c.call(methods.MethodMemoryLinkRemove, remove))
		if !removed.Removed || removed.ID != first.ID || removed.Revision == second.Revision {
			t.Fatalf("not terminal successor: %+v", removed)
		}
		remove["expectedRevision"] = removed.Revision
		if again := graphPayload[methods.MemoryLinkRemoveResult](t, c.call(methods.MethodMemoryLinkRemove, remove)); again != removed {
			t.Fatalf("retry rewrote terminal state: %+v", again)
		}
		current = graphPayload[methods.MemoryGraphResult](t, c.call(methods.MethodMemoryGraphGet, graphRoot(src.LineageID)))
		if len(current.Edges) != 0 {
			t.Fatalf("terminal link still visible: %+v", current.Edges)
		}
	})
}

func TestMemoryGraphBoundedEvidence(t *testing.T) {
	graphBackends(t, func(t *testing.T, b string) {
		f := startGraphDaemon(t, b, 0)
		src, dst := f.record("source", "main"), f.record("target", "main")
		var ev []memory.GraphEvidence
		var ids []string
		for i := 36; i >= 0; i-- {
			r := f.record(fmt.Sprintf("evidence-%02d", i), "main")
			ev = append(ev, memory.GraphEvidence{RecordID: r.ID, Role: memory.EvidenceSupport})
			ids = append(ids, r.ID)
		}
		slices.Sort(ids)
		f.link("asserted", src, dst, ev)
		c := f.dial("operator.read")
		got := graphPayload[methods.MemoryGraphResult](t, c.call(methods.MethodMemoryGraphGet, graphRoot(src.LineageID)))
		if len(got.Edges) != 1 {
			t.Fatalf("expected one edge: %+v", got.Edges)
		}
		p := got.Edges[0].Provenance
		if p.EvidenceCount != len(ids) || !p.EvidenceTruncated || !slices.Equal(p.Evidence, ids[:32]) {
			t.Fatalf("wrong evidence projection: %+v", p)
		}
	})
}

func TestMemoryGraphFrameResourceLimit(t *testing.T) {
	f := startGraphDaemon(t, "sqlite", 4096)
	tags := make([]string, 64)
	for i := range tags {
		tags[i] = fmt.Sprintf("%02d%s", i, strings.Repeat("x", 130))
	}
	src := f.record("source", "main", tags...)
	c := f.dial("operator.read")
	graphErrorCode(t, c.call(methods.MethodMemoryGraphGet, graphRoot(src.LineageID)), "MEMORY_RESOURCE_LIMIT")
	got := graphPayload[methods.MemoryGraphResult](t, c.call(methods.MethodMemoryGraphGet, graphRoot("missing")))
	if got.NextCursor != "" || len(got.Nodes) > 0 {
		t.Fatalf("unexpected empty page: %+v", got)
	}
}

func TestMemoryEntityResolveDaemon(t *testing.T) {
	graphBackends(t, func(t *testing.T, b string) {
		f := startGraphDaemon(t, b, 0)
		a, z := f.record("alpha", "main"), f.record("zulu", "main")
		evidence := f.sessionRecord("assignment-evidence", "assignment-session", f.owner)
		seed := func(row memory.MemoryRecord, id string) string {
			actor := memory.GraphActor{ID: "system:entity-test", Admin: true, PartitionKey: row.PartitionKey}
			p := memory.GraphProvenance{SourceClass: memory.GraphSourceModel, ActorID: actor.ID}
			now := time.Now().UTC()
			mention := memory.MemoryMention{ID: "mention-" + id, RecordID: row.ID, Label: row.Text, ByteEnd: len(row.Text), Kind: memory.EntityPerson, Confidence: .9, Provenance: p}
			entity := memory.MemoryEntity{ID: "entity-" + id, PartitionKey: row.PartitionKey, Kind: memory.EntityPerson, CreatedAt: now, Provenance: p}
			assignment := memory.MentionAssignment{RevisionID: "assignment-" + id, MentionID: mention.ID, EntityID: entity.ID, CreatedAt: now, Provenance: p}
			if id == "a" {
				assignment.Provenance.Evidence = []memory.GraphEvidence{{RecordID: evidence.ID, Role: memory.EvidenceSupport}}
			}
			if _, err := f.authority.ApplyGraphMutation(f.ctx, memory.GraphMutation{Change: memory.PutGraphMentions{Mentions: []memory.MemoryMention{mention}, Entity: &entity, Assignments: []memory.MentionAssignment{assignment}}}, actor); err != nil {
				t.Fatal(err)
			}
			return entity.ID
		}
		first, second := seed(a, "a"), seed(z, "z")
		c := f.dial("operator.admin")
		query := func(entity string) methods.MemoryGraphResult {
			return graphPayload[methods.MemoryGraphResult](t, c.call(methods.MethodMemoryGraphGet, map[string]any{"agentId": "main", "root": methods.MemoryGraphRef{Kind: "entity", ID: entity}}))
		}
		if g := query(first); len(g.Edges) != 1 || g.Edges[0].Type != "mentions" || g.Nodes[0].Label == nil || *g.Nodes[0].Label != a.Text {
			t.Fatalf("missing supported entity: %+v", g)
		}
		req := map[string]any{"agentId": "main", "operation": "merge", "targetEntityId": second, "assignments": []methods.MemoryAssignmentSelector{{MentionID: "mention-a", ExpectedRevision: "assignment-a"}}}
		decision := graphPayload[methods.MemoryEntityResolveResult](t, c.call(methods.MethodMemoryEntityResolve, req))
		if decision.EntityID != second || decision.Changed != 1 || decision.DecisionID == "" {
			t.Fatalf("bad merge: %+v", decision)
		}
		if g := query(first); len(g.Nodes) != 0 {
			t.Fatalf("entity still visible without support: %+v", g)
		}
		g := query(second)
		if len(g.Edges) != 2 {
			t.Fatalf("merge didn't reassign mention: %+v", g)
		}
		var rev string
		for _, e := range g.Edges {
			if e.ID == "mention-a" {
				rev = e.Revision
			}
		}
		if rev == "" || rev == "assignment-a" {
			t.Fatal("assignment did not advance")
		}
		undo := graphPayload[methods.MemoryEntityResolveResult](t, c.call(methods.MethodMemoryEntityResolve, map[string]any{"agentId": "main", "operation": "undo", "decisionId": decision.DecisionID}))
		if undo.Changed != 1 || len(query(first).Edges) != 1 || len(query(second).Edges) != 1 {
			t.Fatal("undo did not restore original support")
		}
		reader := f.dial("operator.read")
		firstRoot := map[string]any{"agentId": "main", "root": methods.MemoryGraphRef{Kind: "entity", ID: first}}
		if result := graphPayload[methods.MemoryGraphResult](t, reader.call(methods.MethodMemoryGraphGet, firstRoot)); len(result.Edges) != 1 {
			t.Fatal("undo did not restore visible evidence-backed assignment")
		}
		if _, err := f.handler.deps.sessionCoordinator.AssignOwner(f.ctx, "assignment-session", "human", "someone-else", sessioncoord.Actor{Admin: true}); err != nil {
			t.Fatal(err)
		}
		if result := graphPayload[methods.MemoryGraphResult](t, reader.call(methods.MethodMemoryGraphGet, firstRoot)); len(result.Nodes) != 0 || len(result.Edges) != 0 {
			t.Fatal("restored assignment outlived access to its evidence")
		}
		rev = query(first).Edges[0].Revision
		split := graphPayload[methods.MemoryEntityResolveResult](t, c.call(methods.MethodMemoryEntityResolve, map[string]any{"agentId": "main", "operation": "split", "assignments": []methods.MemoryAssignmentSelector{{MentionID: "mention-a", ExpectedRevision: rev}}}))
		if split.Changed != 1 || split.EntityID == first || split.EntityID == second || len(query(split.EntityID).Edges) != 1 || len(query(first).Nodes) != 0 {
			t.Fatalf("wrong split: %+v", split)
		}
	})
}

func TestMemoryGraphVersionHistory(t *testing.T) {
	graphBackends(t, func(t *testing.T, b string) {
		f := startGraphDaemon(t, b, 0)
		c := f.dial("operator.admin")
		old := graphPayload[methods.MemoryPutResult](t, c.call(methods.MethodMemoryPut, map[string]any{"agentId": "main", "text": "original version", "scope": "user"})).Record
		current := graphPayload[methods.MemoryPutResult](t, c.call(methods.MethodMemoryPut, map[string]any{"agentId": "main", "id": old.ID, "text": "successor version"})).Record
		q := graphRoot(old.LineageID)
		q["history"] = true
		result := graphPayload[methods.MemoryGraphResult](t, c.call(methods.MethodMemoryGraphGet, q))
		if len(result.Nodes) != 2 || len(result.Edges) != 1 {
			t.Fatalf("history missing versions or edge: %+v", result)
		}
		for _, n := range result.Nodes {
			if n.Kind != "record" || !n.History {
				t.Fatalf("wrong history node: %+v", n)
			}
		}
		e := result.Edges[0]
		if e.Type != "supersedes" || e.Source.ID != current.ID || e.Target.ID != old.ID {
			t.Fatalf("wrong version supersession: %+v", e)
		}
		delete(q, "history")
		live := graphPayload[methods.MemoryGraphResult](t, c.call(methods.MethodMemoryGraphGet, q))
		if len(live.Nodes) != 1 || len(live.Edges) != 0 || live.Nodes[0].ID != old.LineageID {
			t.Fatalf("same-lineage history leaked into live graph: %+v", live)
		}
	})
}

func TestMemoryGraphFrameStopsBeforeNextEntry(t *testing.T) {
	f := startGraphDaemon(t, "sqlite", 4096)
	tags := make([]string, 19)
	for i := range tags {
		tags[i] = fmt.Sprintf("%02d%s", i, strings.Repeat("x", 126))
	}
	f.record("source", "main", tags...)
	f.record("target", "main", tags...)
	c := f.dial("operator.read")
	q := map[string]any{"agentId": "main"}
	first := graphPayload[methods.MemoryGraphResult](t, c.call(methods.MethodMemoryGraphGet, q))
	if len(first.Nodes) != 1 || first.NextCursor == "" {
		t.Fatalf("wrong first bounded page (%d nodes, cursor %q)", len(first.Nodes), first.NextCursor)
	}
	q["cursor"] = first.NextCursor
	second := graphPayload[methods.MemoryGraphResult](t, c.call(methods.MethodMemoryGraphGet, q))
	if len(second.Nodes) != 1 || second.NextCursor != "" || first.Nodes[0].ID == second.Nodes[0].ID {
		t.Fatal("omitted entry not delivered exactly once")
	}
}

func TestMemoryGraphCursorEvictionExpiryAndAccessLoss(t *testing.T) {
	var offset atomic.Int64
	start := time.Unix(1800000000, 0)
	f := startGraphDaemon(t, "sqlite", 0, func() time.Time { return start.Add(time.Duration(offset.Load())) })
	f.record("first", "main")
	f.record("second", "main")
	c := f.dial("operator.read")
	params := map[string]any{"agentId": "main", "limit": 1}
	newCursor := func() string {
		t.Helper()
		result := graphPayload[methods.MemoryGraphResult](t, c.call(methods.MethodMemoryGraphGet, params))
		if result.NextCursor == "" {
			t.Fatal("expected cursor")
		}
		return result.NextCursor
	}
	first := newCursor()
	for i := 0; i < 4; i++ {
		newCursor()
	}
	continuation := map[string]any{"agentId": "main", "limit": 1, "cursor": first}
	graphErrorCode(t, c.call(methods.MethodMemoryGraphGet, continuation), "MEMORY_CURSOR_STALE")
	continuation["cursor"] = newCursor()
	offset.Store(int64(time.Minute))
	graphErrorCode(t, c.call(methods.MethodMemoryGraphGet, continuation), "MEMORY_CURSOR_STALE")
	continuation["cursor"] = newCursor()
	if _, err := f.handler.deps.userProfiles.EnsureForIdentity(strings.Repeat("b", 64)); err != nil {
		t.Fatal(err)
	}
	graphErrorCode(t, c.call(methods.MethodMemoryGraphGet, continuation), "MEMORY_CURSOR_STALE")
}

func (f *graphDaemonFixture) sessionRecord(id, session, owner string) memory.MemoryRecord {
	f.t.Helper()
	if err := f.handler.deps.sessionStore.Put(session, state.SessionEntry{SessionID: session, AgentID: "main"}); err != nil {
		f.t.Fatal(err)
	}
	if _, err := f.handler.deps.docsRepo.PutSession(f.ctx, session, state.SessionDoc{Version: 1, SessionID: session}); err != nil {
		f.t.Fatal(err)
	}
	if _, err := f.handler.deps.docsRepo.PutSessionSharing(f.ctx, session, state.SessionSharingDoc{SessionID: session, OwnerSubject: owner, Visibility: sessioncoord.VisibilityDraft}); err != nil {
		f.t.Fatal(err)
	}
	key, _ := (memory.PartitionBinding{OwnerPubKey: f.owner}).Key(memory.MemoryRecordScopeUser)
	actor := memory.GraphActor{ID: "agent:main", AgentID: "main", PartitionKey: key, SessionID: session}
	if err := f.store.WriteMemoryRecord(memory.WithMemoryWriteActor(f.ctx, actor), memory.MemoryRecord{ID: id, Scope: memory.MemoryRecordScopeUser, Text: "session record"}); err != nil {
		f.t.Fatal(err)
	}
	row, found, err := f.store.GetMemoryRecord(f.ctx, id)
	if err != nil || !found || row.Source.SessionID != session {
		f.t.Fatalf("read session fixture: %v %v %+v", found, err, row.Source)
	}
	return row
}
func TestMemoryGraphCursorIgnoresHiddenCommits(t *testing.T) {
	graphBackends(t, func(t *testing.T, backend string) {
		f := startGraphDaemon(t, backend, 0)
		root, visible := f.record("cursor-root", "main"), f.record("cursor-visible", "main")
		f.link("cursor-visible-edge", root, visible, nil)
		c := f.dial("operator.read")
		q := graphRoot(root.LineageID)
		q["limit"] = 1
		first := graphPayload[methods.MemoryGraphResult](t, c.call(methods.MethodMemoryGraphGet, q))
		if len(first.Nodes) != 1 || first.NextCursor == "" {
			t.Fatalf("missing cursor: %+v", first)
		}
		rest := func() []methods.MemoryGraphResult {
			t.Helper()
			var pages []methods.MemoryGraphResult
			for next := first.NextCursor; next != ""; {
				if len(pages) >= 4 {
					t.Fatal("cursor did not terminate")
				}
				q["cursor"] = next
				page := graphPayload[methods.MemoryGraphResult](t, c.call(methods.MethodMemoryGraphGet, q))
				next, page.NextCursor = page.NextCursor, ""
				pages = append(pages, page)
			}
			return pages
		}
		want := rest()
		seedEditorRecord(t, f.store, f.owner, "other", "cursor-other-partition", time.Now(), nil)
		if got := rest(); !reflect.DeepEqual(got, want) {
			t.Fatalf("unreadable partition changed cursor results: %+v", got)
		}

		hidden := f.record("cursor-hidden", "other") // Same user partition as root.
		if hidden.PartitionKey != root.PartitionKey {
			t.Fatal("fixture must share the readable user's partition")
		}
		if got := rest(); !reflect.DeepEqual(got, want) {
			t.Fatalf("unreadable record changed cursor results: %+v", got)
		}
		f.link("cursor-hidden-endpoint", root, hidden, nil)
		f.link("cursor-hidden-evidence", root, visible, []memory.GraphEvidence{{RecordID: hidden.ID, Role: memory.EvidenceSupport}})
		if got := rest(); !reflect.DeepEqual(got, want) {
			t.Fatalf("unreadable edges changed cursor results: %+v", got)
		}

		f.link("cursor-new-visible-edge", root, visible, nil)
		q["cursor"] = first.NextCursor
		graphErrorCode(t, c.call(methods.MethodMemoryGraphGet, q), "MEMORY_CURSOR_STALE")
	})
}

func TestMemoryGraphRevalidatesVisibleRevisions(t *testing.T) {
	graphBackends(t, func(t *testing.T, backend string) {
		f := startGraphDaemon(t, backend, 0)
		root, visible := f.record("proof-root", "main"), f.record("proof-visible", "main")
		edge := f.link("proof-edge", root, visible, nil)
		access := memory.NewMemoryAccess(memory.AccessBinding{Operator: true, PartitionBinding: memory.PartitionBinding{OwnerPubKey: f.owner, AgentID: "main"}})
		read := func() *memory.GraphReadSnapshot {
			t.Helper()
			page, err := memory.ReadMemoryGraphCursor(f.ctx, f.store, memory.GraphQuery{RootKind: "lineage", RootID: root.LineageID}, access, nil)
			if err != nil || len(page.Edges) != 1 {
				t.Fatalf("graph snapshot: %+v, %v", page, err)
			}
			return page.Snapshot
		}
		stale := func(s *memory.GraphReadSnapshot) {
			t.Helper()
			if err := memory.RevalidateMemoryGraph(f.ctx, f.store, s, access); !errors.Is(err, memory.ErrGraphReadChanged) {
				t.Fatalf("visible change after the pinned read: %v", err)
			}
		}
		actor := memory.GraphActor{ID: "operator:fixture", AgentID: "main", Admin: true, PartitionKey: root.PartitionKey}
		before := read()
		if r, err := f.store.UpdateMemoryRecord(memory.WithMemoryWriteActor(f.ctx, actor), root.ID, map[string]any{"pinned": true}); err != nil || r.ID != root.ID || !r.Pinned {
			t.Fatalf("pin fixture: %+v, %v", r, err)
		}
		stale(before)
		before = read()
		if _, err := f.authority.ApplyGraphMutation(f.ctx, memory.GraphMutation{Change: memory.RemoveGraphLink{
			LinkID: edge.LinkID, ExpectedRevisionID: edge.RevisionID, RevisionID: "proof-edge-removed", CreatedAt: time.Now(),
		}}, actor); err != nil {
			t.Fatal(err)
		}
		stale(before)
	})
}

func TestMemoryGraphCursorKeepsOriginalVisibleView(t *testing.T) {
	f := startGraphDaemon(t, "sqlite", 0)
	root, visible := f.record("root", "main"), f.record("visible", "main")
	hidden := f.sessionRecord("hidden", "private-session", "someone-else")
	f.link("one", root, visible, nil)
	f.link("two", root, hidden, nil)
	c := f.dial("operator.read")
	q := graphRoot(root.LineageID)
	q["limit"] = 1
	first := graphPayload[methods.MemoryGraphResult](t, c.call(methods.MethodMemoryGraphGet, q))
	if len(first.Nodes) != 1 || first.NextCursor == "" {
		t.Fatal("did not start a snapshot")
	}
	owner := func(subject string) {
		t.Helper()
		if _, err := f.handler.deps.sessionCoordinator.AssignOwner(f.ctx, "private-session", "human", subject, sessioncoord.Actor{Admin: true}); err != nil {
			t.Fatal(err)
		}
	}
	owner(f.owner)
	// An unrelated hidden commit must not make a grant-only change to the
	// frozen view observable as cursor refusal.
	seedEditorRecord(t, f.store, f.owner, "other", "hidden-after-grant", time.Now(), nil)
	var ids []string
	for i, next := 0, first.NextCursor; next != ""; i++ {
		if i > 8 {
			t.Fatal("cursor did not terminate")
		}
		q["cursor"] = next
		page := graphPayload[methods.MemoryGraphResult](t, c.call(methods.MethodMemoryGraphGet, q))
		for _, e := range page.Edges {
			ids = append(ids, e.ID)
		}
		next = page.NextCursor
	}
	if !slices.Equal(ids, []string{"one"}) {
		t.Fatalf("newly visible link spliced into existing cursor: %v", ids)
	}
	delete(q, "cursor")
	delete(q, "limit")
	updated := graphPayload[methods.MemoryGraphResult](t, c.call(methods.MethodMemoryGraphGet, q))
	if len(updated.Edges) != 2 {
		t.Fatalf("fresh read omitted newly visible edge: %+v", updated)
	}
	q["limit"] = 1
	fresh := graphPayload[methods.MemoryGraphResult](t, c.call(methods.MethodMemoryGraphGet, q))
	owner("someone-else")
	q["cursor"] = fresh.NextCursor
	graphErrorCode(t, c.call(methods.MethodMemoryGraphGet, q), "MEMORY_CURSOR_STALE")
}
