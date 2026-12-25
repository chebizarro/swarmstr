package main

import (
	"context"
	"errors"
	"strings"

	subagentstore "metiq/internal/agent/subagent"
	"metiq/internal/gateway/methods"
	"metiq/internal/gateway/protocol"
	"metiq/internal/gateway/sessioncoord"
	gatewayws "metiq/internal/gateway/ws"
	nostruntime "metiq/internal/nostr/runtime"
	"metiq/internal/store/state"
)

// Expose only the run summary, not tool output, internal errors or delivery records.
type gatewaySubagent struct {
	RunID           string `json:"run_id"`
	SessionID       string `json:"session_id"`
	ParentSessionID string `json:"parent_session_id"`
	Depth           int    `json:"depth"`
	Status          string `json:"status"`
	Generation      int    `json:"generation"`
	Message         string `json:"message"`
	StartedAt       int64  `json:"started_at"`
	UpdatedAt       int64  `json:"updated_at"`
}

func summarizeSubagent(r SubagentRecord) gatewaySubagent {
	message := strings.Join(strings.Fields(r.Message), " ")
	for at := range message {
		if at > 512 {
			message = message[:at] + "…"
			break
		}
	}
	return gatewaySubagent{r.RunID, r.SessionID, r.ParentSessionID, r.Depth, r.Status, r.Generation, message, r.StartedAt, r.UpdatedAt}
}

func (h controlRPCHandler) handleSubagentsRPC(ctx context.Context, in nostruntime.ControlRPCInbound, method string) (nostruntime.ControlRPCResult, bool, error) {
	var result nostruntime.ControlRPCResult
	var target methods.SubagentsStopRequest
	var action, text string
	switch method {
	case methods.MethodSubagentsList:
		req, err := methods.DecodeSubagentsListParams(in.Params)
		if err != nil {
			return result, true, err
		}
		target.SubagentsListRequest = req
	case methods.MethodSubagentsSteer:
		req, err := methods.DecodeSubagentsSteerParams(in.Params)
		if err != nil {
			return result, true, err
		}
		target, action, text = req.SubagentsStopRequest, "steer", req.Text
		if req.Priority == "normal" {
			action = "send_input"
		}
	case methods.MethodSubagentsStop:
		req, err := methods.DecodeSubagentsStopParams(in.Params)
		if err != nil {
			return result, true, err
		}
		target, action = req, "cancel"
	default:
		return result, false, nil
	}
	principal, _ := gatewayws.PrincipalFromContext(ctx)
	connection, _ := gatewayws.ConnectionIDFromContext(ctx)
	if connection == "" || !principal.Authenticated || principal.Role != "operator" {
		return result, true, errors.New("forbidden: subagent controls require an authenticated operator WebSocket")
	}
	sharing, sessions, docs := h.deps.sessionCoordinator, h.deps.sessionStore, h.deps.docsRepo
	if sharing == nil || sessions == nil || docs == nil || h.deps.services == nil || h.deps.services.session.subagents == nil {
		return result, true, errors.New("subagent session service unavailable")
	}
	registry := h.deps.services.session.subagents
	key := target.ParentSessionID
	actor := sessionCollabActor(ctx)
	access := sharing.WithSessionReadAccess
	if action != "" {
		access = sharing.WithSessionWriteAccess
	}
	err := access(ctx, key, actor, func() error {
		if err := authorizeSessionSnapshot(ctx, docs, key, actor, action != ""); err != nil {
			return err
		}
		entry, ok := sessions.Get(key)
		if !ok || entry.SessionID == "" {
			return state.ErrNotFound
		}
		doc, err := docs.GetSession(ctx, key)
		if err != nil {
			return err
		}
		if boolMeta(doc.Meta, "deleted") {
			return state.ErrNotFound
		}
		current, err := sessions.WithSessionID(key, entry.SessionID, func(_ state.SessionEntry) error {
			owner := subagentOwner{key: key, incarnation: entry.SessionID}
			if action == "" {
				records := registry.listOwned(owner)
				rows := make([]gatewaySubagent, 0, len(records))
				for _, record := range records {
					rows = append(rows, summarizeSubagent(record))
				}
				result.Result = map[string]any{"records": rows}
				return nil
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			result.Result, err = registry.operate(ctx, owner, action, target.RunID, target.Generation, text)
			return err
		})
		if err == nil && !current {
			return state.ErrNotFound
		}
		return err
	})
	return result, true, err
}

// Reuse the same parent ACL on the existing lifecycle push so a task subscriber
// cannot recover a private record by skipping subagents.list.
func allowSubagentLifecycle(principal gatewayws.ControlPrincipal, sharing *sessioncoord.Service, docs *state.DocsRepository, sessions *state.SessionStore, payload gatewayws.TaskLifecyclePayload) bool {
	if sharing == nil || docs == nil || sessions == nil || !principal.Authenticated || principal.Role != "operator" ||
		(principal.ScopesEnforced && !protocol.OperatorScopeAllows(protocol.MethodScopeOperatorRead, principal.Scopes)) {
		return false
	}
	var parent, incarnation string
	switch row := payload.Task.(type) {
	case SubagentRecord:
		parent, incarnation = row.ParentSessionID, row.ParentConversationID
	case subagentstore.SubagentRunRecord:
		parent, incarnation = row.RequesterSessionKey, row.ParentConversationID
	}
	if parent == "" || incarnation == "" {
		return false
	}
	ctx := context.Background()
	actor := gatewayPrincipalCollabActor(principal)
	return sharing.WithSessionReadAccess(ctx, parent, actor, func() error {
		if err := authorizeSessionSnapshot(ctx, docs, parent, actor, false); err != nil {
			return err
		}
		doc, err := docs.GetSession(ctx, parent)
		if err != nil {
			return err
		}
		if boolMeta(doc.Meta, "deleted") {
			return state.ErrNotFound
		}
		current, err := sessions.WithSessionID(parent, incarnation, func(state.SessionEntry) error { return nil })
		if !current {
			return state.ErrNotFound
		}
		return err
	}) == nil
}
