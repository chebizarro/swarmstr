package main

import (
	"context"
	"fmt"
	"log"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"metiq/internal/agent"
	"metiq/internal/gateway/methods"
	"metiq/internal/gateway/protocol"
	"metiq/internal/memory"
	nostruntime "metiq/internal/nostr/runtime"
	"metiq/internal/store/state"
)

func (h controlRPCHandler) memoryLifecycleSession(req methods.MemoryLifecycleRequest, cfg state.ConfigDoc) (state.SessionEntry, error) {
	if h.deps.sessionStore == nil || !slices.Contains(heartbeatRunnerAgentIDs(cfg), req.AgentID) {
		return state.SessionEntry{}, fmt.Errorf("memory lifecycle session unavailable")
	}
	entry, ok := h.deps.sessionStore.Get(req.SessionKey)
	if !ok || entry.SessionID != req.SessionID || defaultAgentID(entry.AgentID) != req.AgentID {
		return state.SessionEntry{}, fmt.Errorf("memory lifecycle session unavailable or changed")
	}
	key, _, found, err := h.deps.sessionStore.ResolveSessionKey(req.SessionID)
	if err != nil || !found || key != req.SessionKey {
		return state.SessionEntry{}, fmt.Errorf("memory lifecycle session is ambiguous")
	}
	return entry, nil
}

func (h controlRPCHandler) handleMemoryForget(ctx context.Context, in nostruntime.ControlRPCInbound, cfg state.ConfigDoc) (nostruntime.ControlRPCResult, error) {
	principal, err := authenticatedGatewayOperator(ctx)
	if err != nil || !slices.Contains(principal.Scopes, protocol.MethodScopeOperatorAdmin) {
		return nostruntime.ControlRPCResult{}, fmt.Errorf("forbidden: operator.admin required")
	}
	owner := strings.TrimSpace(principal.Subject)
	if owner == "" {
		return nostruntime.ControlRPCResult{}, fmt.Errorf("forget requires an identified owner")
	}
	req, err := methods.DecodeMemoryForget(in.Params)
	if err != nil {
		return nostruntime.ControlRPCResult{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	var reply nostruntime.ControlRPCResult
	err = withExclusiveSessionTurn(ctx, req.SessionKey, 0, func() error {
		entry, err := h.memoryLifecycleSession(req, cfg)
		if err != nil {
			return err
		}
		roots := []string{workspaceDirForAgent(cfg, req.AgentID), entry.SpawnedWorkspace}
		// Include the previously recorded managed notes location when a workspace
		// has moved. Validate the exact generated path before trusting it.
		if path := entry.SessionMemoryFile; filepath.IsAbs(path) {
			root := filepath.Dir(filepath.Dir(filepath.Dir(path)))
			for _, id := range []string{req.SessionKey, req.SessionID} {
				if expected, err := memory.SessionMemoryFilePath(root, id); err == nil && expected == path {
					roots = append(roots, root)
				}
			}
		}
		receipt, err := memory.ForgetSession(ctx, h.deps.memoryIndex, memory.ForgetSessionRequest{
			AgentID: req.AgentID, SessionID: req.SessionID, Owner: owner, Aliases: []string{req.SessionKey}, Workspaces: roots,
			ClearRuntime: func() error {
				ids := slices.Compact([]string{req.SessionKey, req.SessionID})
				if err := eraseOwnedTranscriptArchives(ctx, h.deps.memoryArchiveDir, ids); err != nil {
					return err
				}
				for _, key := range ids {
					if h.deps.memoryArchiveDir != "" && entry.SessionFile == sessionTranscriptPath(key) {
						parent := filepath.Dir(entry.SessionFile)
						resolved, err := filepath.EvalSymlinks(parent)
						if err == nil && resolved != parent {
							return fmt.Errorf("session transcript directory is not canonical")
						}
						if err := removeOwnedSessionArtifact(entry.SessionFile); err != nil {
							return err
						}
					}
					if err := resetContextEngineForRotatedSession(ctx, h.deps.contextEngine, key, nil); err != nil {
						return err
					}
				}
				return h.deps.sessionStore.ClearSessionMemoryProjections(req.SessionKey, req.SessionID)
			},
		}, h.deps.memoryProjection)
		if err != nil && receipt.ID == "" {
			return err
		}
		status := "complete"
		if err != nil {
			status = "pending"
			log.Printf("memory forget receipt=%s pending: %v", receipt.ID, err)
		}
		reply.Result = map[string]any{"status": status, "receipt": receipt}
		return nil
	})
	return reply, err
}

func (h controlRPCHandler) handleMemoryIntent(ctx context.Context, in nostruntime.ControlRPCInbound, method string, cfg state.ConfigDoc) (nostruntime.ControlRPCResult, error) {
	principal, err := authenticatedGatewayOperator(ctx)
	if err != nil || principal.PubKey == "" || (!slices.Contains(principal.Scopes, protocol.MethodScopeOperatorWrite) && !slices.Contains(principal.Scopes, protocol.MethodScopeOperatorAdmin)) {
		return nostruntime.ControlRPCResult{}, fmt.Errorf("forbidden: signed operator with write scope required")
	}
	req, err := methods.DecodeMemoryIntent(method, in.Params)
	if err != nil {
		return nostruntime.ControlRPCResult{}, err
	}
	var result memory.StandingIntent
	err = h.deps.sessionCoordinator.WithSessionWriteAccess(ctx, req.SessionKey, sessionCollabActor(ctx), func() error {
		entry, err := h.memoryLifecycleSession(req.MemoryLifecycleRequest, cfg)
		if err != nil {
			return err
		}
		if entry.LastChannel != "nostr" || entry.LastTo != principal.PubKey {
			return fmt.Errorf("standing intents require the caller's Nostr DM conversation")
		}
		scope := memory.IntentScope{Agent: req.AgentID, Conversation: req.SessionKey, Sender: principal.PubKey}
		if method == methods.MethodMemoryIntentCancel {
			result, err = memory.CancelStandingIntent(h.deps.memoryIndex, scope, req.ID)
		} else {
			result, err = memory.ArmStandingIntent(h.deps.memoryIndex, scope, req.ID, req.Trigger, req.Reminder, time.Now(), time.Duration(req.TTLSeconds)*time.Second, time.Duration(req.CooldownSeconds)*time.Second, req.MaxFires)
		}
		return err
	})
	if err != nil {
		return nostruntime.ControlRPCResult{}, err
	}
	return nostruntime.ControlRPCResult{Result: map[string]any{"id": result.ID, "status": result.State, "expiresAt": result.ExpiresAt, "fireCount": result.FireCount}}, nil
}

func standingIntentPrompt(index memory.Store, scope memory.IntentScope, eventID, text string) string {
	reminders, err := memory.ClaimStandingIntents(index, scope, eventID, text, time.Now())
	if err != nil {
		log.Printf("standing intent claim: %v", err)
		return ""
	}
	if len(reminders) == 0 {
		return ""
	}
	return agent.WrapUntrustedPromptDataBlock("Prior reminders set by this sender", strings.Join(reminders, "\n"), 1200)
}
