package memory

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"fiatjaf.com/nostr"
	cascadia "git.sharegap.net/cascadia/cascadia-go"
	"github.com/google/uuid"

	"metiq/internal/nostr/nipae"
	"metiq/internal/workspace"
)

func eachSyncStore(t *testing.T, test func(*testing.T, func(*testing.T) SyncReplicaStore)) {
	t.Helper()
	t.Run("SQLite", func(t *testing.T) {
		test(t, func(t *testing.T) SyncReplicaStore { return newUnifiedTestSQLiteBackend(t) })
	})
	t.Run("JSON", func(t *testing.T) {
		test(t, func(t *testing.T) SyncReplicaStore {
			g, err := OpenJSONGraph(context.Background(), filepath.Join(t.TempDir(), "graph.json"), JSONGraphLegacySources{})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { g.Close() })
			return g
		})
	})
}

func TestSyncReplicaConvergence(t *testing.T) {
	eachSyncStore(t, func(t *testing.T, open func(*testing.T) SyncReplicaStore) {
		ctx := context.Background()
		sender, _, in := syncFixture(t, open(t))
		now := time.Unix(1800000000, 0).UTC()
		head1, err := sender.BuildHead(ctx, in, now, nil)
		if err != nil {
			t.Fatal(err)
		}
		h1, err := sender.DecodeHead(ctx, head1, now)
		if err != nil {
			t.Fatal(err)
		}
		v1 := h1.Record.VersionID
		history, err := sender.BuildVersionLog(ctx, SyncLogInput{ID: "version1", CreatedAt: now}, in, now)
		if err != nil {
			t.Fatal(err)
		}
		unpin := in
		unpin.Lineage.Pinned = false
		pin, err := sender.BuildLineageLog(ctx, SyncLogInput{ID: "unpin1", CreatedAt: now.Add(3 * time.Second)}, unpin, now.Add(time.Minute), &head1)
		if err != nil {
			t.Fatal(err)
		}
		next := in
		next.Record.ID = "next"
		next.Record.Text = "next text"
		next.Lineage.HeadRecordID = "next"
		next.Durable = true
		head2, err := sender.BuildHead(ctx, next, now, &head1)
		if err != nil {
			t.Fatal(err)
		}
		alternative := next
		alternative.Record.ID = "alt"
		alternative.Lineage.HeadRecordID = "alt"
		alternative.Record.Text = "alt text"
		head3, err := sender.BuildHead(ctx, alternative, now, &head1)
		if err != nil {
			t.Fatal(err)
		}
		winner := head2
		if head3.ID.Hex() < head2.ID.Hex() {
			winner = head3
		}
		chosen, err := sender.DecodeHead(ctx, winner, now)
		if err != nil {
			t.Fatal(err)
		}
		in2 := in
		in2.Record.ID = "other"
		in2.Record.LineageID = "other-l"
		in2.Lineage.ID = "other-l"
		in2.Lineage.HeadRecordID = "other"
		other, err := sender.BuildHead(ctx, in2, now, nil)
		if err != nil {
			t.Fatal(err)
		}
		hOther, err := sender.DecodeHead(ctx, other, now)
		if err != nil {
			t.Fatal(err)
		}
		part := SyncPartition{Scope: "agent"}
		log := func(kind, obj string, v syncLogBody, at time.Time) nostr.Event {
			t.Helper()
			e, err := sender.buildLog(ctx, SyncLogInput{ID: uuid.NewString(), CreatedAt: at}, obj, v, now.Add(time.Minute))
			if err != nil {
				t.Fatal(err)
			}
			return e
		}
		mentionID, entityA, entityB, linkID := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
		mention := log("mention", mentionID, &SyncMention{Partition: part, VersionID: v1, Kind: EntityPerson, Label: "replicated", ByteEnd: 10, Confidence: .9}, now)
		entA := log("entity", entityA, &SyncEntity{Partition: part, Kind: EntityPerson, Aliases: []SyncAlias{{mentionID, "replicated"}}}, now)
		entB := log("entity", entityB, &SyncEntity{Partition: part, Kind: EntityPerson, Aliases: []SyncAlias{{mentionID, "replicated"}}}, now)
		assign := log("assignment", uuid.NewString(), &SyncAssignment{Partition: part, MentionID: mentionID, EntityID: entityA}, now)
		decision := log("entity_decision", uuid.NewString(), &SyncDecision{Partition: part, Operation: EntityMerge, Changes: []SyncDecisionChange{{uuid.NewString(), mentionID, entityB}}}, now.Add(time.Second))
		linkBody := &SyncLink{Partition: part, Kind: LinkRelatedTo, SourceLineageID: h1.Record.LineageID, TargetLineageID: hOther.Record.LineageID, Evidence: []string{v1}, State: LinkActive, Class: "explicit", Confidence: .5}
		linkA := log("link", linkID, linkBody, now.Add(2*time.Second))
		linkBody.Confidence = .7
		linkB := log("link", linkID, linkBody, now.Add(2*time.Second))
		linkWinner := .5
		if linkB.ID.Hex() < linkA.ID.Hex() {
			linkWinner = .7
		}
		events := []nostr.Event{head1, history, head2, head3, other, mention, entA, entB, assign, decision, linkA, linkB, pin}
		for order := range 2 {
			t.Run(fmt.Sprint(order), func(t *testing.T) {
				store := open(t)
				recv, keys, _ := syncFixture(t, store)
				recv.LocalAgentID = "receiver"
				orderEvents := slices.Clone(events)
				if order == 1 {
					slices.Reverse(orderEvents)
				}
				for i, e := range orderEvents {
					got, err := recv.ApplyRemoteEvent(ctx, e, now.Add(time.Minute))
					if err != nil || got.Disposition == "invalid" {
						t.Fatalf("event %d: %+v %v", i, got, err)
					}
					if order == 1 && i == 0 && got.Disposition != "pending" {
						t.Fatalf("pin arrived before its head: %+v", got)
					}
				}
				if _, err := recv.ApplyRemoteEvent(ctx, assign, now); err != nil {
					t.Fatal(err)
				}
				if keys.signs != 0 {
					t.Fatalf("remote receive signed %d events", keys.signs)
				}
				err = store.syncTransaction(ctx, recv.Space, func(r *syncReplica) error {
					lineage := r.graph.Lineages[r.mapped("lineage", h1.Record.LineageID)]
					if want := r.mapped("version", chosen.Record.VersionID); lineage.HeadRecordID != want || lineage.Pinned || lineage.RetiredAt != nil {
						t.Fatalf("head or pin: %+v, want %s", lineage, want)
					}
					binding, _ := recv.ResolvePartition(part)
					if lineage.PartitionKey != binding {
						t.Fatalf("partition: %s != %s", lineage.PartitionKey, binding)
					}
					if r.graph.Records[r.mapped("version", v1)].SupersededBy != lineage.HeadRecordID {
						t.Fatal("historical version became current")
					}
					link := r.graph.Links[r.mapped("link", linkID)]
					if rev := r.graph.LinkRevisions[link.HeadRevisionID]; rev.Confidence != linkWinner {
						t.Fatalf("link winner: %+v", rev)
					}
					m := r.graph.Mentions[r.mapped("mention", mentionID)]
					if got := r.graph.Assignments[m.HeadAssignmentID].EntityID; got != r.mapped("entity", entityB) {
						t.Fatalf("decision lost: %s", got)
					}
					conflicts := 0
					for _, o := range r.ops {
						if o.State == "conflict" {
							conflicts++
						}
					}
					if conflicts != 4 || r.status().Pending != 0 || len(r.events) != len(events) || len(r.ops) != len(events) {
						t.Fatalf("ledger: conflicts=%d pending=%d events=%d operations=%d", conflicts, r.status().Pending, len(r.events), len(r.ops))
					}
					return nil
				})
				if err != nil {
					t.Fatal(err)
				}
			})
		}
	})
}

func TestSyncReplicaHeldAndRevoked(t *testing.T) {
	eachSyncStore(t, func(t *testing.T, open func(*testing.T) SyncReplicaStore) {
		ctx := context.Background()
		now := time.Unix(1800000000, 0).UTC()
		sender, _, in := syncFixture(t, open(t))
		slot := workspace.ConfiguredMemoryWorkspace{AgentID: sender.LocalAgentID, Path: t.TempDir()}
		sender.Workspaces = NewWorkspaceIdentities(t.TempDir())
		sender.ConfiguredWorkspaces = []workspace.ConfiguredMemoryWorkspace{slot}
		local, err := sender.Workspaces.Resolve(slot)
		if err != nil {
			t.Fatal(err)
		}
		portable, err := sender.Workspaces.PortableWorkspaceID(local)
		if err != nil {
			t.Fatal(err)
		}
		part, err := sender.ResolvePartition(SyncPartition{"project", portable})
		if err != nil {
			t.Fatal(err)
		}
		in.Record.PartitionKey, in.Lineage.PartitionKey, in.Record.Scope = part, part, "project"
		head, err := sender.BuildHead(ctx, in, now, nil)
		if err != nil {
			t.Fatal(err)
		}
		h, err := sender.DecodeHead(ctx, head, now)
		if err != nil {
			t.Fatal(err)
		}
		for _, reverse := range []bool{false, true} {
			store := open(t)
			recv, keys, _ := syncFixture(t, store)
			recv.Workspaces = NewWorkspaceIdentities(t.TempDir())
			slot.Path = t.TempDir()
			recv.ConfiguredWorkspaces = []workspace.ConfiguredMemoryWorkspace{slot}
			rev, err := sender.buildLog(ctx, SyncLogInput{ID: uuid.NewString(), CreatedAt: now, Predecessors: []string{"never arrives"}}, h.Record.LineageID, &SyncRevoke{[]string{h.Record.LineageID}}, now)
			if err != nil {
				t.Fatal(err)
			}
			if reverse {
				if got, err := recv.ApplyRemoteEvent(ctx, rev, now); err != nil || got.Disposition != "applied" {
					t.Fatalf("revoke before any dependency: %+v %v", got, err)
				}
			}
			keys.unsupported = true
			if got, err := recv.ApplyRemoteEvent(ctx, head, now); err != nil || got.Disposition != "unverified" {
				t.Fatalf("unverified: %+v %v", got, err)
			}
			keys.unsupported = false
			if err := recv.RetryHeldSyncEvents(ctx, now); err != nil {
				t.Fatal(err)
			}
			status, err := store.SyncReplicaStatus(ctx, recv.Space)
			if err != nil {
				t.Fatal(err)
			}
			want := 1
			if reverse {
				want = 0
			}
			if status.UnboundWorkspace != want || status.Unverified != 0 {
				t.Fatalf("status after derive: %+v", status)
			}
			if err := recv.Workspaces.MapPortableWorkspace(slot, portable); err != nil {
				t.Fatal(err)
			}
			if err := recv.SyncWorkspaceMapped(ctx, portable); err != nil {
				t.Fatal(err)
			}
			if !reverse {
				if got, err := recv.ApplyRemoteEvent(ctx, rev, now); err != nil || got.Disposition != "applied" {
					t.Fatalf("revoke: %+v %v", got, err)
				}
			}
			invalid := nostr.Event{Kind: cascadia.NIP78_APP_DATA_REGULAR, PubKey: sender.Space.Agent, CreatedAt: nostr.Timestamp(now.Unix())}
			if err := sender.Keys.Sign(ctx, &invalid); err != nil {
				t.Fatal(err)
			}
			if got, err := recv.ApplyRemoteEvent(ctx, invalid, now); err != nil || got.Disposition != "invalid" {
				t.Fatalf("invalid: %+v %v", got, err)
			}
			err = store.syncTransaction(ctx, recv.Space, func(r *syncReplica) error {
				l := r.graph.Lineages[r.mapped("lineage", h.Record.LineageID)]
				if l.ID != "" && l.RetiredAt == nil {
					t.Fatal("revoked head visible")
				}
				if !r.wireDenied(h.Record.LineageID) || r.events[invalid.ID.Hex()].Event != nil || r.events[invalid.ID.Hex()].State != "invalid" {
					t.Fatal("missing denial or invalid event ID")
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := store.RecordSyncOutcome(ctx, recv.Space, SyncRelayOutcome{EventID: rev.ID.Hex(), RelayURL: "wss://fixture.invalid", Reason: "blocked:", Attempts: 1}); err != nil {
				t.Fatal(err)
			}
			if err := store.RecordSyncDevice(ctx, recv.Space, SyncDevice{ID: "test-device", Label: "fixture", PairedAt: now}); err != nil {
				t.Fatal(err)
			}
			outcomes, err := store.SyncOutcomes(ctx, recv.Space)
			if err != nil || len(outcomes) != 1 || outcomes[0].Reason != "blocked:" {
				t.Fatalf("outcomes: %+v %v", outcomes, err)
			}
			devices, err := store.SyncDevices(ctx, recv.Space)
			if err != nil || len(devices) != 1 || devices[0].ID != "test-device" {
				t.Fatalf("devices: %+v %v", devices, err)
			}
		}
	})
}

type stagingFixtureEntry struct {
	Event SyncStoredEvent     `json:"event"`
	Op    syncStoredOperation `json:"op"`
}

// Bulk-load the existing ledger representation. SQLite's normal writer
// prepares a statement per event, operation, reference and dependency; this
// test exercises the capacity boundary, not 9,999 calls to that writer.
func seedSyncStagingFixture(ctx context.Context, store SyncReplicaStore, space MemorySpace, now time.Time) error {
	entries := make([]stagingFixtureEntry, 0, syncPendingLimit-1)
	key := space.key()
	body := mustSyncJSON(&SyncLineage{Partition: SyncPartition{Scope: "agent"}})
	for i := 1; i < syncPendingLimit; i++ {
		opID, object := uuid.NewString(), uuid.NewString()
		ev := nostr.Event{PubKey: space.Agent, Kind: cascadia.NIP78_APP_DATA_REGULAR, CreatedAt: nostr.Timestamp(now.Unix()), Content: opID}
		ev.ID = ev.GetID()
		entries = append(entries, stagingFixtureEntry{
			Event: SyncStoredEvent{Space: key, ID: ev.ID.Hex(), Kind: ev.Kind, At: ev.CreatedAt, State: "pending", Event: &ev},
			Op: syncStoredOperation{Space: key, ID: opID, Order: SyncEventOrder{ev.CreatedAt, ev.ID}, State: "pending",
				Op: SyncOperation{V: 1, OperationID: opID, Kind: "lineage", ObjectID: object, CreatedAt: now.Unix(), Body: body}},
		})
	}
	if b, ok := store.(*SQLiteBackend); ok {
		b.mu.Lock()
		defer b.mu.Unlock()
		tx, err := b.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		for batch := range slices.Chunk(entries, 256) {
			raw := string(mustSyncJSON(batch))
			// The normal pending triggers still derive the staging count.
			for _, query := range []string{
				`INSERT INTO memory_graph_sync_events(space,event_id,event_kind,created_at,disposition,event_json)
				 SELECT ?1,value->>'$.event.event_id',value->>'$.event.event_kind',value->>'$.event.created_at','pending',value->'$.event.event' FROM json_each(?2)`,
				`INSERT INTO memory_graph_sync_operations(space,operation_id,event_id,object_kind,object_id,predecessors_json,envelope_json,state,created_at)
				 SELECT ?1,value->>'$.op.operation_id',value->>'$.event.event_id','lineage',value->>'$.op.operation.object_id','[]',value->'$.op','pending',(value->>'$.event.created_at')*1000 FROM json_each(?2)`,
				`INSERT INTO memory_graph_sync_operation_refs(space,object_id,operation_id)
				 SELECT ?1,value->>'$.op.operation.object_id',value->>'$.op.operation_id' FROM json_each(?2)`,
				`INSERT INTO memory_graph_sync_pending(space,missing_object_id,operation_id)
				 SELECT ?1,value->>'$.op.operation.object_id',value->>'$.op.operation_id' FROM json_each(?2)`,
			} {
				if _, err := tx.ExecContext(ctx, query, key, raw); err != nil {
					return err
				}
			}
		}
		// Check a complete entry so a schema drift can't silently turn the
		// capacity setup into dangling pending rows with a plausible count.
		e := entries[0]
		var coherent bool
		err = tx.QueryRowContext(ctx, `SELECT EXISTS(
		 SELECT 1 FROM memory_graph_sync_events e
		 JOIN memory_graph_sync_operations o ON o.space=e.space AND o.event_id=e.event_id
		 JOIN memory_graph_sync_operation_refs r ON r.space=o.space AND r.operation_id=o.operation_id AND r.object_id=o.object_id
		 JOIN memory_graph_sync_pending p ON p.space=r.space AND p.operation_id=r.operation_id AND p.missing_object_id=r.object_id
		 WHERE e.space=? AND e.event_id=? AND o.operation_id=? AND e.event_json=json(?) AND o.envelope_json=json(?))`,
			key, e.Event.ID, e.Op.ID, string(mustSyncJSON(e.Event.Event)), string(mustSyncJSON(e.Op))).Scan(&coherent)
		if err != nil || !coherent {
			return fmt.Errorf("incoherent bulk staging fixture: coherent=%t err=%v", coherent, err)
		}
		return tx.Commit()
	}
	return store.syncTransaction(ctx, space, func(r *syncReplica) error {
		for _, row := range entries {
			r.events[row.Event.ID] = row.Event
			r.ops[row.Op.ID] = row.Op
			r.addPending(row.Op.ID, row.Op.Op.ObjectID)
		}
		return nil
	})
}

func TestSyncReplicaStagingLimit(t *testing.T) {
	eachSyncStore(t, func(t *testing.T, open func(*testing.T) SyncReplicaStore) {
		ctx := context.Background()
		now := time.Unix(1800000000, 0).UTC()
		sender, _, in := syncFixture(t, open(t))
		head, err := sender.BuildHead(ctx, in, now, nil)
		if err != nil {
			t.Fatal(err)
		}
		pin, err := sender.BuildLineageLog(ctx, SyncLogInput{ID: "capacity pin", CreatedAt: now.Add(time.Second)}, in, now.Add(time.Minute), &head)
		if err != nil {
			t.Fatal(err)
		}
		noise := in
		noise.Record.ID = "unrelated-r"
		noise.Record.LineageID = "unrelated-l"
		noise.Lineage.ID = "unrelated-l"
		noise.Lineage.HeadRecordID = "unrelated-r"
		other, err := sender.BuildHead(ctx, noise, now, nil)
		if err != nil {
			t.Fatal(err)
		}
		store := open(t)
		recv, _, _ := syncFixture(t, store)
		if got, err := recv.ApplyRemoteEvent(ctx, pin, now); err != nil || got.Disposition != "pending" {
			t.Fatalf("pin: %+v %v", got, err)
		}
		if err := seedSyncStagingFixture(ctx, store, recv.Space, now); err != nil {
			t.Fatal(err)
		}
		if status, err := store.SyncReplicaStatus(ctx, recv.Space); err != nil || status.Pending != syncPendingLimit || !status.Incomplete {
			t.Fatalf("seeded capacity: %+v %v", status, err)
		}
		if got, err := recv.ApplyRemoteEvent(ctx, other, now); err != nil || got.Disposition != "incomplete" || !got.Incomplete {
			t.Fatalf("unrelated at capacity: %+v %v", got, err)
		}
		if _, found, err := store.syncLookupEvent(ctx, recv.Space, other.ID.Hex()); err != nil || found {
			t.Fatalf("declined event recorded: %t %v", found, err)
		}
		if got, err := recv.ApplyRemoteEvent(ctx, head, now); err != nil || got.Disposition != "applied" || got.Incomplete {
			t.Fatalf("drain: %+v %v", got, err)
		}
		if status, err := store.SyncReplicaStatus(ctx, recv.Space); err != nil || status.Pending != syncPendingLimit-1 || status.Incomplete {
			t.Fatalf("status: %+v %v", status, err)
		}
		if got, err := recv.ApplyRemoteEvent(ctx, other, now); err != nil || got.Disposition != "applied" {
			t.Fatalf("reconciliation replay: %+v %v", got, err)
		}
	})
}

func TestSyncReplicaPortableSuppression(t *testing.T) {
	eachSyncStore(t, func(t *testing.T, open func(*testing.T) SyncReplicaStore) {
		ctx := context.Background()
		now := time.Unix(1800000000, 0).UTC()
		sender, _, in := syncFixture(t, open(t))
		a, err := sender.BuildHead(ctx, in, now, nil)
		if err != nil {
			t.Fatal(err)
		}
		left, err := sender.DecodeHead(ctx, a, now)
		if err != nil {
			t.Fatal(err)
		}
		other := in
		other.Record.ID = "suppression-right"
		other.Record.LineageID = "suppression-right-line"
		other.Lineage.ID = other.Record.LineageID
		other.Lineage.HeadRecordID = other.Record.ID
		b, err := sender.BuildHead(ctx, other, now, nil)
		if err != nil {
			t.Fatal(err)
		}
		right, err := sender.DecodeHead(ctx, b, now)
		if err != nil {
			t.Fatal(err)
		}
		body := SyncLink{Partition: SyncPartition{Scope: "agent"}, Kind: LinkContradicts, SourceLineageID: in.Lineage.ID, TargetLineageID: other.Lineage.ID, Evidence: []string{in.Record.ID, other.Record.ID}, Confidence: .5, State: LinkRemoved, Class: "reviewed", Producer: GraphSourceCuration}
		remove, err := sender.BuildGraphLog(ctx, SyncLogInput{ID: "remove", CreatedAt: now}, "first", &body, func(context.Context, SyncRef, string) error { return nil }, now)
		if err != nil {
			t.Fatal(err)
		}
		log, err := sender.DecodeLog(ctx, remove, now)
		if err != nil {
			t.Fatal(err)
		}
		wire := log.Body.(*SyncLink)
		if wire.Producer != GraphSourceCuration || !syncHex(wire.AssertionKey) {
			t.Fatalf("missing portable identity: %+v", wire)
		}
		body.State = LinkActive
		again, err := sender.BuildGraphLog(ctx, SyncLogInput{ID: "recreate", CreatedAt: now.Add(time.Second)}, "second", &body, func(context.Context, SyncRef, string) error { return nil }, now)
		if err != nil {
			t.Fatal(err)
		}
		store := open(t)
		recv, _, _ := syncFixture(t, store)
		for _, e := range []nostr.Event{remove, again, a, b} {
			if got, err := recv.ApplyRemoteEvent(ctx, e, now); err != nil || got.Disposition == "invalid" {
				t.Fatalf("apply: %+v %v", got, err)
			}
		}
		src, dst := syncLocalID(recv.Space.key(), "lineage", left.Record.LineageID), syncLocalID(recv.Space.key(), "lineage", right.Record.LineageID)
		if src > dst {
			src, dst = dst, src
		}
		key, err := recv.ResolvePartition(body.Partition)
		if err != nil {
			t.Fatal(err)
		}
		local := PutGraphLink{
			Link:     MemoryLink{LinkID: "new-local", PartitionKey: key, Kind: LinkContradicts, SrcLineageID: src, DstLineageID: dst, Producer: "system:curation", AssertionKey: "different-private-key"},
			Revision: MemoryLinkRevision{RevisionID: "new-local-rev", LinkID: "new-local", State: LinkProposed, Confidence: .5, CreatedAt: now, Provenance: GraphProvenance{SourceClass: GraphSourceCuration, ActorID: "system:curation", Evidence: []GraphEvidence{{syncLocalID(recv.Space.key(), "version", left.Record.VersionID), EvidenceSupport}}}},
		}
		graph := store.(GraphStore)
		receipt, err := graph.ApplyGraphMutation(ctx, GraphMutation{Change: local}, GraphActor{ID: "system:curation", PartitionKey: key, Now: now})
		if err != nil || len(receipt.Changed) != 0 {
			t.Fatalf("local producer bypassed suppression: %+v %v", receipt, err)
		}
		err = store.syncTransaction(ctx, recv.Space, func(r *syncReplica) error {
			if len(r.graph.Links) != 2 {
				t.Fatalf("expected the two historical UUIDs only, got %d", len(r.graph.Links))
			}
			for _, l := range r.graph.Links {
				if r.graph.LinkRevisions[l.HeadRevisionID].State != LinkRemoved {
					t.Fatalf("suppression failed: %+v", l)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	})
}

func TestSyncReplicaAtomicApplyAndOperationDedupe(t *testing.T) {
	eachSyncStore(t, func(t *testing.T, open func(*testing.T) SyncReplicaStore) {
		ctx := context.Background()
		now := time.Unix(1800000000, 0).UTC()
		sender, _, in := syncFixture(t, open(t))
		head, err := sender.BuildHead(ctx, in, now, nil)
		if err != nil {
			t.Fatal(err)
		}
		store := open(t)
		recv, _, _ := syncFixture(t, store)
		var clear func()
		switch a := store.(type) {
		case *SQLiteBackend:
			if _, err := a.db.Exec(`CREATE TRIGGER sync_test_abort BEFORE INSERT ON memory_records BEGIN SELECT RAISE(ABORT,'fixture'); END`); err != nil {
				t.Fatal(err)
			}
			clear = func() {
				if _, err := a.db.Exec("DROP TRIGGER sync_test_abort"); err != nil {
					t.Fatal(err)
				}
			}
		case *JSONGraph:
			replace := a.replace
			a.replace = func(string, string) error { return fmt.Errorf("fixture") }
			clear = func() { a.replace = replace }
		}
		if _, err := recv.ApplyRemoteEvent(ctx, head, now); err == nil {
			t.Fatal("injected write failure not returned")
		}
		clear()
		got, err := store.SyncEvents(ctx, recv.Space)
		if err != nil || len(got) != 0 {
			t.Fatalf("failed apply retained event: %+v %v", got, err)
		}
		if result, err := recv.ApplyRemoteEvent(ctx, head, now); err != nil || result.Disposition != "applied" {
			t.Fatalf("retry: %+v %v", result, err)
		}
		event, err := sender.BuildVersionLog(ctx, SyncLogInput{ID: "repeat-version", CreatedAt: now}, in, now)
		if err != nil {
			t.Fatal(err)
		}
		plain, err := sender.decrypt(ctx, event.Content)
		if err != nil {
			t.Fatal(err)
		}
		duplicate, err := sender.sign(ctx, nostr.Event{Kind: event.Kind, PubKey: event.PubKey, CreatedAt: event.CreatedAt + 1, Tags: event.Tags}, []byte(plain))
		if err != nil {
			t.Fatal(err)
		}
		if result, err := recv.ApplyRemoteEvent(ctx, event, now); err != nil || result.Disposition != "applied" {
			t.Fatalf("first operation: %+v %v", result, err)
		}
		if result, err := recv.ApplyRemoteEvent(ctx, duplicate, now); err != nil || result.Disposition != "replaced" {
			t.Fatalf("duplicate UUID: %+v %v", result, err)
		}
		err = store.syncTransaction(ctx, recv.Space, func(r *syncReplica) error {
			if len(r.graph.Records) != 1 || len(r.ops) != 2 || len(r.events) != 3 {
				t.Fatal("duplicate applied again")
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	})
}

func TestSyncReplicaRevokedHeadDoesNotFallBack(t *testing.T) {
	eachSyncStore(t, func(t *testing.T, open func(*testing.T) SyncReplicaStore) {
		ctx := context.Background()
		now := time.Unix(1800000000, 0).UTC()
		sender, _, in := syncFixture(t, open(t))
		old, err := sender.BuildHead(ctx, in, now, nil)
		if err != nil {
			t.Fatal(err)
		}
		next := in
		next.Record.ID = "new-version"
		next.Record.Text = "new content"
		next.Lineage.HeadRecordID = next.Record.ID
		head, err := sender.BuildHead(ctx, next, now, &old)
		if err != nil {
			t.Fatal(err)
		}
		h, err := sender.DecodeHead(ctx, head, now)
		if err != nil {
			t.Fatal(err)
		}
		rev, err := sender.buildLog(ctx, SyncLogInput{ID: "revoke-head-version", CreatedAt: now}, h.Record.VersionID, &SyncRevoke{[]string{h.Record.VersionID}}, now)
		if err != nil {
			t.Fatal(err)
		}
		for _, all := range [][]nostr.Event{{head, rev, old}, {old, rev, head}, {rev, head, old}} {
			store := open(t)
			recv, _, _ := syncFixture(t, store)
			for _, ev := range all {
				if _, err := recv.ApplyRemoteEvent(ctx, ev, now); err != nil {
					t.Fatal(err)
				}
			}
			if err := store.syncTransaction(ctx, recv.Space, func(r *syncReplica) error {
				l := r.graph.Lineages[r.mapped("lineage", h.Record.LineageID)]
				if l.RetiredAt == nil || l.HeadRecordID != "" {
					t.Fatalf("revoked head fell back: %+v", l)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
	})
}

func TestSyncReplicaLateRevokedMentionDrainsAssignment(t *testing.T) {
	eachSyncStore(t, func(t *testing.T, open func(*testing.T) SyncReplicaStore) {
		ctx := t.Context()
		c, _, _ := syncFixture(t, open(t))
		now := time.Unix(1800000000, 0).UTC()
		version, mention, assignment := uuid.NewString(), uuid.NewString(), uuid.NewString()
		part := SyncPartition{Scope: "agent"}
		log := func(target string, body syncLogBody) nostr.Event {
			t.Helper()
			e, err := c.buildLog(ctx, SyncLogInput{ID: uuid.NewString(), CreatedAt: now}, target, body, now)
			if err != nil {
				t.Fatal(err)
			}
			return e
		}
		m := log(mention, &SyncMention{Partition: part, VersionID: version, Kind: EntityTool, Label: "tool", ByteEnd: 4, Confidence: 1})
		a := log(assignment, &SyncAssignment{Partition: part, MentionID: mention})
		rev := log(version, &SyncRevoke{ObjectIDs: []string{version}})
		for _, order := range [][]nostr.Event{{a, rev, m}, {rev, m, a}} {
			peer := open(t)
			recv, _, _ := syncFixture(t, peer)
			for _, e := range order {
				if _, err := recv.ApplyRemoteEvent(ctx, e, now); err != nil {
					t.Fatal(err)
				}
			}
			if err := peer.syncTransaction(ctx, recv.Space, func(r *syncReplica) error {
				if len(r.pendingOps) != 0 || !r.wireDenied(assignment) || r.events[a.ID.Hex()].Event != nil {
					t.Fatal("assignment still held after its immutable dependency was revoked")
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
	})
}

func TestSyncTombstoneDoesNotNeedRevokeToFenceOldHeads(t *testing.T) {
	eachSyncStore(t, func(t *testing.T, open func(*testing.T) SyncReplicaStore) {
		ctx := t.Context()
		now := time.Unix(1800000000, 0).UTC()
		c, _, in := syncFixture(t, open(t))
		first, err := c.BuildHead(ctx, in, now, nil)
		if err != nil {
			t.Fatal(err)
		}
		in.Record.ID, in.Record.Text, in.Lineage.HeadRecordID = "next", "next text", "next"
		second, err := c.BuildHead(ctx, in, now, &first)
		if err != nil {
			t.Fatal(err)
		}
		m, err := c.mapLocal(ctx, "lineage", in.Lineage.ID)
		if err != nil {
			t.Fatal(err)
		}
		tomb, err := c.buildEngram(ctx, m, nipae.Body{Slug: syncSlugPrefix + m.ObjectID}, now, &second)
		if err != nil {
			t.Fatal(err)
		}
		for _, events := range [][]nostr.Event{{first, second, tomb, first}, {tomb, second, first}} {
			s := open(t)
			recv, _, _ := syncFixture(t, s)
			for _, e := range events {
				if _, err := recv.ApplyRemoteEvent(ctx, e, now); err != nil {
					t.Fatal(err)
				}
			}
			if err := s.syncTransaction(ctx, recv.Space, func(r *syncReplica) error {
				l := r.graph.Lineages[r.mapped("lineage", m.ObjectID)]
				if l.ID == "" || l.RetiredAt == nil || l.HeadRecordID != "" {
					t.Fatalf("tombstoned lineage has a visible head: %+v", l)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
	})
}

func TestSyncReplicaAliasAndRevokedAssignmentConvergence(t *testing.T) {
	eachSyncStore(t, func(t *testing.T, open func(*testing.T) SyncReplicaStore) {
		ctx := context.Background()
		now := time.Unix(1800000000, 0).UTC()
		sender, _, in := syncFixture(t, open(t))
		head, err := sender.BuildHead(ctx, in, now, nil)
		if err != nil {
			t.Fatal(err)
		}
		h, err := sender.DecodeHead(ctx, head, now)
		if err != nil {
			t.Fatal(err)
		}
		older, newer := uuid.NewString(), uuid.NewString()
		m1, m2, e1, e2 := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
		part := SyncPartition{Scope: "agent"}
		log := func(name, id string, b syncLogBody, delta time.Duration, predecessors ...string) nostr.Event {
			t.Helper()
			ev, err := sender.buildLog(ctx, SyncLogInput{ID: name, Predecessors: predecessors, CreatedAt: now.Add(delta)}, id, b, now)
			if err != nil {
				t.Fatal(err)
			}
			return ev
		}
		mention := &SyncMention{Partition: part, VersionID: h.Record.VersionID, Kind: EntityPerson, Label: "replicated", ByteEnd: 10, Confidence: .9}
		wire1, wire2 := log("m1", m1, mention, 0), log("m2", m2, mention, time.Second)
		entity1 := log("e1", e1, &SyncEntity{Partition: part, Kind: EntityPerson, Aliases: []SyncAlias{{m1, "replicated"}}}, 0)
		entity2 := log("e2", e2, &SyncEntity{Partition: part, Kind: EntityPerson, Aliases: []SyncAlias{{m2, "replicated"}}}, 0)
		first := log("first", older, &SyncAssignment{Partition: part, MentionID: m1, EntityID: e1}, 0)
		second := log("second", newer, &SyncAssignment{Partition: part, MentionID: m2, EntityID: e2}, time.Second)
		rev := log("revoke", newer, &SyncRevoke{[]string{newer}}, time.Second)
		waiter := log("waiter", h.Record.LineageID, &SyncLineage{Partition: part, Pinned: true}, time.Second, "second")
		wantEvent := waiter.ID.Hex()
		// The last order explicitly stages the successor and its predecessor
		// before revocation transitions that predecessor out of staging.
		for _, events := range [][]nostr.Event{
			{head, wire1, wire2, entity1, entity2, first, second, waiter, rev},
			{rev, waiter, second, first, entity2, entity1, wire2, wire1, head},
			{waiter, second, rev, first, entity2, entity1, wire2, wire1, head},
		} {
			store := open(t)
			recv, _, _ := syncFixture(t, store)
			for _, e := range events {
				got, err := recv.ApplyRemoteEvent(ctx, e, now)
				if err != nil || got.Disposition == "invalid" {
					t.Fatalf("apply: %+v %v", got, err)
				}
			}
			if err := store.syncTransaction(ctx, recv.Space, func(r *syncReplica) error {
				id := r.mapped("mention", m1)
				if len(r.graph.Mentions) != 1 || r.mapped("mention", m2) != id {
					t.Fatalf("mention UUIDs did not coalesce: %d %s %s", len(r.graph.Mentions), id, r.mapped("mention", m2))
				}
				if m := r.graph.Mentions[id]; m.HeadAssignmentID != r.mapped("assignment", older) {
					t.Fatalf("assignment fallback failed: %+v", m)
				}
				if o := r.events[wantEvent]; o.State != "applied" || len(r.pendingOps) != 0 {
					t.Fatalf("successor left waiting: %+v", o)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
	})
}
