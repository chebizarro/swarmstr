package memory

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestGraphCommitObjectWitnesses(t *testing.T) {
	for name, newStore := range map[string]graphContractConstructor{
		"sqlite": func(t *testing.T) graphContractFixture { s, _ := sqliteGraphFixture(t); return s },
		"json":   jsonGraphContractFixture,
	} {
		t.Run(name, func(t *testing.T) {
			s := newStore(t)
			ctx := t.Context()
			owner := strings.Repeat("d", 64)
			binding := PartitionBinding{OwnerPubKey: owner, AgentID: "main"}
			partition, err := binding.Key(MemoryRecordScopeAgent)
			if err != nil {
				t.Fatal(err)
			}
			actor := GraphActor{ID: "operator", PartitionKey: partition, AgentID: "main", Admin: true, Now: graphFixtureTime}
			provenance := GraphProvenance{ActorID: actor.ID, SourceClass: GraphSourceOperator}
			apply := func(ch GraphChange) {
				t.Helper()
				if _, err := s.ApplyGraphMutation(ctx, GraphMutation{Change: ch}, actor); err != nil {
					t.Fatal(err)
				}
			}
			create := func(id, session string) MemoryRecord {
				t.Helper()
				actor.SessionID = session
				apply(CreateGraphRecord{Record: MemoryRecord{ID: id, Text: "Example"}})
				r, found, err := s.read(ctx, id)
				if err != nil || !found {
					t.Fatalf("record %s: %t %v", id, found, err)
				}
				return r
			}
			a, b := create("public-demo", ""), create("private-demo", "private")
			access := NewMemoryAccess(AccessBinding{PartitionBinding: binding, Operator: true, SessionAllows: func(_ context.Context, id string) bool { return id != "private" }})
			admin := NewMemoryAccess(AccessBinding{PartitionBinding: binding, Operator: true, Admin: true})
			store := forgetContractStore(t, s)
			fingerprint := func() GraphChangeFingerprint {
				t.Helper()
				view, err := ReadGraphChangeView(ctx, store)
				if err != nil {
					t.Fatal(err)
				}
				d, err := view.Fingerprint(ctx, []MemoryAccess{access})
				if err != nil {
					t.Fatal(err)
				}
				return d
			}
			digest := func() [32]byte { return fingerprint().DigestAt(time.Now()) }
			lastDigest := digest()
			var seen []GraphCommit
			defer ObserveGraphCommits(store, func() func(GraphCommit) {
				return func(c GraphCommit) {
					var writer *graphWriterLock
					switch a := graphAuthority(store).(type) {
					case *SQLiteBackend:
						writer = &a.mu
					case *JSONGraph:
						writer = &a.writer
					}
					if writer == nil || !writer.TryLock() {
						t.Fatal("commit receipt published under the writer lock")
					}
					writer.Unlock()
					seen = append(seen, c)
				}
			})()
			check := func(reader bool) {
				t.Helper()
				if len(seen) != 1 || seen[0].Allows(ctx, access, nil) != reader || !seen[0].Allows(ctx, admin, nil) {
					t.Fatalf("commit witnesses did not match reader=%t: %d signals", reader, len(seen))
				}
				seen = nil
				next := digest()
				if (next != lastDigest) != reader {
					t.Fatalf("overflow digest did not match reader=%t", reader)
				}
				lastDigest = next
			}
			link := MemoryLink{LinkID: "fixture-edge", Kind: LinkRelatedTo, PartitionKey: partition, SrcLineageID: a.LineageID, DstLineageID: b.LineageID, Producer: actor.ID, AssertionKey: "fixture"}
			rev := MemoryLinkRevision{RevisionID: "fixture-rev", LinkID: link.LinkID, State: LinkActive, Confidence: 1, CreatedAt: graphFixtureTime, Provenance: provenance}
			apply(PutGraphLink{Link: link, Revision: rev})
			check(false)
			apply(PutGraphLink{Link: link, Revision: rev}) // exact replay
			if len(seen) != 0 {
				t.Fatal("replay emitted a commit")
			}
			apply(RemoveGraphLink{LinkID: link.LinkID, ExpectedRevisionID: rev.RevisionID, RevisionID: "removed-fixture-rev", CreatedAt: graphFixtureTime})
			check(false)
			entity := MemoryEntity{ID: "fixture-entity", PartitionKey: partition, Kind: EntityTool, CreatedAt: graphFixtureTime, Provenance: provenance}
			mention := func(id string, r MemoryRecord) MemoryMention {
				return MemoryMention{ID: id, RecordID: r.ID, Kind: entity.Kind, Label: "Example", ByteEnd: len("Example"), Confidence: 1, Provenance: provenance}
			}
			assignment := func(m MemoryMention) MentionAssignment {
				return MentionAssignment{RevisionID: m.ID + "-rev", MentionID: m.ID, EntityID: entity.ID, CreatedAt: graphFixtureTime, Provenance: provenance}
			}
			hidden := mention("fixture-hidden-mention", b)
			apply(PutGraphMentions{Entity: &entity, Mentions: []MemoryMention{hidden}, Assignments: []MentionAssignment{assignment(hidden)}})
			check(false)
			visible := mention("fixture-visible-mention", a)
			apply(PutGraphMentions{Mentions: []MemoryMention{visible}, Assignments: []MentionAssignment{assignment(visible)}})
			check(true)
			// A visible mention is not a witness when its assignment
			// depends on evidence the subscriber cannot read.
			extra := create("extra-public", "")
			lastDigest = digest()
			seen = nil
			m := mention("fixture-mixed-evidence-mention", extra)
			a2 := assignment(m)
			a2.Provenance.Evidence = []GraphEvidence{{RecordID: b.ID, Role: EvidenceSupport}}
			apply(PutGraphMentions{Mentions: []MemoryMention{m}, Assignments: []MentionAssignment{a2}})
			check(false)

			// Compare a consumed snapshot with its baseline after a visible
			// link expires. Hidden writes cannot turn expiry into a push.
			expires := time.Now().Add(time.Hour)
			link.LinkID, link.DstLineageID = "fixture-expiring", extra.LineageID
			link.AssertionKey = "expiring"
			rev.LinkID, rev.RevisionID, rev.ValidUntil = link.LinkID, "fixture-expiring-rev", &expires
			apply(PutGraphLink{Link: link, Revision: rev})
			baseline := fingerprint()
			create("private-after-baseline", "private")
			updated := fingerprint()
			after := expires.Add(time.Second)
			if baseline.DigestAt(expires.Add(-time.Second)) == baseline.DigestAt(after) || baseline.DigestAt(after) != updated.DigestAt(after) {
				t.Fatal("clock-only link expiry or hidden write changed the overflow comparison")
			}
		})
	}
}
