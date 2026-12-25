package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"log"

	"metiq/internal/gateway/chatsubmit"
	"metiq/internal/gateway/methods"
	"metiq/internal/gateway/sessioncoord"
	gatewayws "metiq/internal/gateway/ws"
	nostruntime "metiq/internal/nostr/runtime"
	"metiq/internal/store/state"
)

var (
	errSubmitAgentMismatch = errors.New("asserted agent differs from the session's active agent")
	errSubmitCacheDenied   = errors.New("session cache policy does not allow durable sends")
	errSubmitSessionDenied = errors.New("forbidden: session access denied")
)

// Nil in ordinary daemon builds. Only the process-test build can install a hook.
var daemonChatSubmitTestBarrier func(chatSubmitStage) error

type chatSubmitStage string

const (
	submitBeforeClaim chatSubmitStage = "before-claim"
	submitAfterClaim  chatSubmitStage = "after-claim"
	submitAfterLaunch chatSubmitStage = "after-launch"
	submitBeforeReply chatSubmitStage = "before-reply"
)

func (h controlRPCHandler) handleChatSubmitRPC(ctx context.Context, in nostruntime.ControlRPCInbound, method string, cfg state.ConfigDoc) (result nostruntime.ControlRPCResult, err error) {
	p, ok := gatewayws.PrincipalFromContext(ctx)
	if !ok || !p.Authenticated || p.Method != "device-token" || p.Role != "operator" || p.Subject == "" || p.DeviceCredentialID == "" {
		return result, errors.New("forbidden: chat receipts require an authenticated paired operator")
	}
	ledger := h.deps.chatReceipts
	if ledger == nil || h.deps.docsRepo == nil || h.deps.transcriptRepo == nil || h.deps.chatCancels == nil {
		return result, errors.New("chat submit unavailable")
	}
	if method == methods.MethodChatSubmitStatus {
		req, err := methods.DecodeChatSubmitStatusParams(in.Params)
		if err != nil {
			return result, err
		}
		r, err := ledger.Get(ctx, p.Subject, req.ClientMessageID)
		if errors.Is(err, chatsubmit.ErrNotFound) {
			return nostruntime.ControlRPCResult{Result: methods.ChatSubmitReceipt{ClientMessageID: req.ClientMessageID, State: "notFound"}}, nil
		}
		if err != nil {
			return result, errors.New("chat receipt unavailable")
		}
		if err := h.authorizeChatReceipt(ctx, r.SessionKey, p, false); err != nil {
			return result, err
		}
		return receiptResult(h.reconcileChatReceipt(ctx, p.Subject, r)), nil
	}

	req, err := methods.DecodeChatSubmitParams(in.Params)
	if err != nil {
		return result, err
	}
	if err := h.authorizeChatReceipt(ctx, req.SessionKey, p, true); err != nil {
		return result, err
	}
	barrier := func(stage chatSubmitStage) error {
		if h.deps.chatSubmitBarrier != nil {
			return h.deps.chatSubmitBarrier(stage)
		}
		return nil
	}
	if err := barrier(submitBeforeClaim); err != nil {
		return result, err
	}
	canonical, _ := json.Marshal(req) // A fixed struct of normalized strings.
	r, fresh, err := ledger.Claim(ctx, p.Subject, req.ClientMessageID, req.SessionKey, sha256.Sum256(canonical))
	if err != nil {
		if errors.Is(err, chatsubmit.ErrConflict) {
			if authErr := h.authorizeChatReceipt(ctx, r.SessionKey, p, true); authErr != nil {
				return result, authErr
			}
			return result, err
		}
		if errors.Is(err, chatsubmit.ErrQuota) {
			return result, err
		}
		log.Printf("chat submit claim failed: %v", err)
		return result, errors.New("chat receipt unavailable")
	}
	// Recheck the ACL before exposing an existing receipt or admitting a fresh
	// claim. No client credential or socket generation forms part of the key.
	if !fresh {
		if err := h.authorizeChatReceipt(ctx, r.SessionKey, p, true); err != nil {
			return result, err
		}
		return receiptResult(h.reconcileChatReceipt(ctx, p.Subject, r)), nil
	}
	if err := barrier(submitAfterClaim); err != nil {
		return result, err
	}
	stateName, reason := chatsubmit.Rejected, ""
	var admissionErr error
	if err := h.authorizeChatReceipt(ctx, r.SessionKey, p, true); err != nil {
		admissionErr = err
		reason = "admission_unavailable"
		if errors.Is(err, errSubmitSessionDenied) {
			reason = "session_access_denied"
		}
	} else {
		current, err := h.deps.docsRepo.GetSession(ctx, req.SessionKey)
		switch {
		case errors.Is(err, state.ErrNotFound) || boolMeta(current.Meta, "deleted"):
			reason = "session_not_found"
		case err != nil:
			reason = "admission_unavailable"
		case methods.ChatCachePolicyForSession(current) != methods.ChatCacheAllowed:
			reason = "cache_policy_denied"
		default:
			guard := func(launch func() error) error {
				return h.deps.docsRepo.WithSessionAdmission(ctx, req.SessionKey, func(doc state.SessionDoc, sharing state.SessionSharingDoc, placement state.SessionPlacementDoc) error {
					if err := sessioncoord.AuthorizeSessionPatch(sharing, placement, gatewayPrincipalCollabActor(p)); err != nil {
						return errSubmitSessionDenied
					}
					if boolMeta(doc.Meta, "deleted") {
						return state.ErrNotFound
					}
					if methods.ChatCachePolicyForSession(doc) != methods.ChatCacheAllowed {
						return errSubmitCacheDenied
					}
					return launch()
				})
			}
			_, err := h.admitAgentTurn(ctx, cfg, methods.AgentRequest{SessionID: req.SessionKey, Message: req.Text}, r.RunID, r.MessageID, req.AgentID, guard)
			switch {
			case errors.Is(err, state.ErrNotFound):
				reason = "session_not_found"
			case errors.Is(err, errSubmitSessionDenied):
				reason, admissionErr = "session_access_denied", err
			case errors.Is(err, errSubmitCacheDenied):
				reason = "cache_policy_denied"
			case errors.Is(err, errSubmitAgentMismatch):
				reason = "agent_mismatch"
			case err != nil:
				reason = "admission_failed"
			default:
				if err := barrier(submitAfterLaunch); err != nil {
					return result, err
				}
				stateName = chatsubmit.Accepted
			}
		}
	}
	// A lost or canceled RPC must not cancel the admission receipt commit.
	if err := ledger.Settle(context.WithoutCancel(ctx), p.Subject, r, stateName, reason); err != nil {
		log.Printf("chat submit settlement failed: %v", err)
	} else {
		r.State, r.Reason = stateName, reason
	}
	if admissionErr != nil {
		return result, admissionErr
	}
	if err := barrier(submitBeforeReply); err != nil {
		return result, err
	}
	if err := h.authorizeChatReceipt(ctx, r.SessionKey, p, true); err != nil {
		// Do not disclose the receipt, or return a definitive rejection code:
		// the turn may already have been admitted before access changed.
		return result, errors.New("chat receipt unavailable")
	}
	return receiptResult(r), nil
}

// Use the fail-closed durable ACL check, not the legacy mutation hook's
// permissive storage-error fallback. Status is also session-scoped.
func (h controlRPCHandler) authorizeChatReceipt(ctx context.Context, key string, p gatewayws.ControlPrincipal, write bool) error {
	return authorizeSessionSnapshot(ctx, h.deps.docsRepo, key, gatewayPrincipalCollabActor(p), write)
}

func authorizeSessionSnapshot(ctx context.Context, docs *state.DocsRepository, key string, actor sessioncoord.Actor, write bool) error {
	sharing, err := docs.GetSessionSharing(ctx, key)
	if err != nil && !errors.Is(err, state.ErrNotFound) {
		return errors.New("session authorization unavailable")
	}
	placement, err := docs.GetSessionPlacement(ctx, key)
	if err != nil && !errors.Is(err, state.ErrNotFound) {
		return errors.New("session authorization unavailable")
	}
	authorize := sessioncoord.AuthorizeSessionRead
	if write {
		authorize = sessioncoord.AuthorizeSessionPatch
	}
	if err := authorize(sharing, placement, actor); err != nil {
		return errSubmitSessionDenied
	}
	return nil
}

// Reconciliation changes only internal bookkeeping, never the session or run.
func (h controlRPCHandler) reconcileChatReceipt(ctx context.Context, subject string, r chatsubmit.Receipt) chatsubmit.Receipt {
	if r.State == chatsubmit.Claimed {
		entry, err := h.deps.transcriptRepo.GetEntry(ctx, r.SessionKey, "turn:"+r.RunID+":user")
		if err == nil && entry.SessionID == r.SessionKey && entry.EntryID == "turn:"+r.RunID+":user" && entry.Role == "user" && !entry.Deleted && entry.Meta["run_id"] == r.RunID && entry.Meta["client_message_id"] == r.MessageID {
			if err := h.deps.chatReceipts.Settle(ctx, subject, r, chatsubmit.Accepted, ""); err != nil {
				log.Printf("chat receipt reconciliation failed: %v", err)
			}
			r.State = chatsubmit.Accepted
		}
	}
	return r
}

func receiptResult(r chatsubmit.Receipt) nostruntime.ControlRPCResult {
	out := methods.ChatSubmitReceipt{ClientMessageID: r.MessageID, SessionKey: r.SessionKey, State: r.State, Reason: r.Reason}
	switch r.State {
	case chatsubmit.Claimed:
		out.State = "unknown"
	case chatsubmit.Accepted:
		out.RunID = r.RunID
	}
	return nostruntime.ControlRPCResult{Result: out}
}
