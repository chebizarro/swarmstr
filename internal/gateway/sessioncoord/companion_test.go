package sessioncoord

import (
	"context"
	"testing"
	"time"

	"metiq/internal/store/state"
)

func TestCompanionOwnershipResetAndConversationFence(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	s, repo, store := newTestService(t)
	if _, err := repo.PutSession(ctx, "target", state.SessionDoc{SessionID: "target"}); err != nil {
		t.Fatal(err)
	}
	if err := store.Put("target", state.SessionEntry{SessionID: "one"}); err != nil {
		t.Fatal(err)
	}
	alice, bob := Actor{Subject: "alice"}, Actor{Subject: "bob"}
	auth := func() error { return nil }
	req := CompanionRequest{Key: "target", Profile: "alice", AskID: "ask", Question: "question", Authority: auth}
	other := CompanionRequest{Key: "target", Profile: "bob", CancelAskID: "ask", Authority: auth}
	entered, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		_, err := s.CompanionAsk(ctx, req, alice, func(pctx context.Context, _, _, _, _ string, _ []CompanionExchange) (string, error) {
			close(entered)
			select {
			case <-release:
				return "answer", nil
			case <-pctx.Done():
				return "", pctx.Err()
			}
		})
		done <- err
	}()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if err := s.CompanionReset(ctx, other, bob); err == nil {
		t.Fatal("another profile canceled the ask")
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if rows, err := s.CompanionState(ctx, other, bob); err != nil || len(rows) != 0 {
		t.Fatalf("another profile read an exchange: %v %v", rows, err)
	}
	if rows, err := s.CompanionState(ctx, req, alice); err != nil || len(rows) != 1 || rows[0].Answer != "answer" {
		t.Fatalf("owner state: %v %v", rows, err)
	}
	if err := s.CompanionReset(ctx, req, alice); err != nil {
		t.Fatal(err)
	}
	if rows, err := s.CompanionState(ctx, req, alice); err != nil || len(rows) != 0 {
		t.Fatalf("reset: %v %v", rows, err)
	}
	if _, err := s.CompanionAsk(ctx, req, alice, func(context.Context, string, string, string, string, []CompanionExchange) (string, error) {
		return "stale", store.Put("target", state.SessionEntry{SessionID: "two"})
	}); err == nil {
		t.Fatal("published an answer after rollover")
	}
}
