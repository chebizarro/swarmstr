package memory

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"fiatjaf.com/nostr"
	cascadia "git.sharegap.net/cascadia/cascadia-go"
)

func TestGraphSyncPublicationTransaction(t *testing.T) {
	eachSyncStore(t, func(t *testing.T, open func(*testing.T) SyncReplicaStore) {
		ctx := t.Context()
		store := open(t)
		c, _, fixture := syncFixture(t, store)
		notify := 0
		p := &syncPublishing{codec: c, wake: func() { notify++ }}
		var fail func() func()
		switch a := store.(type) {
		case *SQLiteBackend:
			a.syncPublisher = p
			fail = func() func() {
				if _, err := a.db.Exec(`CREATE TRIGGER fail_sync_commit BEFORE INSERT ON memory_graph_sync_events BEGIN SELECT RAISE(ABORT,'fixture replication write failure'); END`); err != nil {
					t.Fatal(err)
				}
				return func() {
					if _, err := a.db.Exec("DROP TRIGGER fail_sync_commit"); err != nil {
						t.Fatal(err)
					}
				}
			}
		case *JSONGraph:
			a.syncPublisher = p
			fail = func() func() {
				original := a.replace
				a.replace = func(string, string) error { return errors.New("fixture snapshot rename failure") }
				return func() { a.replace = original }
			}
		}
		rec := fixture.Record
		rec.LineageID = ""
		rec.Pinned = true
		actor := GraphActor{ID: "fixture", AgentID: c.LocalAgentID, PartitionKey: rec.PartitionKey, Now: time.Now(), Admin: true, ManualOperator: true}
		write := func() error {
			_, err := store.(GraphStore).ApplyGraphMutation(ctx, GraphMutation{Change: CreateGraphRecord{Record: rec}}, actor)
			return err
		}
		restore := fail()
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
		restore = fail()
		_, err := store.(GraphStore).ApplyGraphMutation(ctx, GraphMutation{Change: ForgetGraphRecord{rec.ID, "soft_delete"}}, actor)
		restore()
		if err == nil {
			t.Fatal("replication-storage failure did not roll back forget")
		}
		check(2)
		if notify != 1 {
			t.Fatal("rolled-back forget notified relay workers")
		}
	})
}

func TestGraphSyncForgetPublications(t *testing.T) {
	eachSyncStore(t, func(t *testing.T, open func(*testing.T) SyncReplicaStore) {
		for _, mode := range []string{"history", "head", "local_only", "session", "local_then_session", "unpin", "durable_unpin", "detached_head", "detached_session", "detached_local", "detached_unpin", "surviving_alias"} {
			t.Run(mode, func(t *testing.T) {
				ctx := t.Context()
				s := open(t)
				c, _, in := syncFixture(t, s)
				authority := &HybridIndex{authority: s.(GraphStore)}
				_, detach, err := EnableGraphSyncPublishing(ctx, authority, c, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer detach()
				rec := in.Record
				rec.LineageID, rec.Source.FilePath, rec.Pinned = "", "", true
				if mode == "durable_unpin" {
					rec.Metadata["durable"] = true
				}
				now := time.Unix(1800000000, 0).UTC()
				if mode == "session" || mode == "local_then_session" || strings.HasPrefix(mode, "detached_") {
					now = time.Now().UTC().Truncate(time.Second)
				}
				actor := GraphActor{ID: "owner", AgentID: c.LocalAgentID, PartitionKey: rec.PartitionKey, Now: now, Admin: true, ManualOperator: true}
				apply := func(change GraphChange) GraphReceipt {
					t.Helper()
					actor.Now = actor.Now.Add(time.Second)
					got, err := s.(GraphStore).ApplyGraphMutation(ctx, GraphMutation{Change: change}, actor)
					if err != nil {
						t.Fatal(err)
					}
					return got
				}
				events := func() []SyncStoredEvent {
					t.Helper()
					got, err := s.SyncEvents(ctx, c.Space)
					if err != nil {
						t.Fatal(err)
					}
					return got
				}
				sessionErase := func() {
					t.Helper()
					e := forgetEntry{ForgetReceipt: ForgetReceipt{SessionID: rec.Source.SessionID}, Aliases: []string{rec.Source.SessionID}, IDs: []string{rec.ID}}
					var err error
					switch a := s.(type) {
					case *SQLiteBackend:
						err = a.purgeForgotten(ctx, e)
					case *JSONGraph:
						_, err = a.purgeForgotten(ctx, e)
					}
					if err != nil {
						t.Fatal(err)
					}
				}
				apply(CreateGraphRecord{rec})
				headID := rec.ID
				historical := mode == "history" || mode == "surviving_alias"
				if historical || mode == "head" {
					prov := GraphProvenance{SourceClass: GraphSourceOperator, ActorID: actor.ID}
					mention := MemoryMention{ID: "mention", RecordID: rec.ID, Kind: EntityTool, Label: "replicated", ByteEnd: len("replicated"), Confidence: 1, Provenance: prov}
					entity := MemoryEntity{ID: "entity", Kind: EntityTool, PartitionKey: rec.PartitionKey, CreatedAt: actor.Now, Provenance: prov}
					assignment := MentionAssignment{RevisionID: "assignment", MentionID: mention.ID, EntityID: entity.ID, CreatedAt: actor.Now, Provenance: prov}
					apply(PutGraphMentions{Mentions: []MemoryMention{mention}, Entity: &entity, Assignments: []MentionAssignment{assignment}})
					next := rec
					next.ID, next.Text, next.Supersedes = "next", "next text", []string{rec.ID}
					apply(CreateGraphRecord{next})
					headID = next.ID
					if mode == "surviving_alias" {
						mention.ID, mention.RecordID, mention.Label, mention.ByteEnd = "survivor", headID, "next", 4
						assignment.RevisionID, assignment.MentionID = "survivor-assignment", mention.ID
						apply(PutGraphMentions{Mentions: []MemoryMention{mention}, Assignments: []MentionAssignment{assignment}})
					}
				}
				before := events()
				oldLogs := map[string]SyncLog{}
				var oldHead SyncHead
				for _, it := range before {
					switch it.Kind {
					case cascadia.NIPAE_AGENT_ENGRAM:
						h, err := c.DecodeHead(ctx, *it.Event, now)
						if err != nil {
							t.Fatal(err)
						}
						if h.Order.laterThan(oldHead.Order) {
							oldHead = h
						}
					case cascadia.NIP78_APP_DATA_REGULAR:
						log, err := c.DecodeLog(ctx, *it.Event, now)
						if err != nil {
							t.Fatal(err)
						}
						oldLogs[it.ID] = log
					}
				}
				if (mode == "history" || mode == "head") && len(oldLogs) != 6 {
					t.Fatalf("expected two versions, a link, mention, assignment, and entity; got %d logs", len(oldLogs))
				}
				detached := strings.HasPrefix(mode, "detached_")
				if detached {
					detach()
				}
				switch mode {
				case "history", "surviving_alias":
					apply(ForgetGraphRecord{rec.ID, "soft_delete"})
				case "head", "detached_head":
					apply(ForgetGraphRecord{headID, "soft_delete"})
				case "unpin", "durable_unpin", "detached_unpin":
					apply(ReviseGraphRecord{headID, map[string]any{"pinned": false}})
				case "session", "detached_session":
					sessionErase()
				case "detached_local":
					apply(ForgetGraphRecord{headID, "local_only"})
				case "local_only", "local_then_session":
					apply(ForgetGraphRecord{rec.ID, "local_only"})
					got := events()
					if len(got) != len(before) || slices.ContainsFunc(got, func(e SyncStoredEvent) bool { return e.Event != nil }) {
						t.Fatalf("local_only should only redact existing ledger entries: %+v", got)
					}
					for _, old := range before {
						if _, err := c.ApplyRemoteEvent(ctx, *old.Event, now); err != nil {
							t.Fatal(err)
						}
					}
					if slices.ContainsFunc(events(), func(e SyncStoredEvent) bool { return e.Event != nil }) {
						t.Fatal("local-only forget allowed relay replay to restore payload")
					}
					if mode == "local_only" {
						return
					}
					sessionErase()
				}
				if detached {
					if got := events(); len(got) != len(before) || slices.ContainsFunc(got, func(e SyncStoredEvent) bool { return e.Event != nil }) {
						t.Fatalf("detached forget didn't redact without signing: %v", got)
					}
					_, clean, err := EnableGraphSyncPublishing(ctx, authority, c, nil)
					if err != nil {
						t.Fatal(err)
					}
					defer clean()
					if mode == "detached_local" {
						if len(events()) != len(before) {
							t.Fatal("local-only forget queued remote events")
						}
						return
					}
				}
				revoked, deletions := map[string]bool{}, map[string]bool{}
				freshAliases := 0
				tombstones := 0
				for _, it := range events() {
					if it.Event == nil {
						continue
					}
					switch it.Kind {
					case cascadia.NIP78_APP_DATA_REGULAR:
						log, err := c.DecodeLog(ctx, *it.Event, now)
						if err != nil {
							t.Fatal(err)
						}
						if mode == "surviving_alias" && oldLogs[it.ID].Body == nil {
							if entity, ok := log.Body.(*SyncEntity); ok {
								if len(entity.Aliases) != 1 || entity.Aliases[0].Label != "next" {
									t.Fatalf("republication included forgotten alias: %+v", entity.Aliases)
								}
								freshAliases++
							}
						}
						if deny, ok := log.Body.(*SyncRevoke); ok {
							for _, id := range deny.ObjectIDs {
								revoked[id] = true
							}
						}
					case cascadia.NIPAE_AGENT_ENGRAM:
						h, err := c.DecodeHead(ctx, *it.Event, now)
						if err != nil {
							t.Fatal(err)
						}
						if h.Value != nil {
							continue
						}
						tombstones++
						if h.Address != oldHead.Address || !h.Order.laterThan(oldHead.Order) || h.Record != nil {
							t.Fatalf("invalid tombstone: %+v", h)
						}
					case nostr.KindDeletion:
						id, ok := c.syncDeletionTarget(*it.Event)
						if !ok || deletions[id] {
							t.Fatalf("invalid or duplicate deletion: %+v", it.Event)
						}
						deletions[id] = true
					default:
						t.Fatalf("unexpected publication kind %d", it.Kind)
					}
				}
				if mode == "durable_unpin" {
					if tombstones != 0 || len(revoked) != 0 || len(deletions) != 0 {
						t.Fatal("unpin revoked a record with independent durability")
					}
					return
				}
				if historical {
					if tombstones != 0 || revoked[oldHead.Record.LineageID] || revoked[oldHead.Record.VersionID] {
						t.Fatal("historical forget superseded the current head")
					}
				} else if tombstones != 1 || !revoked[oldHead.Record.LineageID] || !revoked[oldHead.Record.VersionID] {
					t.Fatalf("lost head not tombstoned and revoked: %d %v", tombstones, revoked)
				}
				wantDeletes := 0
				for id, log := range oldLogs {
					want := !historical || log.Operation.ObjectID != oldHead.Record.VersionID
					if m, ok := log.Body.(*SyncMention); ok && historical && m.VersionID == oldHead.Record.VersionID {
						want = false
					}
					if want {
						wantDeletes++
					}
					if deletions[id] != want || revoked[log.Operation.ObjectID] != want {
						t.Fatalf("log %s (%s) revoke=%t delete=%t want %t", id, log.Operation.Kind, revoked[log.Operation.ObjectID], deletions[id], want)
					}
				}
				if mode == "surviving_alias" {
					if freshAliases != 1 {
						t.Fatalf("surviving alias publications: %d", freshAliases)
					}
					peer := open(t)
					recv, _, _ := syncFixture(t, peer)
					for _, item := range append(before, events()...) {
						if item.Event != nil && item.Kind != nostr.KindDeletion {
							if _, err := recv.ApplyRemoteEvent(ctx, *item.Event, now); err != nil {
								t.Fatal(err)
							}
						}
					}
					if err := peer.syncTransaction(ctx, recv.Space, func(r *syncReplica) error {
						var labels []string
						for _, m := range r.graph.Mentions {
							if a := r.graph.Assignments[m.HeadAssignmentID]; a.EntityID != "" {
								labels = append(labels, m.Label)
							}
						}
						if !slices.Equal(labels, []string{"next"}) {
							t.Fatalf("replica aliases: %v", labels)
						}
						return nil
					}); err != nil {
						t.Fatal(err)
					}
				}
				if len(deletions) != wantDeletes {
					t.Fatalf("extra deletion requests: %v", deletions)
				}
				if mode == "unpin" || mode == "detached_unpin" {
					// Local content survives, but neither its old version UUID nor its
					// old address may be reused by the next publication lifetime.
					apply(ReviseGraphRecord{headID, map[string]any{"pinned": true}})
					fresh := 0
					for _, it := range events() {
						if it.Kind != cascadia.NIPAE_AGENT_ENGRAM || it.Event == nil {
							continue
						}
						h, err := c.DecodeHead(ctx, *it.Event, now)
						if err != nil {
							t.Fatal(err)
						}
						if h.Value == nil {
							continue
						}
						fresh++
						if h.Address == oldHead.Address || h.Record.VersionID == oldHead.Record.VersionID || h.Record.LineageID == oldHead.Record.LineageID {
							t.Fatalf("reused revoked identity: %+v", h)
						}
					}
					if fresh != 1 {
						t.Fatalf("repin produced %d heads", fresh)
					}
				}
			})
		}
	})
}
