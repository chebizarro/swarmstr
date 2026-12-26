package memory

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestGraphSyncPublicationTransaction(t *testing.T) {
	eachSyncStore(t, func(t *testing.T, open func(*testing.T) SyncReplicaStore) {
		ctx := t.Context()
		store := open(t)
		c, _, fixture := syncFixture(t, store)
		notify := 0
		p := &syncPublishing{codec: c, wake: func() { notify++ }}
		var restore func()
		switch a := store.(type) {
		case *SQLiteBackend:
			a.syncPublisher = p
			if _, err := a.db.Exec(`CREATE TRIGGER fail_sync_commit BEFORE INSERT ON memory_graph_sync_events BEGIN SELECT RAISE(ABORT,'fixture replication write failure'); END`); err != nil {
				t.Fatal(err)
			}
			restore = func() {
				if _, err := a.db.Exec("DROP TRIGGER fail_sync_commit"); err != nil {
					t.Fatal(err)
				}
			}
		case *JSONGraph:
			a.syncPublisher = p
			original := a.replace
			a.replace = func(string, string) error { return errors.New("fixture snapshot rename failure") }
			restore = func() { a.replace = original }
		}
		rec := fixture.Record
		rec.LineageID = ""
		rec.Pinned = true
		actor := GraphActor{ID: "fixture", AgentID: c.LocalAgentID, PartitionKey: rec.PartitionKey, Now: time.Now(), Admin: true, ManualOperator: true}
		write := func() error {
			_, err := store.(GraphStore).ApplyGraphMutation(ctx, GraphMutation{Change: CreateGraphRecord{Record: rec}}, actor)
			return err
		}
		if err := write(); err == nil {
			t.Fatal("publication-storage failure failed to abort the mutation")
		}
		check := func(want int) {
			t.Helper()
			events, err := store.SyncEvents(ctx, c.Space)
			if err != nil || len(events) != want {
				t.Fatalf("ledger after commit: %v, %d events; want %d", err, len(events), want)
			}
			for _, e := range events {
				if ok, err := c.CanRepublishSyncEvent(context.Background(), *e.Event, actor.Now); !ok || err != nil {
					t.Fatalf("committed event ineligible: %t, %v", ok, err)
				}
			}
		}
		check(0)
		if notify != 0 {
			t.Fatal("rollback notified the publisher")
		}
		restore()
		if err := write(); err != nil {
			t.Fatalf("mutation could not be retried: %v", err)
		}
		check(2)
		if notify != 1 {
			t.Fatalf("got %d commit signals, want one", notify)
		}
	})
}
