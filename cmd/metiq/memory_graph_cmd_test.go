package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"metiq/internal/gateway/methods"
	"metiq/internal/gateway/protocol"
	"metiq/internal/memory"
)

func TestStandaloneMemoryGraphCommands(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", dir)
	configFile := filepath.Join(dir, "config.json")
	if err := os.WriteFile(configFile, []byte(`{}`), 0600); err != nil {
		t.Fatal(err)
	}
	db := filepath.Join(dir, "memory.sqlite")
	b, err := memory.OpenSQLiteBackendWithRecoveryOptions(db, memory.SQLiteRecoveryOptions{BackupEnabledSet: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	p, err := (memory.PartitionBinding{SessionID: "local"}).Key(memory.MemoryRecordScopeLocal)
	if err != nil {
		t.Fatal(err)
	}
	actor := memory.GraphActor{ID: "agent:main", AgentID: "main", PartitionKey: p, SessionID: "local"}
	ctx := memory.WithMemoryWriteActor(t.Context(), actor)
	for _, id := range []string{"A", "B"} {
		if err := b.WriteMemoryRecord(ctx, memory.MemoryRecord{ID: id, Scope: memory.MemoryRecordScopeLocal, Text: "original " + id}); err != nil {
			t.Fatal(err)
		}
	}
	a, err := b.UpdateMemoryRecord(ctx, "A", map[string]any{"text": "revised source"})
	if err != nil {
		t.Fatal(err)
	}
	target, found, err := b.GetMemoryRecord(ctx, "B")
	if !found || err != nil {
		t.Fatalf("get B: %v", err)
	}
	model := memory.GraphActor{ID: "system:model", PartitionKey: p}
	prov := memory.GraphProvenance{SourceClass: memory.GraphSourceModel, ActorID: model.ID}
	now := time.Now()
	entity := memory.MemoryEntity{ID: "entity", PartitionKey: p, Kind: memory.EntityPerson, CreatedAt: now, Provenance: prov}
	mention := memory.MemoryMention{ID: "mention", RecordID: a.ID, Kind: memory.EntityPerson, Label: a.Text, ByteEnd: len(a.Text), Confidence: 1, Provenance: prov}
	assignment := memory.MentionAssignment{RevisionID: "assignment", MentionID: mention.ID, EntityID: entity.ID, CreatedAt: now, Provenance: prov}
	if _, err := b.ApplyGraphMutation(ctx, memory.GraphMutation{Change: memory.PutGraphMentions{Entity: &entity, Mentions: []memory.MemoryMention{mention}, Assignments: []memory.MentionAssignment{assignment}}}, model); err != nil {
		t.Fatal(err)
	}
	local := func(args ...string) error {
		return runMemory(append(args, "--config", configFile, "--db", db, "--index", filepath.Join(dir, "index.json")))
	}
	read := func(out any, args ...string) {
		t.Helper()
		raw, err := captureStdout(t, func() error { return local(args...) })
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(raw), out); err != nil {
			t.Fatalf("decode %q: %v", raw, err)
		}
	}
	var history methods.MemoryGraphResult
	read(&history, "history", "--root", "lineage:"+a.LineageID)
	if len(history.Nodes) != 2 || len(history.Edges) != 1 || history.Edges[0].Type != "supersedes" {
		t.Fatalf("wrong history: %+v", history)
	}
	put := []string{"link", "put", "--source-id", a.LineageID, "--target-id", target.LineageID, "--type", "supports"}
	if err := local(put...); !errors.Is(err, memory.ErrAuthorityLocked) {
		t.Fatalf("contended SQLite command: %v", err)
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	var link methods.MemoryLinkPutResult
	read(&link, put...)
	if link.Edge.State != "active" || link.Edge.Provenance.Actor != "operator:local-cli" || link.Edge.Provenance.Kind != "operator" {
		t.Fatalf("bad put: %+v", link)
	}
	var graph methods.MemoryGraphResult
	read(&graph, "graph", "--root", "lineage:"+a.LineageID)
	if !slices.ContainsFunc(graph.Edges, func(e methods.MemoryGraphEdge) bool { return e.ID == link.Edge.ID }) {
		t.Fatal("graph omitted new link")
	}
	var revised methods.MemoryLinkPutResult
	read(&revised, "link", "put", "--id", link.Edge.ID, "--expected-revision", link.Edge.Revision, "--confidence", "0.5")
	if revised.Edge.Revision == link.Edge.Revision || revised.Edge.Confidence != .5 {
		t.Fatalf("bad revision: %+v", revised)
	}
	var removed methods.MemoryLinkRemoveResult
	read(&removed, "link", "remove", "--id", link.Edge.ID, "--expected-revision", revised.Edge.Revision)
	if !removed.Removed || removed.ID != link.Edge.ID {
		t.Fatalf("bad removal: %+v", removed)
	}
	var decision methods.MemoryEntityResolveResult
	read(&decision, "entity", "resolve", "--operation", "split", "--assignment", "mention=assignment")
	if decision.Changed != 1 || decision.EntityID == entity.ID || decision.EntityID == "" {
		t.Fatalf("bad split: %+v", decision)
	}
	var undo methods.MemoryEntityResolveResult
	read(&undo, "entity", "resolve", "--operation", "undo", "--decision-id", decision.DecisionID)
	if undo.Changed != 1 || undo.DecisionID == decision.DecisionID {
		t.Fatalf("bad undo: %+v", undo)
	}
}

func TestStandaloneMemoryGraphPortableLock(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", dir)
	path := filepath.Join(dir, "graph.json")
	g, err := memory.OpenJSONGraph(t.Context(), path, memory.JSONGraphLegacySources{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = g.Close() })
	configFile := filepath.Join(dir, "config.json")
	// Exercise daemon-style configured authority selection, not a CLI-only path.
	config, err := json.Marshal(map[string]any{"extra": map[string]any{"memory": map[string]string{"backend": "json-fts", "graph_path": path}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configFile, config, 0600); err != nil {
		t.Fatal(err)
	}
	args := []string{"--config", configFile, "--index", filepath.Join(dir, "index.json")}
	if _, err := captureStdout(t, func() error { return runMemory(append([]string{"graph"}, args...)) }); err != nil {
		t.Fatalf("portable read while writer is open: %v", err)
	}
	if err := runMemory(append([]string{"link", "remove", "--id", "link", "--expected-revision", "rev"}, args...)); !errors.Is(err, memory.ErrAuthorityLocked) {
		t.Fatalf("contended portable command: %v", err)
	}
}

func TestMemoryGraphRemoteMutations(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	for _, tc := range []struct {
		method string
		args   []string
		body   string
	}{
		{methods.MethodMemoryLinkPut, []string{"link", "put", "--source-id", "A", "--target-id", "B", "--type", "supports"}, `{"sourceId":"A","targetId":"B","type":"supports"}`},
		{methods.MethodMemoryLinkRemove, []string{"link", "remove", "--id", "link", "--expected-revision", "rev"}, `{"id":"link","expectedRevision":"rev"}`},
		{methods.MethodMemoryEntityResolve, []string{"entity", "resolve", "--operation", "merge", "--assignment", "mention=rev", "--target-entity-id", "entity"}, `{"operation":"merge","assignments":[{"mentionId":"mention","expectedRevision":"rev"}],"targetEntityId":"entity"}`},
	} {
		t.Run(tc.method, func(t *testing.T) {
			endpoint := commandGateway(t, protocol.MethodScopeOperatorAdmin, tc.method, json.RawMessage(tc.body), false)
			raw, err := captureStdout(t, func() error { return runMemory(append(tc.args, "--url", endpoint, "--token", "token")) })
			if err != nil || strings.TrimSpace(raw) != `{"fixture":true}` {
				t.Fatalf("remote result: %s %v", raw, err)
			}
		})
	}
}

func TestRemoteMemoryHistoryUsesSameConnectionForCursor(t *testing.T) {
	const method = methods.MethodMemoryGraphGet
	serve := func(ctx context.Context, w http.ResponseWriter, r *http.Request) error {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return err
		}
		defer conn.CloseNow()
		if err := wsjson.Write(ctx, conn, map[string]any{"type": "event", "event": "connect.challenge", "payload": map[string]string{"nonce": "n"}}); err != nil {
			return err
		}
		var frame protocol.RequestFrame
		if err := wsjson.Read(ctx, conn, &frame); err != nil {
			return err
		}
		var cp protocol.ConnectParams
		if err := json.Unmarshal(frame.Params, &cp); err != nil {
			return err
		}
		if frame.Method != "connect" || cp.MinProtocol != 4 || !slices.Equal(cp.Scopes, []string{protocol.MethodScopeOperatorRead}) {
			return fmt.Errorf("bad connect: %+v", frame)
		}
		send := func(payload any) error {
			return wsjson.Write(ctx, conn, map[string]any{"type": "res", "id": frame.ID, "ok": true, "payload": payload})
		}
		if err := send(map[string]any{"type": "hello-ok", "protocol": 4, "server": map[string]string{"connId": "only-connection"}, "features": map[string]any{"methods": []string{method}}}); err != nil {
			return err
		}
		for _, cursor := range []string{"", "same-connection"} {
			frame = protocol.RequestFrame{}
			if err := wsjson.Read(ctx, conn, &frame); err != nil {
				return err
			}
			q, err := methods.DecodeMemoryGraphParams(frame.Params)
			if err != nil {
				return err
			}
			if frame.Method != method || q.History == nil || !*q.History || q.Root == nil || q.Root.Kind != "lineage" || q.Root.ID != "Lineage" || q.Limit == nil || *q.Limit != 1 || (q.Cursor == nil) != (cursor == "") || (q.Cursor != nil && *q.Cursor != cursor) {
				return fmt.Errorf("bad history request: %s", frame.Params)
			}
			a, b := methods.MemoryGraphRef{Kind: "record", ID: "after"}, methods.MemoryGraphRef{Kind: "record", ID: "before"}
			page := methods.MemoryGraphResult{Nodes: []methods.MemoryGraphNode{{MemoryGraphRef: a}}, Edges: []methods.MemoryGraphEdge{}}
			if cursor == "" {
				page.NextCursor = "same-connection"
			} else {
				page.Nodes = append(page.Nodes, methods.MemoryGraphNode{MemoryGraphRef: b})
				page.Edges = append(page.Edges, methods.MemoryGraphEdge{ID: "one", Source: a, Target: b, Type: "supersedes"})
			}
			if err := send(page); err != nil {
				return err
			}
		}
		return nil
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		if err := serve(ctx, w, r); err != nil {
			t.Errorf("gateway fixture: %v", err)
		}
	}))
	defer srv.Close()
	raw, err := captureStdout(t, func() error {
		return runMemory([]string{"history", "--url", "ws" + strings.TrimPrefix(srv.URL, "http"), "--token", "fixture", "--root", "lineage:Lineage", "--limit", "1"})
	})
	if err != nil {
		t.Fatal(err)
	}
	var p methods.MemoryGraphResult
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		t.Fatal(err)
	}
	if len(p.Nodes) != 2 || len(p.Edges) != 1 || p.NextCursor != "" {
		t.Fatalf("bad paged output: %s", raw)
	}
}
