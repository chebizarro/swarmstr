package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"metiq/internal/agent/toolbuiltin"
	"metiq/internal/gateway/methods"
	"metiq/internal/gateway/protocol"
	nostruntime "metiq/internal/nostr/runtime"
	"metiq/internal/store/state"
)

type activePendingInputError struct{ inputID string }

func (e *activePendingInputError) Error() string {
	return "invalid request: only retired pending inputs can be dismissed"
}

func (h controlRPCHandler) handleTargetedSteering(ctx context.Context, in nostruntime.ControlRPCInbound, method string, cfg state.ConfigDoc) (nostruntime.ControlRPCResult, error) {
	req, err := methods.DecodeSteeringParams(method, in.Params)
	if err != nil {
		return nostruntime.ControlRPCResult{}, err
	}
	p, err := authenticatedGatewayOperator(ctx)
	if err != nil {
		return nostruntime.ControlRPCResult{}, err
	}
	if p.PubKey == "" || p.Subject == "" {
		return nostruntime.ControlRPCResult{}, fmt.Errorf("forbidden: a signed-in operator profile is required")
	}
	if method != methods.MethodChatSteerNow {
		if h.deps.userProfiles == nil {
			return nostruntime.ControlRPCResult{}, fmt.Errorf("forbidden: a signed-in operator profile is required")
		}
		if _, err := h.deps.userProfiles.Get(p.PubKey); err != nil {
			return nostruntime.ControlRPCResult{}, fmt.Errorf("forbidden: a signed-in operator profile is required")
		}
	}
	if (method == methods.MethodSessionsSteerTarget || method == methods.MethodSessionsSteerActive) && !activeSteeringEnabled(cfg) {
		return nostruntime.ControlRPCResult{}, fmt.Errorf("forbidden: active steering is not enabled")
	}
	s := targetedSteering{runs: h.deps.chatCancels, sessions: h.deps.sessionStore, sharing: h.deps.sessionCoordinator, docs: h.deps.docsRepo, config: h.deps.configState}
	if s.runs == nil || s.docs == nil || s.sessions == nil || s.sharing == nil {
		return nostruntime.ControlRPCResult{}, fmt.Errorf("active steering service unavailable")
	}
	key := req.SessionKey
	emptyOwn := map[string]any{"pendingInputs": map[string]any{"items": []any{}, "total": 0, "queuedCount": 0}}
	if req.InputID != nil {
		emptyOwn = map[string]any{"text": nil}
	}
	entry, ok := s.sessions.Get(key)
	if !ok || entry.SessionID == "" {
		if method == methods.MethodChatPendingInputsOwn {
			return nostruntime.ControlRPCResult{Result: emptyOwn}, nil
		}
		return nostruntime.ControlRPCResult{}, fmt.Errorf("unknown session")
	}
	id := entry.SessionID
	if req.SessionID != nil && *req.SessionID != id {
		return nostruntime.ControlRPCResult{}, fmt.Errorf("invalid request: the conversation changed; reload before steering")
	}
	var result map[string]any
	action := func() error {
		doc, err := s.docs.GetSession(ctx, key)
		if method == methods.MethodChatPendingInputsOwn && (errors.Is(err, state.ErrNotFound) || toolbuiltin.IsPrivateSessionSearchKey(key) || boolMeta(doc.Meta, "incognito")) {
			result = emptyOwn
			return nil
		}
		if err != nil || boolMeta(doc.Meta, "deleted") {
			return fmt.Errorf("invalid request: unknown session")
		}
		current, err := s.sessions.WithSessionID(key, id, func(entry state.SessionEntry) error {
			if req.AgentID != nil && *req.AgentID != defaultAgentID(entry.AgentID) {
				return fmt.Errorf("invalid request: agentId does not own the conversation")
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			s.runs.mu.Lock()
			defer s.runs.mu.Unlock()
			run := s.currentRunLocked(key, id, "")
			if run != nil && defaultAgentID(run.AgentID) != defaultAgentID(entry.AgentID) {
				run = nil
			}
			if (method == methods.MethodSessionsSteerActive || method == methods.MethodSessionsSteerTarget) && !activeSteeringEnabled(s.config.Get()) {
				return fmt.Errorf("forbidden: active steering is not enabled")
			}
			if method == methods.MethodSessionsSteerTarget {
				result = map[string]any{"target": nil}
				if run != nil {
					result["target"] = map[string]any{"sessionId": id, "runId": run.RunID}
				}
				return nil
			}
			items, err := s.load(ctx, key, id)
			if err != nil {
				return err
			}
			switch method {
			case methods.MethodSessionsSteerActive:
				result = map[string]any{"inputId": *req.IdempotencyKey, "runId": *req.RunID, "status": "rejected", "receiptPersisted": false}
				if len(*req.IdempotencyKey) > methods.MaxChatInputRunID || len(*req.Message) > 16384 || strings.TrimSpace(*req.Message) == "" {
					return fmt.Errorf("invalid steering input size or content")
				}
				fingerprint := historyDigest([]string{p.PubKey, *req.RunID, *req.Message})
				for _, item := range items {
					if item.ID != *req.IdempotencyKey {
						continue
					}
					if item.Profile != p.PubKey || item.Fingerprint != fingerprint {
						return fmt.Errorf("invalid request: idempotency key already used")
					}
					result["receiptPersisted"] = true
					if item.State == "retired" || item.State == "dismissed" || s.retiredLocked(key, id, item) {
						result["reason"] = "target_ended"
					} else {
						result["status"] = "accepted"
					}
					return nil
				}
				if run == nil || run.RunID != *req.RunID {
					result["reason"] = "stale_run"
					return nil
				}
				now := time.Now()
				items = s.reserve(items, key, id, now)
				if len(items) >= 64 {
					result["reason"] = "mailbox_full"
					return nil
				}
				accepted := now.UnixMilli()
				if len(items) > 0 {
					accepted = max(accepted, items[len(items)-1].AcceptedAt+1)
				}
				items = append(items, targetedSteeringInput{ID: *req.IdempotencyKey, RunID: run.RunID, Incarnation: run.incarnation, Profile: p.PubKey, Subject: p.Subject, Text: *req.Message, Fingerprint: fingerprint, AcceptedAt: accepted, State: "queued"})
				if err := s.save(ctx, key, id, items); err != nil {
					return err
				}
				run.hasPending = true
				result["status"], result["receiptPersisted"] = "accepted", true
			case methods.MethodChatSteerNow:
				result = map[string]any{"status": "settled"}
				if req.RetryQueued == nil {
					result["tools"] = []string{}
				}
				for _, input := range items {
					if input.ID != *req.RunID || input.Profile != p.PubKey || input.State != "queued" || s.retiredLocked(key, id, input) {
						continue
					}
					if req.RetryQueued != nil {
						// A native, durably admitted input is already queued on the exact
						// run; retry acknowledges that admission without enqueueing a copy.
						if run != nil && run.RunID == input.RunID {
							result["status"] = "accepted"
						} else {
							result["status"], result["reason"] = "queued", "unavailable"
						}
					} else if run != nil && run.RunID == input.RunID {
						result["status"], result["tools"] = run.control.SteerNow()
					} else {
						result["status"] = "unavailable"
					}
					break
				}
			case methods.MethodChatPendingInputsOwn, methods.MethodChatPendingInputsDismiss:
				if method == methods.MethodChatPendingInputsOwn && req.InputID != nil {
					result = emptyOwn
					for _, item := range items {
						if item.ID == *req.InputID && item.Profile == p.PubKey && s.retiredLocked(key, id, item) {
							result["text"] = item.Text
							break
						}
					}
					return nil
				}
				if len(req.InputIDs) > 0 {
					dismissed, runIDs, missing := []string{}, []string{}, []string{}
					for _, wanted := range req.InputIDs {
						found := false
						for i := range items {
							item := &items[i]
							if item.ID != wanted || item.Profile != p.PubKey || item.State == "dismissed" || item.State == "injected" {
								continue
							}
							if !s.retiredLocked(key, id, *item) {
								return &activePendingInputError{inputID: wanted}
							}
							found = true
							item.Text, item.State = "", "dismissed"
							dismissed = append(dismissed, item.ID)
							if len(item.ID) <= methods.MaxChatInputRunID && !slices.Contains(runIDs, item.ID) {
								runIDs = append(runIDs, item.ID)
							}
							break
						}
						if !found {
							missing = append(missing, wanted)
						}
					}
					if len(dismissed) > 0 {
						if err := s.save(ctx, key, id, items); err != nil {
							return err
						}
					}
					if method == methods.MethodChatPendingInputsDismiss {
						result = map[string]any{"dismissedIds": dismissed, "runIds": runIDs, "missingIds": missing}
						return nil
					}
				}
				page := make([]map[string]any, 0, 20)
				total, remaining := 0, 0
				for i := len(items) - 1; i >= 0; i-- {
					item := items[i]
					if item.Profile != p.PubKey || !s.retiredLocked(key, id, item) {
						continue
					}
					total++
					if req.Before != nil && item.AcceptedAt >= *req.Before {
						continue
					}
					remaining++
					if len(page) < 20 {
						page = append(page, map[string]any{"id": item.ID, "runId": item.ID, "message": map[string]any{"role": "user", "content": item.Text, "timestamp": item.AcceptedAt}, "acceptedAt": item.AcceptedAt, "state": "cancelled", "endCause": "revoked"})
					}
				}
				pending := map[string]any{"items": page, "total": total, "queuedCount": 0}
				if remaining > len(page) {
					pending["nextBefore"] = page[len(page)-1]["acceptedAt"]
				}
				result = map[string]any{"pendingInputs": pending}
				if len(page) > 0 {
					result["sessionId"] = id
				}
			}
			return ctx.Err()
		})
		if err == nil && !current {
			return fmt.Errorf("invalid request: the conversation changed; reload before steering")
		}
		return err
	}
	if method == methods.MethodChatPendingInputsOwn {
		// Revoked users may recover only their own retired input. This deliberate
		// exception does not grant visibility into the session or other inputs.
		err = action()
	} else {
		actor := sessionCollabActor(ctx)
		actor.Admin = slices.Contains(p.Scopes, protocol.MethodScopeOperatorAdmin)
		err = s.sharing.WithSessionWriteAccess(ctx, key, actor, action)
	}
	if err != nil {
		return nostruntime.ControlRPCResult{}, err
	}
	return nostruntime.ControlRPCResult{Result: result}, nil
}
