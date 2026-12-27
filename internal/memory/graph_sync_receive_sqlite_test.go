package memory

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestSQLiteSyncReceivePublishesCommittedAdmissions(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1_800_000_000, 0).UTC()
	b := newUnifiedTestSQLiteBackend(t)
	recv, _, _ := syncFixture(t, b)
	sender, _, in := syncFixture(t, syncDraft{newJSONGraphSnapshot()})
	head, err := sender.BuildHead(ctx, in, now, nil)
	if err != nil {
		t.Fatal(err)
	}
	h, err := sender.DecodeHead(ctx, head, now)
	if err != nil {
		t.Fatal(err)
	}
	_, version := h.targets()
	notices := make(chan GraphCommit, 2)
	defer ObserveGraphCommits(b, func() func(GraphCommit) { return func(c GraphCommit) { notices <- c } })()
	if result, err := recv.ApplyRemoteEvent(ctx, head, now); err != nil || result.Disposition != "applied" {
		t.Fatalf("head: %+v, %v", result, err)
	}
	select {
	case c := <-notices:
		if len(c.witnesses) != 1 || len(c.witnesses[0].records) != 1 {
			t.Fatalf("missing head witness: %+v", c)
		}
	default:
		t.Fatal("head commit was not published")
	}
	revoke, err := sender.buildLog(ctx, SyncLogInput{ID: "revoke-admission", CreatedAt: now}, version, &SyncRevoke{[]string{version}}, now)
	if err != nil {
		t.Fatal(err)
	}
	if result, err := recv.ApplyRemoteEvent(ctx, revoke, now); err != nil || result.Disposition != "applied" {
		t.Fatalf("revoke: %+v, %v", result, err)
	}
	select {
	case c := <-notices:
		if len(c.witnesses) != 1 || c.witnesses[0].records[0].DeletedAt != nil {
			t.Fatalf("missing pre-revoke witness: %+v", c)
		}
	default:
		t.Fatal("revoke commit was not published")
	}
}

func TestSQLiteSyncStagingCountTracksDistinctOperations(t *testing.T) {
	ctx := context.Background()
	b := newUnifiedTestSQLiteBackend(t)
	codec, _, _ := syncFixture(t, b)
	space := codec.Space.key()
	count := func(want int) {
		t.Helper()
		status, err := b.SyncReplicaStatus(ctx, codec.Space)
		if err != nil || status.Pending != want {
			t.Fatalf("staging status = %+v, %v; want %d", status, err, want)
		}
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := b.db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	// Simulate an authority created before the staging counter, and with
	// the older two-column index rather than its covering replacement.
	exec(`DROP INDEX memory_graph_sync_pending_by_operation`)
	exec(`CREATE INDEX memory_graph_sync_pending_operation ON memory_graph_sync_pending(space,operation_id)`)
	exec(`DROP TRIGGER memory_graph_sync_pending_added`)
	exec(`DROP TRIGGER memory_graph_sync_pending_removed`)
	exec(`DROP TABLE memory_graph_sync_staging`)
	exec(`INSERT INTO memory_graph_sync_pending VALUES (?, 'a','one'), (?, 'b','one'), (?, 'a','two')`, space, space, space)
	for range 2 {
		if err := b.ensureGraphSchema(ctx); err != nil {
			t.Fatal(err)
		}
		count(2)
	}
	var id, parent, aux int
	var detail string
	err := b.db.QueryRowContext(ctx, `EXPLAIN QUERY PLAN SELECT 1 FROM memory_graph_sync_pending
		WHERE space=? AND operation_id=? AND missing_object_id<>?`, space, "one", "a").Scan(&id, &parent, &aux, &detail)
	if err != nil || !strings.Contains(detail, "COVERING INDEX memory_graph_sync_pending_by_operation (space=? AND operation_id=?)") {
		t.Fatalf("staging insert trigger must seek by space and operation: %q, %v", detail, err)
	}
	exec(`INSERT INTO memory_graph_sync_pending VALUES (?, 'c','one')`, space)
	count(2)
	exec(`INSERT INTO memory_graph_sync_pending VALUES (?, 'a','three')`, space)
	count(3)
	exec(`DELETE FROM memory_graph_sync_pending WHERE space=? AND missing_object_id='a'`, space)
	count(1)
	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM memory_graph_sync_pending WHERE space=?`, space); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if err = tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	count(1)
	exec(`DELETE FROM memory_graph_sync_pending WHERE space=?`, space)
	count(0)
}
