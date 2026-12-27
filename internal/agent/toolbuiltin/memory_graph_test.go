package toolbuiltin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"metiq/internal/gateway/methods"
	"metiq/internal/memory"
)

func TestAgentGraphToolsAdmissionAndOwnership(t *testing.T) {
	t.Parallel()
	b, err := memory.OpenSQLiteBackend(filepath.Join(t.TempDir(), "graph.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := b.Close(); err != nil {
			t.Error(err)
		}
	})
	binding := memory.PartitionBinding{OwnerPubKey: "79be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798", AgentID: "Writer"}
	part, err := binding.Key(memory.MemoryRecordScopeUser)
	if err != nil {
		t.Fatal(err)
	}
	writer := memory.GraphActor{ID: "agent:Writer", AgentID: "Writer", PartitionKey: part}
	access := memory.NewMemoryAccess(memory.AccessBinding{PartitionBinding: binding, Agents: []string{"Writer", "writer"}})
	ctx := memory.WithMemoryAccess(memory.WithMemoryWriteActor(t.Context(), writer), access)
	seed := func(id string, a memory.GraphActor) memory.MemoryRecord {
		if err := b.WriteMemoryRecord(memory.WithMemoryWriteActor(t.Context(), a), memory.MemoryRecord{ID: id, Scope: memory.MemoryRecordScopeUser, Text: "Fact " + id}); err != nil {
			t.Fatal(err)
		}
		r, ok, err := b.GetMemoryRecord(t.Context(), id)
		if !ok || err != nil {
			t.Fatalf("get %s: %v", id, err)
		}
		return r
	}
	src, dst := seed("source", writer), seed("target", writer)
	other := writer
	other.ID, other.AgentID = "agent:writer", "writer"
	hidden := seed("private", other)
	put, remove, graph := MemoryLinkPutTool(b), MemoryLinkRemoveTool(b), MemoryGraphTool(b)
	create := func(target string) map[string]any {
		return map[string]any{"source_id": src.LineageID, "target_id": target, "type": "supports"}
	}
	callPut := func(args map[string]any) methods.MemoryGraphEdge {
		raw, err := put(ctx, args)
		if err != nil {
			t.Fatal(err)
		}
		var v methods.MemoryLinkPutResult
		if err := json.Unmarshal([]byte(raw), &v); err != nil {
			t.Fatal(err)
		}
		return v.Edge
	}
	for _, args := range []map[string]any{create(hidden.LineageID), create("missing")} {
		raw, err := put(ctx, args)
		if raw != "" || !errors.Is(err, memory.ErrGraphNotFound) {
			t.Fatalf("hidden/missing create: %q %v", raw, err)
		}
	}
	if _, err := put(memory.WithMemoryAccess(t.Context(), access), create(dst.LineageID)); !errors.Is(err, memory.ErrGraphForbidden) {
		t.Fatalf("missing write actor: %v", err)
	}
	unbound := writer
	unbound.PartitionKey = ""
	if _, err := put(memory.WithMemoryWriteActor(ctx, unbound), create(dst.LineageID)); !errors.Is(err, memory.ErrGraphForbidden) {
		t.Fatalf("unbound writer: %v", err)
	}
	unbound.PartitionKey, err = binding.Key(memory.MemoryRecordScopeAgent)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := put(memory.WithMemoryWriteActor(ctx, unbound), create(dst.LineageID)); !errors.Is(err, memory.ErrGraphNotFound) {
		t.Fatalf("wrong write partition: %v", err)
	}
	for _, k := range []string{"actor_id", "agent_id", "partition_key", "producer", "session_id", "source", "taint", "review"} {
		args := create(dst.LineageID)
		args[k] = "spoof"
		if _, err := put(ctx, args); err == nil {
			t.Fatalf("accepted %s", k)
		}
	}
	e := callPut(create(dst.LineageID))
	if e.ID == "" || e.Revision == "" || e.Confidence != 1 || e.State != "active" || e.Provenance.Actor != writer.ID || e.Provenance.Kind != "agent" {
		t.Fatalf("bad explicit edge: %+v", e)
	}
	fixtureEdge := func(id string, a memory.GraphActor, cl memory.GraphSourceClass, state memory.LinkState, target string, evidence []memory.GraphEvidence) {
		a.Admin = true
		_, err := b.ApplyGraphMutation(t.Context(), memory.GraphMutation{Change: memory.PutGraphLink{
			Link:     memory.MemoryLink{LinkID: id, Kind: memory.LinkSupports, PartitionKey: part, SrcLineageID: src.LineageID, DstLineageID: target, Producer: string(cl), AssertionKey: id},
			Revision: memory.MemoryLinkRevision{LinkID: id, RevisionID: id + "-rev", State: state, Confidence: 1, CreatedAt: time.Now(), Provenance: memory.GraphProvenance{SourceClass: cl, ActorID: a.ID, Evidence: evidence}},
		}}, a)
		if err != nil {
			t.Fatal(err)
		}
	}
	fixtureEdge("foreign", other, memory.GraphSourceAgent, memory.LinkActive, dst.LineageID, nil)
	fixtureEdge("operator", memory.GraphActor{ID: "operator:test", PartitionKey: part}, memory.GraphSourceOperator, memory.LinkActive, dst.LineageID, nil)
	fixtureEdge("proposal", memory.GraphActor{ID: "system:model", PartitionKey: part}, memory.GraphSourceModel, memory.LinkProposed, dst.LineageID, nil)
	fixtureEdge("hidden-edge", writer, memory.GraphSourceAgent, memory.LinkActive, hidden.LineageID, nil)
	fixtureEdge("hidden-evidence", writer, memory.GraphSourceAgent, memory.LinkActive, dst.LineageID, []memory.GraphEvidence{{RecordID: hidden.ID, Role: memory.EvidenceSupport}})
	for _, id := range []string{"foreign", "operator", "proposal", "hidden-edge", "hidden-evidence", "missing"} {
		args := map[string]any{"id": id, "expected_revision": "wrong"}
		for _, tool := range []func(context.Context, map[string]any) (string, error){put, remove} {
			raw, err := tool(ctx, args)
			if raw != "" || !errors.Is(err, memory.ErrGraphNotFound) {
				t.Fatalf("edit %s: %q %v", id, raw, err)
			}
		}
	}
	if _, err := put(ctx, map[string]any{"id": "proposal", "expected_revision": "proposal-rev", "review": "active"}); err == nil {
		t.Fatal("proposal approval accepted")
	}
	for _, k := range []string{"cursor", "include_proposed", "agent_id"} {
		if _, err := graph(ctx, map[string]any{k: "spoof"}); err == nil {
			t.Fatalf("accepted %s", k)
		}
	}
	getGraph := func(id string) string {
		raw, err := graph(ctx, map[string]any{"root": map[string]any{"kind": "lineage", "id": id}})
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	if a, b := getGraph(hidden.LineageID), getGraph("missing"); a != b {
		t.Fatalf("hidden graph differs from missing: %s / %s", a, b)
	}
	shown := getGraph(src.LineageID)
	for _, secret := range []string{"private", "proposal", "hidden-edge", "hidden-evidence", "partition_key", "assertion_key"} {
		if strings.Contains(shown, secret) {
			t.Fatalf("graph disclosed %s: %s", secret, shown)
		}
	}
	newer := callPut(map[string]any{"id": e.ID, "expected_revision": e.Revision, "confidence": 0.5})
	if newer.ID != e.ID || newer.Revision == e.Revision || newer.Confidence != .5 || newer.Provenance.Actor != writer.ID {
		t.Fatalf("not a revision: %+v", newer)
	}
	var clash *memory.GraphEditConflict
	if _, err := remove(ctx, map[string]any{"id": e.ID, "expected_revision": e.Revision}); !errors.As(err, &clash) || clash.Current != newer.Revision {
		t.Fatalf("stale assertion: %v", err)
	}
	args := map[string]any{"id": e.ID, "expected_revision": newer.Revision}
	raw, err := remove(ctx, args)
	if err != nil {
		t.Fatal(err)
	}
	var terminal methods.MemoryLinkRemoveResult
	if err := json.Unmarshal([]byte(raw), &terminal); err != nil {
		t.Fatal(err)
	}
	if !terminal.Removed || terminal.Revision == newer.Revision {
		t.Fatalf("no terminal revision: %s", raw)
	}
	args["expected_revision"] = terminal.Revision
	if repeat, err := remove(ctx, args); err != nil || repeat != raw {
		t.Fatalf("terminal repeat: %s %v", repeat, err)
	}
	if strings.Contains(getGraph(src.LineageID), e.ID) {
		t.Fatal("removed edge is visible")
	}
}

func TestAgentLinkCommitRechecksSessionAdmission(t *testing.T) {
	t.Parallel()
	b, err := memory.OpenSQLiteBackend(filepath.Join(t.TempDir(), "graph.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	binding := memory.PartitionBinding{AgentID: "main", SessionID: "test-session"}
	key, err := binding.Key(memory.MemoryRecordScopeLocal)
	if err != nil {
		t.Fatal(err)
	}
	ctx := memory.WithMemoryWriteActor(t.Context(), memory.GraphActor{ID: "agent:main", AgentID: "main", PartitionKey: key, SessionID: binding.SessionID})
	var ids []string
	for _, id := range []string{"source", "target"} {
		if err := b.WriteMemoryRecord(ctx, memory.MemoryRecord{ID: id, Text: id, Scope: memory.MemoryRecordScopeLocal}); err != nil {
			t.Fatal(err)
		}
		r, ok, err := b.GetMemoryRecord(ctx, id)
		if !ok || err != nil {
			t.Fatalf("get %s: %v", id, err)
		}
		ids = append(ids, r.LineageID)
	}
	allow, entered := false, 0
	ctx = memory.WithMemoryAccess(ctx, memory.NewMemoryAccess(memory.AccessBinding{PartitionBinding: binding, Agents: []string{"main"},
		SessionAllows: func(context.Context, string) bool { return true }, // Read checks precede the sharing transition.
		WithSessionWrites: func(_ context.Context, sessions []string, commit func() error) error {
			entered++
			if len(sessions) != 1 || sessions[0] != binding.SessionID {
				t.Fatalf("unfenced source sessions: %v", sessions)
			}
			if !allow {
				return memory.ErrGraphForbidden
			}
			return commit()
		},
	}))
	args := map[string]any{"source_id": ids[0], "target_id": ids[1], "type": "supports"}
	if raw, err := MemoryLinkPutTool(b)(ctx, args); raw != "" || !errors.Is(err, memory.ErrGraphNotFound) || entered != 1 {
		t.Fatalf("revocation at commit: %q %v (%d guards)", raw, err, entered)
	}
	p, err := memory.ReadAgentMemoryGraph(ctx, b, memory.GraphQuery{RootKind: "lineage", RootID: ids[0]})
	if err != nil || len(p.Edges) != 0 {
		t.Fatalf("revoked mutation committed: %+v %v", p, err)
	}
	allow = true
	if _, err := MemoryLinkPutTool(b)(ctx, args); err != nil || entered != 2 {
		t.Fatalf("admitted mutation: %v (%d guards)", err, entered)
	}
}

func TestAgentGraphToolBoundedPage(t *testing.T) {
	t.Parallel()
	b, err := memory.OpenSQLiteBackend(filepath.Join(t.TempDir(), "graph.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	binding := memory.PartitionBinding{AgentID: "main", SessionID: "local"}
	part, err := binding.Key(memory.MemoryRecordScopeLocal)
	if err != nil {
		t.Fatal(err)
	}
	ctx := memory.WithMemoryAccess(t.Context(), memory.NewMemoryAccess(memory.AccessBinding{PartitionBinding: binding, Agents: []string{"main"}}))
	actor := memory.GraphActor{ID: "agent:main", AgentID: "main", SessionID: "local", PartitionKey: part}
	ctx = memory.WithMemoryWriteActor(ctx, actor)
	var records []memory.MemoryRecord
	for i := 0; i < methods.MemoryGraphDefaultLimit+3; i++ {
		id := fmt.Sprintf("record-%03d", i)
		if err := b.WriteMemoryRecord(ctx, memory.MemoryRecord{ID: id, Scope: memory.MemoryRecordScopeLocal, Text: id}); err != nil {
			t.Fatal(err)
		}
		r, ok, err := b.GetMemoryRecord(ctx, id)
		if !ok || err != nil {
			t.Fatalf("get %s: %v", id, err)
		}
		records = append(records, r)
	}
	raw, err := MemoryGraphTool(b)(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	var out agentGraphResult
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Nodes) != methods.MemoryGraphDefaultLimit || out.Omitted.Nodes != 3 || !out.Truncated || out.NextCursor != "" || out.Omitted.Edges != 0 || out.Omitted.Evidence != 0 {
		t.Fatalf("bad page/counts: nodes=%d omitted=%+v truncated=%t", len(out.Nodes), out.Omitted, out.Truncated)
	}
	root := map[string]any{"kind": "lineage", "id": records[0].LineageID}
	read := func(kind string) agentGraphResult {
		t.Helper()
		raw, err := MemoryGraphTool(b)(ctx, map[string]any{"root": root, "link_types": []string{kind}})
		if err != nil {
			t.Fatal(err)
		}
		var p agentGraphResult
		if err := json.Unmarshal([]byte(raw), &p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	fixture := func(id string, target int, kind memory.LinkKind, evidence []memory.GraphEvidence) {
		t.Helper()
		_, err := b.ApplyGraphMutation(ctx, memory.GraphMutation{Change: memory.PutGraphLink{
			Link:     memory.MemoryLink{LinkID: id, Kind: kind, PartitionKey: part, SrcLineageID: records[0].LineageID, DstLineageID: records[target].LineageID, Producer: "agent", AssertionKey: id},
			Revision: memory.MemoryLinkRevision{LinkID: id, RevisionID: id + "-rev", State: memory.LinkActive, Confidence: 1, CreatedAt: time.Now(), Provenance: memory.GraphProvenance{SourceClass: memory.GraphSourceAgent, ActorID: actor.ID, Evidence: evidence}},
		}}, actor)
		if err != nil {
			t.Fatal(err)
		}
	}
	var evidence []memory.GraphEvidence
	for i := 1; i <= 33; i++ {
		fixture(fmt.Sprintf("edge-%02d", i), i, memory.LinkRelatedTo, nil)
		evidence = append(evidence, memory.GraphEvidence{RecordID: records[i].ID, Role: memory.EvidenceSupport})
	}
	fixture("evidence-edge", 1, memory.LinkSupports, evidence)
	if p := read("related_to"); !p.Truncated || len(p.Nodes) != 33 || len(p.Edges) != 17 || p.Omitted.Nodes != 1 || p.Omitted.Edges != 16 {
		t.Fatalf("bad neighbour/page caps: %d nodes %d edges %+v omitted", len(p.Nodes), len(p.Edges), p.Omitted)
	}
	if p := read("supports"); !p.Truncated || len(p.Edges) != 1 || len(p.Edges[0].Provenance.Evidence) != 32 || p.Omitted.Evidence != 1 {
		t.Fatalf("bad evidence cap: %+v", p)
	}
}
