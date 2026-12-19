package sessioncoord

import (
	"context"
	"fmt"

	"metiq/internal/store/state"
)

type MoveToGatewayRequest struct {
	Key, AgentID, EnvironmentID, ConnectionID string
	Generation, OwnerEpoch                    uint64
}

// MoveToGateway restores the prior daemon route without rekeying the session.
// Native dispatches use the configured backend as environment identity and
// the monotonically allocated generation as the placement owner epoch.
func (s *Service) MoveToGateway(ctx context.Context, req MoveToGatewayRequest, actor Actor) (state.SessionPlacementDoc, string, error) {
	if s == nil || s.repo == nil || s.store == nil {
		return state.SessionPlacementDoc{}, "", fmt.Errorf("session placement service unavailable")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	doc, err := s.repo.GetSession(ctx, req.Key)
	if err != nil {
		return state.SessionPlacementDoc{}, "", err
	}
	deleted, _ := doc.Meta["deleted"].(bool)
	if deleted {
		return state.SessionPlacementDoc{}, "", state.ErrNotFound
	}
	share, err := s.sharingDocLocked(ctx, req.Key)
	if err != nil {
		return state.SessionPlacementDoc{}, "", err
	}
	if !canMutateSession(s.resolveRoleLocked(ctx, req.Key, share, actor), normalizeVisibility(share.Visibility)) {
		return state.SessionPlacementDoc{}, "", ErrForbidden
	}
	p, err := s.repo.GetSessionPlacement(ctx, req.Key)
	if err != nil {
		return state.SessionPlacementDoc{}, "", err
	}
	if p.State != "active" || p.Generation != req.Generation || p.OwnerEpoch != req.OwnerEpoch ||
		p.EnvironmentID != req.EnvironmentID || p.OwnerConnectionID == "" ||
		(p.OwnerConnectionID != req.ConnectionID && !actor.Admin) {
		return state.SessionPlacementDoc{}, "", ErrPlacementConflict
	}
	if req.AgentID != "" && req.AgentID != p.AgentID {
		return state.SessionPlacementDoc{}, "", state.ErrNotFound
	}
	e, ok := s.store.Get(req.Key)
	if !ok || p.ConversationID == "" || e.SessionID != p.ConversationID || e.Archived || e.ProviderOverride != p.Backend || e.AgentID != p.AgentID {
		return state.SessionPlacementDoc{}, "", ErrPlacementConflict
	}
	if err := ctx.Err(); err != nil {
		return state.SessionPlacementDoc{}, "", err
	}
	next, err := s.reclaimLocked(ctx, ReclaimRequest{Key: req.Key, ConnectionID: req.ConnectionID, Reason: "move to gateway", Force: actor.Admin, moveToGateway: true})
	return next, e.SessionID, err
}
