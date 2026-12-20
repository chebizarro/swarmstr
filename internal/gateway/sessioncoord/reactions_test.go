package sessioncoord

import (
	"context"
	"errors"
	"testing"
	"time"

	"metiq/internal/store/state"
)

func TestReactionsFenceConversationAndPersist(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	svc, repo, store := newTestService(t)
	if _, err := repo.PutSession(ctx, "s", state.SessionDoc{SessionID: "s"}); err != nil {
		t.Fatal(err)
	}
	if err := store.Put("s", state.SessionEntry{SessionID: "first"}); err != nil {
		t.Fatal(err)
	}
	tx := state.NewTranscriptRepository(newMemoryStateStore(), "author")
	if _, err := tx.PutEntry(ctx, state.TranscriptEntryDoc{SessionID: "first", EntryID: "m", Role: "assistant", Text: "hello"}); err != nil {
		t.Fatal(err)
	}
	alice, bob := Actor{Subject: "alice"}, Actor{Subject: "bob"}
	if _, err := svc.AssignOwner(ctx, "s", "human", "alice", Actor{Admin: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.SetVisibility(ctx, "s", VisibilityDraft, alice); err != nil {
		t.Fatal(err)
	}
	events := make(chan ReactionEvent, 4)
	svc.SetBroadcaster(func(name string, v any) {
		if name == EventSessionReaction {
			events <- v.(ReactionEvent)
		}
	})
	req := ReactionRequest{Key: "s", MessageID: "m", Emoji: "👍"}
	if _, err := svc.Reactions(ctx, tx, req, bob); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("draft write: %v", err)
	}
	if _, err := svc.Reactions(ctx, tx, req, alice); err != nil {
		t.Fatal(err)
	}
	select {
	case event := <-events:
		if event.Action != "added" || event.Reactions[0].Count != 1 || svc.AllowEventDelivery(bob, EventSessionReaction, event) {
			t.Fatalf("event: %+v", event)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	// Reconstruct the owner and verify the durable projection and idempotence.
	svc = New(repo, store)
	for i := 0; i < 2; i++ {
		result, err := svc.Reactions(ctx, tx, req, alice)
		if err != nil {
			t.Fatal(err)
		}
		rows := result.(map[string]any)["reactions"].([]ReactionSummary)
		if len(rows) != 1 || rows[0].Count != 1 || rows[0].Identities[0].ID != "alice" {
			t.Fatalf("rows: %+v", rows)
		}
	}
	if err := store.Put("s", state.SessionEntry{SessionID: "second"}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Reactions(ctx, tx, req, alice); err == nil {
		t.Fatal("old message remains writable after rollover")
	}
	out, err := svc.Reactions(ctx, tx, ReactionRequest{Key: "s"}, alice)
	if err != nil || len(out.(map[string]any)["reactions"].(map[string][]ReactionSummary)) != 0 {
		t.Fatalf("rolled projection: %v, %v", out, err)
	}
}
