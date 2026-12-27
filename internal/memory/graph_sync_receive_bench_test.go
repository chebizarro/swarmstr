package memory

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"fiatjaf.com/nostr"
	cascadia "git.sharegap.net/cascadia/cascadia-go"
	"github.com/google/uuid"
)

const syncReceiveHubDegree = 10_000
const syncReceiveWakeups = 32

// BenchmarkGraphSyncReceive measures one inbound event, not sender preparation,
// fixture loading or relay I/O. Mutating samples start from fresh authorities.
func BenchmarkGraphSyncReceive(b *testing.B) {
	for _, fixture := range []struct {
		backend        string
		degree, staged int
		scenarios      []string
	}{
		{"sqlite", syncReceiveHubDegree, 9999, []string{"reject_signature", "commit_head", "wake_32", "stage_9999", "revoke_hub", "suppress_link"}},
		{"json", syncReceiveHubDegree, 9999, []string{"reject_signature", "commit_head", "wake_32", "stage_9999", "revoke_hub", "suppress_link"}},
		{"sqlite", 1000, 999, []string{"commit_head", "stage_999"}},
	} {
		backend := fixture.backend
		b.Run(fmt.Sprintf("%s/hub_%d", backend, fixture.degree), func(b *testing.B) {
			for _, scenario := range fixture.scenarios {
				b.Run(scenario, func(b *testing.B) {
					b.StopTimer()
					b.ReportAllocs()
					root := b.TempDir()
					if scenario == "reject_signature" {
						// Read-only: reuse the populated authority.
						syncReceiveSample(b, root, backend, scenario, b.N, fixture.degree, fixture.staged)
					} else {
						for range b.N {
							syncReceiveSample(b, root, backend, scenario, 1, fixture.degree, fixture.staged)
						}
					}
					b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "events/s")
				})
			}
		})
	}
}

func syncReceiveSample(b *testing.B, root, backend, scenario string, count, degree, staged int) {
	b.Helper()
	ctx := context.Background()
	now := time.Unix(1_800_000_000, 0).UTC()
	dir, err := os.MkdirTemp(root, "sample-")
	if err != nil {
		b.Fatal(err)
	}
	defer os.RemoveAll(dir)
	f, err := openGraphEvalFixture(ctx, dir, backend, "receive")
	if err != nil {
		b.Fatal(err)
	}
	defer func() {
		if err := f.Close(); err != nil {
			b.Error(err)
		}
	}()
	store := f.graphEvalAuthority.(SyncReplicaStore)
	recv, _, _ := syncFixture(b, store)
	sender, _, in := syncFixture(b, syncDraft{newJSONGraphSnapshot()})
	f.actor.Now = now.Add(-time.Hour)
	head, err := sender.BuildHead(ctx, in, now, nil)
	if err != nil {
		b.Fatal(err)
	}
	event := head
	want := SyncApplyResult{Disposition: "applied"}
	wantPending := 0
	var waiters []nostr.Event
	pin := func() nostr.Event {
		e, err := sender.BuildLineageLog(ctx, SyncLogInput{ID: uuid.NewString(), CreatedAt: now}, in, now, &head)
		if err != nil {
			b.Fatal(err)
		}
		return e
	}
	switch scenario {
	case "reject_signature":
		event.Sig[0] ^= 1
		want.Disposition = "invalid"
	case "wake_32":
		for range syncReceiveWakeups {
			e := pin()
			if got, err := recv.ApplyRemoteEvent(ctx, e, now); err != nil || got.Disposition != "pending" {
				b.Fatalf("seed waiter: %+v, %v", got, err)
			}
			waiters = append(waiters, e)
		}
	case "stage_9999", "stage_999":
		event = pin()
		wantPending = staged + 1
		want = SyncApplyResult{Disposition: "pending", Incomplete: wantPending >= syncPendingLimit}
	}

	if scenario == "suppress_link" {
		f.binding.OwnerPubKey = recv.Space.Owner.Hex()
		f.actor.PartitionKey, err = f.binding.Key(MemoryRecordScopeUser)
		if err != nil {
			b.Fatal(err)
		}
	}

	// Batch the shared eval hub in setup rather than committing a snapshot
	// for each individual graph mutation, especially on JSON.
	err = store.syncTransaction(ctx, recv.Space, func(r *syncReplica) error {
		if err := seedSyncReceiveHub(ctx, f, r.graph, degree); err != nil {
			return err
		}
		if scenario == "suppress_link" {
			seedSyncReceiveSuppression(r.graph)
		}
		if wantPending != 0 {
			return seedSyncReceivePending(ctx, sender, r, now, staged)
		}
		return nil
	})
	if err != nil {
		b.Fatal(err)
	}
	var revoked SyncObject
	if scenario == "revoke_hub" {
		hub, ok, err := f.recallRecord(ctx, "hub")
		if err != nil || !ok {
			b.Fatalf("hub fixture: found=%t, %v", ok, err)
		}
		revoked, err = recv.mapLocal(ctx, "lineage", hub.LineageID)
		if err != nil {
			b.Fatal(err)
		}
		event, err = sender.buildLog(ctx, SyncLogInput{ID: "revoke-hub", CreatedAt: now}, revoked.ObjectID, &SyncRevoke{[]string{revoked.ObjectID}}, now)
		if err != nil {
			b.Fatal(err)
		}
	}

	if scenario == "suppress_link" {
		event = syncReceiveSuppressionEvent(b, ctx, f, recv, now, "remote-hub-edge", LinkRemoved)
	}

	b.StartTimer()
	for range count {
		got, err := recv.ApplyRemoteEvent(ctx, event, now)
		if err != nil || got != want {
			b.StopTimer()
			b.Fatalf("receive: got %+v, %v; want %+v", got, err, want)
		}
	}
	b.StopTimer()

	state, found, err := store.syncLookupEvent(ctx, recv.Space, event.ID.Hex())
	if err != nil || found != (want.Disposition != "invalid") || found && state != want.Disposition {
		b.Fatalf("event ledger: state=%q, found=%t, %v", state, found, err)
	}
	if status, err := store.SyncReplicaStatus(ctx, recv.Space); err != nil || status.Pending != wantPending || status.Incomplete != want.Incomplete {
		b.Fatalf("replica status: %+v, %v; want pending=%d, incomplete=%t", status, err, wantPending, want.Incomplete)
	}
	for _, waiter := range waiters {
		if state, found, err := store.syncLookupEvent(ctx, recv.Space, waiter.ID.Hex()); err != nil || !found || state != "applied" {
			b.Fatalf("woken waiter: state=%q, found=%t, %v", state, found, err)
		}
	}
	if scenario == "commit_head" || scenario == "wake_32" {
		h, err := sender.DecodeHead(ctx, head, now)
		if err != nil {
			b.Fatal(err)
		}
		_, version := h.targets()
		m, found, err := store.lookupSyncObject(ctx, SyncObjectRequest{Space: recv.Space, Kind: "version", ObjectID: version})
		if err != nil || !found {
			b.Fatalf("version mapping: found=%t, %v", found, err)
		}
		if r, found, err := f.recallRecord(ctx, m.LocalID); err != nil || !found || r.Text != in.Record.Text {
			b.Fatalf("committed record: found=%t, %v", found, err)
		}
	}
	if scenario == "suppress_link" {
		if err := store.syncTransaction(ctx, recv.Space, func(r *syncReplica) error {
			for id, want := range map[string]LinkState{"leaf-00000-edge": LinkRemoved, "leaf-00001-edge": LinkActive} {
				if got := r.graph.LinkRevisions[r.graph.Links[id].HeadRevisionID].State; got != want {
					b.Errorf("link %s: got %s, want %s", id, got, want)
				}
			}
			return nil
		}); err != nil {
			b.Fatal(err)
		}
	}
	if scenario == "revoke_hub" {
		if err := store.syncTransaction(ctx, recv.Space, func(r *syncReplica) error {
			if !r.wireDenied(revoked.ObjectID) || r.graph.Lineages[revoked.LocalID].RetiredAt == nil {
				b.Error("hub revocation did not persist denial and retirement")
			}
			return nil
		}); err != nil {
			b.Fatal(err)
		}
	}
}

func seedSyncReceiveSuppression(s *jsonGraphSnapshot) {
	for _, id := range []string{"hub", "leaf-00000"} {
		lineage := s.Records[id].LineageID
		l := s.Lineages[lineage]
		l.Pinned = true
		s.Lineages[lineage] = l
	}
	edge := s.Links["leaf-00000-edge"]
	rev := s.LinkRevisions[edge.HeadRevisionID]
	rev.Provenance.SourceClass = GraphSourceCuration
	s.LinkRevisions[rev.RevisionID] = rev
}

func syncReceiveSuppressionEvent(t testing.TB, ctx context.Context, f graphEvalFixture, codec *MemorySyncCodec, now time.Time, id string, state LinkState) nostr.Event {
	t.Helper()
	var endpoints []MemoryRecord
	for _, id := range []string{"hub", "leaf-00000"} {
		r, ok, err := f.recallRecord(ctx, id)
		if err != nil || !ok {
			t.Fatalf("endpoint %s: found=%t, %v", id, ok, err)
		}
		endpoints = append(endpoints, r)
	}
	body := SyncLink{Partition: SyncPartition{Scope: "user"}, Kind: LinkRelatedTo,
		SourceLineageID: endpoints[0].LineageID, TargetLineageID: endpoints[1].LineageID,
		Evidence: []string{endpoints[0].ID, endpoints[1].ID}, Confidence: .8,
		State: state, Class: "reviewed", Producer: GraphSourceCuration}
	event, err := codec.BuildGraphLog(ctx, SyncLogInput{ID: id, CreatedAt: now}, id, &body,
		func(context.Context, SyncRef, string) error { return nil }, now)
	if err != nil {
		t.Fatal(err)
	}
	return event
}

func seedSyncReceiveHub(ctx context.Context, f graphEvalFixture, s *jsonGraphSnapshot, degree int) error {
	// Populate the executor's derived indexes (SQLite's durable snapshot
	// does not need them until a graph write).
	if err := s.validate(); err != nil {
		return err
	}
	apply := func(m GraphMutation, actor GraphActor) error {
		change, _, err := prepareGraphMutation(ctx, m, &actor)
		if err != nil {
			return err
		}
		e := jsonGraphExecutor{ctx: ctx, s: s, actor: actor}
		// Seed only the graph, not local projection work. The sync
		// transaction persists the same graph data on both authorities.
		switch v := change.(type) {
		case CreateGraphRecord:
			return e.createRecord(v.Record)
		case PutGraphLink:
			return e.putLink(v)
		default:
			return fmt.Errorf("unexpected hub fixture change %T", change)
		}
	}
	err := seedGraphEvalHub(degree, func(id, text string) (MemoryRecord, error) {
		m, actor := f.recordMutation(id, text, "visible")
		err := apply(m, actor)
		return s.Records[id], err
	}, func(id string, hub, leaf MemoryRecord) error {
		return apply(f.linkMutation(id, hub, leaf, LinkActive), f.actor)
	})
	if err == nil && len(s.Links) != degree {
		return fmt.Errorf("hub fixture has %d links, want %d", len(s.Links), degree)
	}
	return err
}

// Batch the durable representation of independent missing-lineage operations
// in setup. Sign and encrypt the events so ledger row sizes match the workload.
func seedSyncReceivePending(ctx context.Context, sender *MemorySyncCodec, r *syncReplica, now time.Time, count int) error {
	body := mustSyncJSON(&SyncLineage{Pinned: true, Partition: SyncPartition{Scope: "agent"}})
	for range count {
		id, target := uuid.NewString(), uuid.NewString()
		op := SyncOperation{V: 1, OperationID: id, Kind: "lineage", ObjectID: target, CreatedAt: now.Unix(), Body: body}
		event, err := sender.sign(ctx, nostr.Event{PubKey: r.space.Agent, Kind: cascadia.NIP78_APP_DATA_REGULAR,
			Tags: syncLogTags(r.space.Owner), CreatedAt: nostr.Timestamp(now.Unix())}, mustSyncJSON(op))
		if err != nil {
			return err
		}
		r.events[event.ID.Hex()] = SyncStoredEvent{Space: r.space.key(), ID: event.ID.Hex(), Kind: event.Kind, At: event.CreatedAt, State: "pending", Event: &event}
		r.ops[id] = syncStoredOperation{Space: r.space.key(), ID: id, Order: SyncEventOrder{event.CreatedAt, event.ID}, Op: op, State: "pending"}
		r.addPending(id, target)
	}
	return nil
}
