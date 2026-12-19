package main

import (
	"context"
	"encoding/json"
	"errors"
	"log"

	"metiq/internal/gateway/methods"
	"metiq/internal/gateway/protocol"
	"metiq/internal/gateway/sessioncoord"
	nostruntime "metiq/internal/nostr/runtime"
	"metiq/internal/store/state"
)

type sessionPatchOutcome struct {
	Key     string               `json:"key"`
	AgentID string               `json:"agentId,omitempty"`
	OK      bool                 `json:"ok"`
	Error   *protocol.ErrorShape `json:"error,omitempty"`
}

func (h controlRPCHandler) patchManySessions(ctx context.Context, in nostruntime.ControlRPCInbound) (nostruntime.ControlRPCResult, error) {
	req, err := methods.DecodeSessionsPatchMany(in.Params)
	if err != nil {
		return nostruntime.ControlRPCResult{}, err
	}
	actor := sessionCollabActor(ctx)
	patches := make([]state.SessionPatch, 0, len(req.Targets))
	for _, target := range req.Targets {
		patches = append(patches, state.SessionPatch{Key: target.Key, Apply: func(doc *state.SessionDoc, sharing state.SessionSharingDoc, placement state.SessionPlacementDoc) error {
			incognito, _ := doc.Meta["incognito"].(bool)
			if incognito && !actor.Admin {
				return sessioncoord.ErrForbidden
			}
			if err := sessioncoord.AuthorizeSessionPatch(sharing, placement, actor); err != nil {
				return err
			}
			if deleted, _ := doc.Meta["deleted"].(bool); deleted {
				return state.ErrNotFound
			}
			sessionID := placement.ConversationID
			if sessionID == "" {
				sessionID = doc.SessionID
			}
			agentID := placement.AgentID
			if agentID == "" {
				agentID, _ = doc.Meta["agent_id"].(string)
			}
			if target.ExpectedSessionID != "" && target.ExpectedSessionID != sessionID || target.AgentID != "" && target.AgentID != agentID {
				return state.ErrSessionRevisionConflict
			}
			if len(target.ExpectedLifecycleRevision) != 0 {
				var expected string
				// The decoder has already checked the string-or-null wire type.
				_ = json.Unmarshal(target.ExpectedLifecycleRevision, &expected)
				if doc.Revision != expected {
					return state.ErrSessionRevisionConflict
				}
			}
			doc.Meta = mergeSessionMeta(doc.Meta, req.Patch)
			return nil
		}})
	}
	failures, err := h.deps.docsRepo.PatchSessions(ctx, patches)
	if err != nil {
		return nostruntime.ControlRPCResult{}, err
	}
	outcomes := make([]sessionPatchOutcome, len(req.Targets))
	for i, target := range req.Targets {
		outcome := sessionPatchOutcome{Key: target.Key, AgentID: target.AgentID, OK: failures[i] == nil}
		if err := failures[i]; err != nil {
			code, reason, message := protocol.ErrorCodeInvalidRequest, "batch-aborted", "Batch aborted; no sessions changed"
			switch {
			case errors.Is(err, state.ErrSessionRevisionConflict):
				reason, message = "session-changed", "Session changed before patch; refresh and retry"
			case errors.Is(err, sessioncoord.ErrForbidden):
				reason, message = "forbidden", "Session write access denied"
			case errors.Is(err, state.ErrNotFound):
				reason, message = "not-found", "Session not found"
			case errors.Is(err, state.ErrSessionBatchAborted):
			default:
				log.Printf("sessions.patchMany fence read failed key=%s: %v", target.Key, err)
				code, reason, message = protocol.ErrorCodeUnavailable, "fence-unavailable", "Could not verify session write fences"
			}
			outcome.Error = protocol.NewError(code, message, map[string]any{"reason": reason})
		}
		outcomes[i] = outcome
	}
	return nostruntime.ControlRPCResult{Result: map[string]any{"outcomes": outcomes}}, nil
}
