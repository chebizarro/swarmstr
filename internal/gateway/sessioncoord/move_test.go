package sessioncoord

import (
	"context"
	"errors"
	"testing"

	"metiq/internal/store/state"
)

func TestMoveFencesPlacementAndPreservesConversation(t *testing.T) {
	ctx := context.Background()
	s, repo, store := newTestService(t)
	if _, err := repo.PutSession(ctx, "k", state.SessionDoc{SessionID: "k"}); err != nil {
		t.Fatal(err)
	}
	if err := store.Put("k", state.SessionEntry{SessionID: "physical", ProviderOverride: "previous"}); err != nil {
		t.Fatal(err)
	}
	alice := Actor{Subject: "alice"}
	p, err := s.Dispatch(ctx, DispatchRequest{Key: "k", Backend: "worker", ConnectionID: "one", Subject: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	req := MoveToGatewayRequest{Key: "k", Generation: p.Generation, EnvironmentID: p.EnvironmentID, OwnerEpoch: p.OwnerEpoch, ConnectionID: "two"}
	if _, _, err = s.MoveToGateway(ctx, req, alice); !errors.Is(err, ErrPlacementConflict) {
		t.Fatalf("foreign owner: %v", err)
	}
	req.ConnectionID = "one"
	req.OwnerEpoch++
	if _, _, err = s.MoveToGateway(ctx, req, alice); !errors.Is(err, ErrPlacementConflict) {
		t.Fatalf("stale epoch: %v", err)
	}
	req.OwnerEpoch = p.OwnerEpoch
	moved, id, err := s.MoveToGateway(ctx, req, alice)
	if err != nil || id != "physical" || moved.State != "local" || moved.OwnerSubject != "alice" || moved.Generation != p.Generation+1 {
		t.Fatalf("move=%+v %s %v", moved, id, err)
	}
	e, _ := store.Get("k")
	if e.ProviderOverride != "previous" || e.SessionID != "physical" {
		t.Fatalf("route=%+v", e)
	}
	if _, _, err = s.MoveToGateway(ctx, req, alice); !errors.Is(err, ErrPlacementConflict) {
		t.Fatalf("replay: %v", err)
	}
	if errs := s.ReclaimConnection(ctx, "one"); len(errs) > 0 {
		t.Fatal(errs)
	}
}
