package main

import (
	"context"
	"testing"
	"time"

	"metiq/internal/acp"
	"metiq/internal/gateway/methods"
)

func TestEditorACPBackendApprovalOwner(t *testing.T) {
	for _, outcome := range []string{"allow-once", "allow-always", "cancel"} {
		t.Run(outcome, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			reg := newExecApprovalsRegistry()
			waiting := make(chan string, 1)
			reg.onWaitRegistered = func(id string) { waiting <- id }
			result := make(chan bool, 1)
			go func() {
				result <- editorACPReviewer(reg)(ctx, acp.ApprovalRequest{ID: "one", Description: "fixture review"})
			}()
			var id string
			select {
			case id = <-waiting:
			case <-ctx.Done():
				t.Fatal("approval was not registered")
			}
			if outcome == "cancel" {
				cancel()
			} else if _, err := applyApprovalResolve(reg, methods.ApprovalResolveRequest{ID: id, Kind: "system", Decision: outcome}); err != nil {
				t.Fatal(err)
			}
			select {
			case allowed := <-result:
				if allowed != (outcome == "allow-once") {
					t.Fatalf("allowed=%v for %s", allowed, outcome)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("review did not terminate")
			}
			if outcome == "cancel" {
				approval, err := reg.GetApproval(id)
				if err != nil || approval.Decision != "deny" || approval.Status != "resolved" {
					t.Fatalf("cancel left unresolved approval: %+v %v", approval, err)
				}
			}
		})
	}
}
