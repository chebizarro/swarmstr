package main

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"

	"fiatjaf.com/nostr"
	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"metiq/internal/memory"
)

func revocationFixtureHistory(ctx context.Context, socket *websocket.Conn) error {
	for range 2 {
		for {
			f, err := syncTestFrame(ctx, socket, "")
			if err != nil {
				return err
			}
			if string(f[0]) == `"CLOSE"` {
				continue
			}
			if string(f[0]) != `"REQ"` {
				return fmt.Errorf("expected history REQ, got %s", f)
			}
			if err := wsjson.Write(ctx, socket, []any{"EOSE", f[1]}); err != nil {
				return err
			}
			break
		}
	}
	return nil
}

func TestMemorySyncRevocationFrames(t *testing.T) {
	for _, mode := range []string{"head", "historical"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			key, owner := nostr.Generate(), nostr.GetPublicKey(nostr.Generate())
			source, send, ledger, _ := syncTestStore(t, key, owner)
			_, detach, err := memory.EnableGraphSyncPublishing(ctx, memory.NewHybridIndex(nil, source), send, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer detach()
			binding := memory.PartitionBinding{OwnerPubKey: owner.Hex(), AgentID: "main"}
			part, err := binding.Key("agent")
			if err != nil {
				t.Fatal(err)
			}
			access := memory.NewMemoryAccess(memory.AccessBinding{PartitionBinding: binding, Operator: true, Admin: true})
			actor := memory.GraphActor{ID: "owner", AgentID: "main", PartitionKey: part, Now: time.Now().Add(-time.Hour), Admin: true, ManualOperator: true}
			apply := func(change memory.GraphChange) {
				t.Helper()
				actor.Now = actor.Now.Add(time.Second)
				if _, err := source.ApplyGraphMutation(ctx, memory.GraphMutation{Change: change}, actor); err != nil {
					t.Fatal(err)
				}
			}
			r := memory.MemoryRecord{ID: "original", Type: "fact", Scope: "agent", Text: "published history", OriginClass: memory.MemoryOriginOwner, SessionKind: memory.MemorySessionInteractive, Pinned: true}
			apply(memory.CreateGraphRecord{Record: r})
			r.ID, r.Text, r.Supersedes = "head", "published head", []string{"original"}
			apply(memory.CreateGraphRecord{Record: r})
			before, err := ledger.SyncEvents(ctx, send.Space)
			if err != nil || len(before) != 5 {
				t.Fatalf("initial event set = %d, %v", len(before), err)
			}
			originals := make([]nostr.Event, 0, len(before))
			oldIDs := map[nostr.ID]bool{}
			for _, item := range before {
				originals = append(originals, *item.Event)
				oldIDs[item.Event.ID] = true
			}
			slices.SortFunc(originals, func(a, b nostr.Event) int { return int(a.CreatedAt - b.CreatedAt) })
			target := "head"
			wantDeletes := 3
			if mode == "historical" {
				target, wantDeletes = "original", 2
			}
			apply(memory.ForgetGraphRecord{RecordID: target})
			after, err := ledger.SyncEvents(ctx, send.Space)
			if err != nil {
				t.Fatal(err)
			}
			want := map[nostr.ID]bool{}
			for _, item := range after {
				if item.Event != nil {
					want[item.Event.ID] = true
				}
			}
			wantFrames := make(chan []nostr.Event, 1)
			url, result := syncTestRelay(t, ctx, "[42,70]", send.Space.Agent, func(socket *websocket.Conn) error {
				live, err := syncTestLive(ctx, socket, send)
				if err != nil {
					return err
				}
				if err := revocationFixtureHistory(ctx, socket); err != nil {
					return err
				}
				var frames []nostr.Event
				seen := map[nostr.ID]bool{}
				for len(seen) < len(want) {
					f, err := syncTestFrame(ctx, socket, "")
					if err != nil {
						return err
					}
					if string(f[0]) == `"CLOSE"` {
						continue
					}
					if string(f[0]) != `"EVENT"` {
						return fmt.Errorf("unexpected publication frame %s", f)
					}
					var e nostr.Event
					if err := json.Unmarshal(f[1], &e); err != nil {
						return err
					}
					if !want[e.ID] || seen[e.ID] || !e.CheckID() || !e.VerifySignature() {
						return fmt.Errorf("unexpected signed event %s", e.ID.Hex())
					}
					seen[e.ID] = true
					frames = append(frames, e)
					if err := wsjson.Write(ctx, socket, []any{"OK", e.ID, true, "accepted by fixture"}); err != nil {
						return err
					}
				}
				wantFrames <- frames
				return wsjson.Write(ctx, socket, []any{"CLOSED", live, "blocked: fixture complete"})
			})
			sender, err := startMemorySync(ctx, send, ledger, []string{url}, "")
			if err != nil {
				t.Fatal(err)
			}
			defer sender.close()
			if err := syncWait(t, ctx, result); err != nil {
				t.Fatal(err)
			}
			syncWait(t, ctx, sender.relays[url].done)
			frames := syncWait(t, ctx, wantFrames)
			outcomes, err := ledger.SyncOutcomes(ctx, send.Space)
			if err != nil {
				t.Fatal(err)
			}
			var controls []nostr.Event
			deletes := 0
			for _, e := range frames {
				if e.Kind == nostr.KindDeletion {
					deletes++
					if !slices.ContainsFunc(outcomes, func(o memory.SyncRelayOutcome) bool {
						return o.EventID == e.ID.Hex() && o.RelayURL == url && o.Accepted && o.Reason == "accepted by fixture"
					}) {
						t.Fatalf("deletion request lacks its relay OK outcome: %s", e.ID.Hex())
					}
				} else if !oldIDs[e.ID] {
					controls = append(controls, e)
				}
			}
			wantControls := 1
			if mode == "head" {
				wantControls++
			}
			if deletes != wantDeletes || len(controls) != wantControls {
				t.Fatalf("wire: %d deletes and %d controls", deletes, len(controls))
			}
			for _, order := range []string{"replay-after-revoke", "revoke-before-first-arrival"} {
				t.Run(order, func(t *testing.T) {
					peer, recv, replica, bind := syncTestStore(t, key, owner)
					bind()
					var run []nostr.Event
					if order == "replay-after-revoke" {
						run = append(run, originals...)
					}
					run = append(run, controls...)
					run = append(run, originals...)
					peerURL, result := syncTestRelay(t, ctx, "[42,70]", recv.Space.Agent, func(socket *websocket.Conn) error {
						live, err := syncTestLive(ctx, socket, recv)
						if err != nil {
							return err
						}
						if err := revocationFixtureHistory(ctx, socket); err != nil {
							return err
						}
						for _, e := range run {
							if err := wsjson.Write(ctx, socket, []any{"EVENT", live, e}); err != nil {
								return err
							}
						}
						return wsjson.Write(ctx, socket, []any{"CLOSED", live, "blocked: fixture complete"})
					})
					w, err := startMemorySync(ctx, recv, replica, []string{peerURL}, "")
					if err != nil {
						t.Fatal(err)
					}
					defer w.close()
					if err := syncWait(t, ctx, result); err != nil {
						t.Fatal(err)
					}
					syncWait(t, ctx, w.relays[peerURL].done)
					held, err := replica.SyncEvents(ctx, recv.Space)
					if err != nil || len(held) != len(originals)+len(controls) {
						t.Fatalf("profile did not process all distinct frames: %d, %v", len(held), err)
					}
					page, err := peer.ListRecords(ctx, memory.GraphRecordFilter{}, access)
					if err != nil {
						t.Fatal(err)
					}
					if mode == "head" && len(page.Records) != 0 {
						t.Fatalf("forgotten lineage fell back to a sibling: %v", page.Records)
					}
					if mode == "historical" && (len(page.Records) != 1 || page.Records[0].Text != "published head") {
						t.Fatalf("historical forget changed head: %v", page.Records)
					}
					replicaState, err := replica.SyncReplicaStatus(ctx, recv.Space)
					if err != nil || replicaState.Pending != 0 {
						t.Fatalf("revoked work remained staged: %+v, %v", replicaState, err)
					}
				})
			}
		})
	}
}
