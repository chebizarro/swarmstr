package memory

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"testing"
	"time"

	"metiq/internal/store/state"
)

func workRefFixture(key string, refs ...GraphWorkRef) GraphWork {
	// Both an object key and value look like a record ID, but neither is a ref.
	return GraphWork{Kind: GraphWorkProjection, Key: key, Payload: []byte(`{"R1":"R1"}`), DueAt: graphFixtureTime, Refs: refs}
}

func runWorkRefForgetContract(t *testing.T, newStore graphContractConstructor) {
	for _, mode := range []string{"soft", "local_only", "session", "legacy"} {
		t.Run("typed_work_"+mode, func(t *testing.T) {
			f := newStore(t)
			if mode == "legacy" {
				f = migrateWorkRefFixture(t, f)
			}
			ctx := t.Context()
			applyGraphTest(t, f, graphTestLink())
			applyGraphTest(t, f, nil,
				workRefFixture("record", GraphWorkRef{"record", "R1"}),
				workRefFixture("behind-head", GraphWorkRef{"lineage", "L1"}),
				workRefFixture("mixed", GraphWorkRef{"record", "R2"}, GraphWorkRef{"link_revision", "Rev1"}),
				workRefFixture("link", GraphWorkRef{"link", "Link"}),
				workRefFixture("R1", GraphWorkRef{"record", "R2"}),
				workRefFixture("same-id", GraphWorkRef{"entity", "R1"}))
			if mode == "session" {
				h := graphContractStore(t, f)
				if err := h.Index.Add(state.MemoryDoc{MemoryID: "R1", SessionID: "GraphFixture", Text: "forget"}); err != nil {
					t.Fatal(err)
				}
				if _, err := ForgetSession(ctx, h, ForgetSessionRequest{AgentID: "main", Owner: "owner", SessionID: "GraphFixture"}, &forgetRelayFixture{sessions: []string{"GraphFixture"}}); err != nil {
					t.Fatal(err)
				}
			} else {
				forget := mode
				if mode != "local_only" {
					forget = ""
				}
				applyGraphTest(t, f, ForgetGraphRecord{RecordID: "R1", Mode: forget})
			}
			jobs, err := f.work()
			if err != nil {
				t.Fatal(err)
			}
			var keys []string
			for _, job := range jobs {
				keys = append(keys, job.Key)
			}
			slices.Sort(keys)
			if !slices.Equal(keys, []string{"R1", "same-id"}) {
				t.Fatalf("surviving jobs = %v", keys)
			}
			if _, err := f.ApplyGraphMutation(ctx, GraphMutation{Work: []GraphWork{workRefFixture("late", GraphWorkRef{"record", "R1"})}}, graphTestActor()); !errors.Is(err, ErrGraphNotFound) {
				t.Fatalf("erased version accepted work: %v", err)
			}
		})
	}
}

func migrateWorkRefFixture(t *testing.T, f graphContractFixture) graphContractFixture {
	t.Helper()
	ctx := t.Context()
	legacy := workRefFixture("legacy")
	switch a := f.GraphStore.(type) {
	case *SQLiteBackend:
		// Restore only the old v2 work layout, then run the live v2 maintenance path.
		for _, prefix := range []string{"memory_graph_work_refs", "memory_graph_signer_refs"} {
			for _, suffix := range []string{"_insert", "_update", "_delete"} {
				migrationExec(t, a, "DROP TRIGGER "+prefix+suffix)
			}
			migrationExec(t, a, "DROP TABLE "+prefix)
		}
		migrationExec(t, a, "ALTER TABLE memory_graph_work DROP COLUMN refs_json")
		migrationExec(t, a, "ALTER TABLE memory_graph_sync_signer DROP COLUMN refs_json")
		migrationExec(t, a, `INSERT INTO memory_graph_work(kind,work_key,payload_json,due_at) VALUES(?,?,?,?)`, legacy.Kind, legacy.Key, string(legacy.Payload), legacy.DueAt.UnixMilli())
		plan, err := a.MemoryMigrationPlan(ctx)
		if err != nil || !plan.SchemaPending {
			t.Fatalf("pending upgrade = %+v %v", plan, err)
		}
		if _, err := a.MemoryMigrationApply(ctx, MemoryMigrationApplyOptions{DryRun: true}); err != nil {
			t.Fatal(err)
		}
		if _, err := a.MemoryMigrationApply(ctx, MemoryMigrationApplyOptions{}); err != nil {
			t.Fatal(err)
		}
		// A second open-path upgrade must not rescan or duplicate refs.
		if err := a.ensureGraphSchema(ctx); err != nil {
			t.Fatal(err)
		}
	case *JSONGraph:
		old := a.current.Load().copy()
		old.SchemaVersion = 2
		old.Work = append(old.Work, legacy)
		raw, err := json.Marshal(old)
		if err != nil {
			t.Fatal(err)
		}
		if err := a.Close(); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(a.path, raw, 0600); err != nil {
			t.Fatal(err)
		}
		g, err := OpenJSONGraph(ctx, a.path, JSONGraphLegacySources{})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { g.Close() })
		if got, err := os.ReadFile(a.path); err != nil || !bytes.Equal(got, raw) {
			t.Fatalf("open rewrote legacy envelope: %v", err)
		}
		f.GraphStore = g
		f.work = func() ([]GraphWork, error) { return g.graphDueWork(ctx, GraphWorkProjection, graphFixtureTime, 20) }
	}
	jobs, err := f.work()
	if err != nil || len(jobs) != 1 || !slices.Equal(jobs[0].Refs, []GraphWorkRef{{"record", "R1"}}) {
		t.Fatalf("legacy refs: %+v %v", jobs, err)
	}
	return f
}

func TestSyncRevocationPurgesTypedWork(t *testing.T) {
	eachSyncStore(t, func(t *testing.T, open func(*testing.T) SyncReplicaStore) {
		ctx := t.Context()
		now := time.Unix(1800000000, 0).UTC()
		sender, _, in := syncFixture(t, open(t))
		store := open(t)
		recv, _, _ := syncFixture(t, store)
		head, err := sender.BuildHead(ctx, in, now, nil)
		if err != nil {
			t.Fatal(err)
		}
		decoded, err := sender.DecodeHead(ctx, head, now)
		if err != nil {
			t.Fatal(err)
		}
		if res, err := recv.ApplyRemoteEvent(ctx, head, now); err != nil || res.Disposition != "applied" {
			t.Fatalf("head apply: %+v %v", res, err)
		}
		id := syncLocalID(recv.Space.key(), "version", decoded.Record.VersionID)
		actor := graphTestActor()
		deps := workRefFixture("cancel", GraphWorkRef{"record", id})
		keep := workRefFixture(id, GraphWorkRef{"entity", id})
		keep.Payload = []byte(recordJSON(map[string]string{id: id}))
		if _, err := store.(GraphStore).ApplyGraphMutation(ctx, GraphMutation{Work: []GraphWork{deps, keep}}, actor); err != nil {
			t.Fatal(err)
		}
		revoke, err := sender.buildLog(ctx, SyncLogInput{ID: "revoke-work", CreatedAt: now}, decoded.Record.VersionID, &SyncRevoke{[]string{decoded.Record.VersionID}}, now)
		if err != nil {
			t.Fatal(err)
		}
		if res, err := recv.ApplyRemoteEvent(ctx, revoke, now); err != nil || res.Disposition != "applied" {
			t.Fatalf("revoke apply: %+v %v", res, err)
		}
		jobs, err := store.(interface {
			graphDueWork(context.Context, GraphWorkKind, time.Time, int) ([]GraphWork, error)
		}).graphDueWork(ctx, GraphWorkProjection, graphFixtureTime, 20)
		if err != nil || len(jobs) != 1 || jobs[0].Key != id {
			t.Fatalf("surviving jobs: %+v %v", jobs, err)
		}
	})
}

func TestSignerWorkRefsForget(t *testing.T) {
	eachSyncStore(t, func(t *testing.T, open func(*testing.T) SyncReplicaStore) {
		ctx := t.Context()
		store := open(t)
		codec, _, fixture := syncFixture(t, store)
		codec.RemoteKeyHolder = true
		publisher := &syncPublishing{codec: codec, wake: func() {}}
		var queued func() ([]syncSignerWork, error)
		switch a := store.(type) {
		case *SQLiteBackend:
			a.syncPublisher = publisher
			queued = func() ([]syncSignerWork, error) { return readSQLiteSignerWork(ctx, a.db, codec.Space) }
		case *JSONGraph:
			a.syncPublisher = publisher
			queued = func() ([]syncSignerWork, error) { return a.current.Load().SyncSignerWork, nil }
		}
		g := store.(GraphStore)
		actor := GraphActor{ID: "operator", AgentID: codec.LocalAgentID, PartitionKey: fixture.Record.PartitionKey, Now: graphFixtureTime, Admin: true, ManualOperator: true}
		for _, id := range []string{"erase", "retain"} {
			record := fixture.Record
			record.ID, record.LineageID = id, ""
			if _, err := g.ApplyGraphMutation(ctx, GraphMutation{Change: CreateGraphRecord{Record: record}}, actor); err != nil {
				t.Fatal(err)
			}
		}
		jobs, err := queued()
		if err != nil || len(jobs) != 2 {
			t.Fatalf("staged signer jobs: %+v %v", jobs, err)
		}
		for _, job := range jobs {
			if !slices.ContainsFunc(job.Refs, func(r GraphWorkRef) bool { return r.Kind == "record" }) {
				t.Fatalf("missing typed refs in signer job: %+v", job)
			}
		}
		if _, err := g.ApplyGraphMutation(ctx, GraphMutation{Change: ForgetGraphRecord{RecordID: "erase"}}, actor); err != nil {
			t.Fatal(err)
		}
		jobs, err = queued()
		if err != nil || len(jobs) != 1 || !slices.Contains(jobs[0].Refs, GraphWorkRef{"record", "retain"}) {
			t.Fatalf("surviving signer jobs: %+v %v", jobs, err)
		}
	})
}
