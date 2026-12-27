package memory

import (
	"context"
	"testing"
	"time"

	"fiatjaf.com/nostr"
)

func TestLegacyLinkSuppressionMatchesAnyMapping(t *testing.T) {
	codec, _, _ := syncFixture(t, syncDraft{newJSONGraphSnapshot()})
	space := codec.Space.key()
	const old = "00000000-0000-4000-8000-000000000001"
	const current = "00000000-0000-4000-8000-000000000002"
	const target = "00000000-0000-4000-8000-000000000003"
	p := GraphSourceCuration
	l := MemoryLink{LinkID: "link", PartitionKey: "part", Kind: LinkContradicts, SrcLineageID: "a", DstLineageID: "b", HeadRevisionID: "active"}
	rev := MemoryLinkRevision{RevisionID: "active", LinkID: "link", State: LinkActive, Provenance: GraphProvenance{SourceClass: p}}
	objects := []SyncObject{
		{Space: space, Kind: "lineage", ObjectID: old, LocalID: "a", Revoked: true},
		{Space: space, Kind: "lineage", ObjectID: current, LocalID: "a"},
		{Space: space, Kind: "lineage", ObjectID: target, LocalID: "b"},
	}
	for _, src := range []string{old, current} {
		for range 128 {
			s := newJSONGraphSnapshot()
			s.SyncObjects = objects
			s.Links[l.LinkID] = l
			s.LinkRevisions[rev.RevisionID] = rev
			s.denials = map[[2]string]bool{}
			r := newSyncReplica(codec.Space, s)
			key := portableLinkAssertionKey(p, l.Kind, src, target, "", nil)
			r.markSuppressed(l.PartitionKey, &SyncLink{Producer: p, AssertionKey: key}, "", time.Unix(1800000000, 0))
			if got := s.LinkRevisions[s.Links[l.LinkID].HeadRevisionID].State; got != LinkRemoved {
				t.Fatalf("source mapping %s: got %s, want removed", src, got)
			}
		}
	}
}

func TestSyncSuppressionSurvivesReshare(t *testing.T) {
	for _, test := range []struct {
		name, backend string
		opaque        bool
	}{
		{"sqlite", "sqlite", false}, {"json", "json", false},
		{"opaque/sqlite", "sqlite", true}, {"opaque/json", "json", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			now := time.Unix(1800000000, 0).UTC()
			f, err := openGraphEvalFixture(ctx, t.TempDir(), test.backend, "suppress")
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			store := f.graphEvalAuthority.(SyncReplicaStore)
			codec, _, _ := syncFixture(t, store)
			f.binding.OwnerPubKey = codec.Space.Owner.Hex()
			f.actor.PartitionKey, err = f.binding.Key(MemoryRecordScopeUser)
			if err != nil {
				t.Fatal(err)
			}
			transact := func(fn func(*syncReplica) error) {
				t.Helper()
				if err := store.syncTransaction(ctx, codec.Space, fn); err != nil {
					t.Fatal(err)
				}
			}
			transact(func(r *syncReplica) error {
				if err := seedSyncReceiveHub(ctx, f, r.graph, 3); err != nil {
					return err
				}
				seedSyncReceiveSuppression(r.graph)
				return nil
			})
			removed := syncReceiveSuppressionEvent(t, ctx, f, codec, now, "remote-remove", LinkRemoved)
			removeLog, err := codec.DecodeLog(ctx, removed, now)
			if err != nil {
				t.Fatal(err)
			}
			link := *removeLog.Body.(*SyncLink)
			key := link.AssertionKey
			if test.opaque {
				// A decoder-compatible older producer may carry an opaque
				// key not derived from the shipped tuple.
				link.SourceLineageID, link.TargetLineageID = link.TargetLineageID, link.SourceLineageID
				removed, err = codec.buildLog(ctx, SyncLogInput{ID: "opaque-remove", CreatedAt: now}, removeLog.Operation.ObjectID, &link, now)
				if err != nil {
					t.Fatal(err)
				}
			}
			// Stored keys match independently of the local link's endpoints.
			if b, ok := store.(*SQLiteBackend); ok {
				if _, err := b.db.Exec(`DROP INDEX memory_graph_link_revision_suppression`); err != nil {
					t.Fatal(err)
				}
			}
			transact(func(r *syncReplica) error {
				l := r.graph.Links["leaf-00002-edge"]
				rev := r.graph.LinkRevisions[l.HeadRevisionID]
				// Insert a head revision as an existing v2 store would have.
				rev.PreviousRevisionID = rev.RevisionID
				rev.RevisionID = "stored-portable-key"
				rev.Provenance.SourceClass = GraphSourceCuration
				rev.Provenance.AssertionKey = key
				r.graph.LinkRevisions[rev.RevisionID] = rev
				r.setEvidence("link", rev.RevisionID, rev.Provenance)
				l.HeadRevisionID = rev.RevisionID
				r.graph.Links[l.LinkID] = l
				return nil
			})
			if b, ok := store.(*SQLiteBackend); ok {
				for range 2 {
					if err := b.ensureGraphSchema(ctx); err != nil {
						t.Fatal(err)
					}
				}
			}
			if got, err := codec.ApplyRemoteEvent(ctx, removed, now); err != nil || got.Disposition != "applied" {
				t.Fatalf("apply removal: %+v, %v", got, err)
			}
			// Reflection includes evidence in its identity, unlike curation.
			reflection := *removeLog.Body.(*SyncLink)
			reflection.Producer = GraphSourceReflection
			root, err := codec.mapLocal(ctx, "link", "reflection-remove")
			if err != nil {
				t.Fatal(err)
			}
			reflection.AssertionKey = portableLinkAssertionKey(reflection.Producer, reflection.Kind, reflection.SourceLineageID, reflection.TargetLineageID, root.ObjectID, reflection.Evidence)
			reflectionRemove, err := codec.buildLog(ctx, SyncLogInput{ID: "reflection-remove", CreatedAt: now}, root.ObjectID, &reflection, now)
			if err != nil {
				t.Fatal(err)
			}
			if got, err := codec.ApplyRemoteEvent(ctx, reflectionRemove, now); err != nil || got.Disposition != "applied" {
				t.Fatalf("apply reflection removal: %+v, %v", got, err)
			}
			transact(func(r *syncReplica) error {
				for id, want := range map[string]LinkState{"leaf-00000-edge": LinkRemoved, "leaf-00001-edge": LinkActive, "leaf-00002-edge": LinkRemoved} {
					if got := r.graph.LinkRevisions[r.graph.Links[id].HeadRevisionID].State; got != want {
						t.Errorf("%s: got %s, want %s", id, got, want)
					}
				}
				// Sender-side revocation retires wire mappings, not the local
				// records; republishing will mint new active UUIDs.
				for ref, o := range r.objects {
					if ref.Kind == "version" || ref.Kind == "lineage" {
						o.Revoked = true
						r.objects[ref] = o
					}
				}
				return nil
			})
			now = now.Add(time.Second)
			active := syncReceiveSuppressionEvent(t, ctx, f, codec, now, "remote-reshare", LinkActive)
			activeLog, err := codec.DecodeLog(ctx, active, now)
			if err != nil || activeLog.Body.(*SyncLink).AssertionKey == key {
				t.Fatalf("expected a different key after resharing: %v", err)
			}
			if got, err := codec.ApplyRemoteEvent(ctx, active, now); err != nil || got.Disposition != "applied" {
				t.Fatalf("apply reshared link: %+v, %v", got, err)
			}
			transact(func(r *syncReplica) error {
				id := r.mapped("link", activeLog.Operation.ObjectID)
				if got := r.graph.LinkRevisions[r.graph.Links[id].HeadRevisionID].State; got != LinkRemoved {
					t.Fatalf("resharing revived a suppressed link: got %q", got)
				}
				return nil
			})

			for _, winnerFirst := range []bool{true, false} {
				prefix := "winner-first"
				if !winnerFirst {
					prefix = "loser-first"
				}
				root, err := codec.mapLocal(ctx, "link", prefix)
				if err != nil {
					t.Fatal(err)
				}
				body := *activeLog.Body.(*SyncLink)
				body.Producer = GraphSourceReflection
				body.AssertionKey = portableLinkAssertionKey(body.Producer, body.Kind, body.SourceLineageID, body.TargetLineageID, root.ObjectID, body.Evidence)
				loser, err := codec.buildLog(ctx, SyncLogInput{ID: prefix + "-loser", CreatedAt: now}, root.ObjectID, &body, now)
				if err != nil {
					t.Fatal(err)
				}
				body.Evidence = body.Evidence[:1]
				body.AssertionKey = portableLinkAssertionKey(body.Producer, body.Kind, body.SourceLineageID, body.TargetLineageID, root.ObjectID, body.Evidence)
				later := now.Add(time.Second)
				winner, err := codec.buildLog(ctx, SyncLogInput{ID: prefix + "-winner", CreatedAt: later}, root.ObjectID, &body, later)
				if err != nil {
					t.Fatal(err)
				}
				order := []nostr.Event{loser, winner}
				if winnerFirst {
					order[0], order[1] = order[1], order[0]
				}
				for _, event := range order {
					if got, err := codec.ApplyRemoteEvent(ctx, event, later); err != nil || got.Disposition == "invalid" || got.Disposition == "pending" {
						t.Fatalf("apply competing assertion: %+v, %v", got, err)
					}
				}
				transact(func(r *syncReplica) error {
					head := r.graph.LinkRevisions[r.graph.Links[root.LocalID].HeadRevisionID]
					if head.State != LinkActive || head.Provenance.AssertionKey != body.AssertionKey {
						t.Fatalf("%s: suppressed losing revision hid the winner: %+v", prefix, head)
					}
					return nil
				})
			}
		})
	}
}
