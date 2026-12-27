package memory

import (
	"context"
	"errors"
	"testing"

	"metiq/internal/store/state"
	"metiq/internal/workspace"
)

func TestSQLiteRejectsActorlessRecordWrites(t *testing.T) {
	b := newUnifiedTestSQLiteBackend(t)
	ctx := context.Background()
	doc := state.MemoryDoc{MemoryID: "unsigned", SessionID: "caller", Text: "unadmitted", Keywords: []string{"memory_scope:session", "memory_agent:fixture"}}
	idx, err := OpenIndex(t.TempDir() + "/mirror.json")
	if err != nil {
		t.Fatal(err)
	}
	hybrid := NewHybridIndex(idx, b)
	rec := MemoryRecordFromDoc(doc)
	for _, write := range []func() error{
		func() error { return b.Add(doc) },
		func() error { return b.AddWithContext(ctx, doc) },
		func() error { return b.WriteMemoryRecord(ctx, rec) },
		func() error { return AddDoc(ctx, hybrid, doc) },
		func() error { return hybrid.WriteMemoryRecord(ctx, rec) },
		func() error { return AddPinnedDoc(ctx, b, doc) },
		func() error {
			_, err := b.UpdateMemoryRecord(ctx, doc.MemoryID, map[string]any{"pinned": true})
			return err
		},
		func() error { _, err := b.ForgetMemoryRecord(ctx, doc.MemoryID, "soft_delete"); return err },
	} {
		if err := write(); !errors.Is(err, ErrGraphForbidden) {
			t.Fatalf("actorless write: %v", err)
		}
	}
	if _, found, err := b.readMemoryRecord(ctx, b.db, doc.MemoryID); err != nil || found {
		t.Fatalf("unexpected authority row: %v %v", found, err)
	}
	if b.Count() != 0 || idx.Count() != 0 {
		t.Fatal("refused mutation leaked through legacy projection")
	}
}

func TestLegacyImportBindsOnlyVerifiedUniqueAttribution(t *testing.T) {
	b := newUnifiedTestSQLiteBackend(t)
	bindings := LegacyWriteBindings{AgentIDs: []string{"Build", "Shared", "SHARED"}, Sessions: map[string]LegacySessionBinding{
		"legacy-alias": {SessionID: "canonical-session", AgentID: "Build", OwnerPubKey: testResidentPubKey},
		"ownerless":    {SessionID: "unattributed-session", AgentID: "Build"},
	}, Workspaces: []LegacyWorkspaceBinding{{Workspace: workspace.ConfiguredMemoryWorkspace{AgentID: "Build", Path: "/Work/Project"}, ID: "workspace-fixture"}}}
	for _, tt := range []struct{ id, scope, agent, session, wantPartition, wantReason string }{
		{"session", "session", "build", "legacy-alias", `mg1:["session","canonical-session"]`, ""},
		{"project", "project", "build", "legacy-alias", `mg1:["project","` + testResidentPubKey + `","workspace-fixture"]`, ""},
		{"bad-agent", "session", "shared", "legacy-alias", QuarantinePartitionKey, "agent_ambiguous"},
		{"bad-owner", "project", "build", "ownerless", QuarantinePartitionKey, "partition_unbound"},
		{"bad-session", "local", "build", "unverified-session", QuarantinePartitionKey, "session_unbound"},
	} {
		t.Run(tt.id, func(t *testing.T) {
			ctx := WithLegacyWriteBindings(context.Background(), bindings)
			doc := state.MemoryDoc{MemoryID: tt.id, Text: "imported content", SessionID: tt.session, Keywords: []string{"memory_scope:" + tt.scope, "memory_agent:" + tt.agent, "memory_workspace:/work/project"}}
			if err := b.ImportLegacyMemoryDoc(ctx, doc); err != nil {
				t.Fatal(err)
			}
			if err := b.ImportLegacyMemoryDoc(ctx, doc); err != nil {
				t.Fatalf("identical replay: %v", err)
			}
			r, found, err := b.readMemoryRecord(ctx, b.db, tt.id)
			if err != nil || !found || r.LineageID == "" || r.PartitionKey != tt.wantPartition || r.Metadata["legacy_write_actor"] != "system:legacy-import" {
				t.Fatalf("record=%+v found=%v err=%v", r, found, err)
			}
			if tt.wantReason != "" && r.Metadata["quarantine_reason"] != tt.wantReason {
				t.Fatalf("quarantine reason: %+v", r.Metadata)
			}
		})
	}
	if got := b.Search("imported", 10); len(got) != 2 {
		t.Fatalf("visibility of legacy import: %+v", got)
	}
}
