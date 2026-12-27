package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"metiq/internal/agent/toolbuiltin"
	ctxengine "metiq/internal/context"
	"metiq/internal/gateway/methods"
	gatewayws "metiq/internal/gateway/ws"
	hookspkg "metiq/internal/hooks"
	mcppkg "metiq/internal/mcp"
	nostruntime "metiq/internal/nostr/runtime"
	pluginhooks "metiq/internal/plugins/hooks"
	secretspkg "metiq/internal/secrets"
	"metiq/internal/store/state"
)

func queuePressureStatusPayload(svc *daemonServices, cfg state.ConfigDoc) *methods.QueuePressureStatus {
	if svc == nil || (svc.session.dmQueues == nil && svc.session.steeringMailboxes == nil) {
		return nil
	}
	dmStats := svc.session.dmQueues.Stats()
	steeringStats := svc.session.steeringMailboxes.Stats()
	activeTurns := 0
	if svc.session.sessionTurns != nil {
		activeTurns = svc.session.sessionTurns.ActiveCount()
	}
	liveSubagents := 0
	trackedSubagents := 0
	if svc.session.subagents != nil {
		liveSubagents = svc.session.subagents.LiveCount()
		trackedSubagents = svc.session.subagents.Count()
	}
	pendingTurns := dmStats.PendingTurns + steeringStats.PendingTurns
	return &methods.QueuePressureStatus{
		ActiveTurns:            activeTurns,
		PendingTurns:           pendingTurns,
		QueueDepth:             dmStats.PendingTurns,
		QueuedSessions:         dmStats.Sessions,
		SteeringPendingTurns:   steeringStats.PendingTurns,
		SteeringQueuedSessions: steeringStats.Sessions,
		LiveSubagents:          liveSubagents,
		TrackedSubagents:       trackedSubagents,
		MaxLiveSubagents:       resolveMaxLiveSubagents(cfg),
	}
}

func (h controlRPCHandler) handleOpsRPC(ctx context.Context, in nostruntime.ControlRPCInbound, method string, cfg state.ConfigDoc) (nostruntime.ControlRPCResult, bool, error) {
	dmBus := h.deps.dmBus
	controlBus := h.deps.controlBus
	usageState := h.deps.usageState
	logBuffer := h.deps.logBuffer
	docsRepo := h.deps.docsRepo
	configState := h.deps.configState
	startedAt := h.deps.startedAt
	switch method {
	case methods.MethodLogsTail:
		req, err := methods.DecodeLogsTailParams(in.Params)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		req, err = req.Normalize()
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		if logBuffer == nil {
			return nostruntime.ControlRPCResult{Result: map[string]any{"cursor": req.Cursor, "lines": []string{}, "truncated": false, "reset": false}}, true, nil
		}
		return nostruntime.ControlRPCResult{Result: logBuffer.Tail(req.Cursor, req.Limit, req.MaxBytes)}, true, nil
	case methods.MethodRuntimeObserve:
		req, err := methods.DecodeRuntimeObserveParams(in.Params)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		req, err = req.Normalize()
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		out, err := toolbuiltin.ObserveRuntime(ctx, runtimeObserveToolRequest(req))
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		return nostruntime.ControlRPCResult{Result: out}, true, nil
	case methods.MethodStatus, methods.MethodStatusAlias:
		pubkey := ""
		if dmBus != nil {
			pubkey = dmBus.PublicKey()
		}
		var subs []methods.SubHealthInfo
		if controlBus != nil {
			subs = append(subs, subHealthToInfo(controlBus.HealthSnapshot()))
		}
		if dmBus != nil {
			if reporter, ok := dmBus.(nostruntime.SubHealthReporter); ok {
				subs = append(subs, subHealthToInfo(reporter.HealthSnapshot()))
			}
		}
		if dvmHandler != nil {
			subs = append(subs, subHealthToInfo(dvmHandler.HealthSnapshot()))
		}
		// Collect relay sets for status response.
		var relaySets map[string][]string
		if relaySetRegistry != nil {
			all := relaySetRegistry.All()
			if len(all) > 0 {
				relaySets = make(map[string][]string, len(all))
				for dtag, entry := range all {
					relaySets[dtag] = entry.Relays
				}
			}
		}
		var mcpSnapshot *mcppkg.TelemetrySnapshot
		if h.deps.mcpOps != nil {
			mcpSnapshot = h.deps.mcpOps.telemetrySnapshotPtr()
		}
		var fipsHealth any
		if fipsHealthOpts != nil {
			fipsHealth = toolbuiltin.BuildFIPSHealthInfo(ctx, *fipsHealthOpts)
		}
		return nostruntime.ControlRPCResult{Result: methods.StatusResponse{
			PubKey:        pubkey,
			Relays:        cfg.Relays.Read,
			DMPolicy:      cfg.DM.Policy,
			UptimeSeconds: int(time.Since(startedAt).Seconds()),
			UptimeMS:      time.Since(startedAt).Milliseconds(),
			Version:       "metiqd",
			Subscriptions: subs,
			RelaySets:     relaySets,
			MCP:           mcpSnapshot,
			FIPS:          fipsHealth,
			Queue:         queuePressureStatusPayload(h.deps.services, cfg),
			Recovery:      recoveryStatusSnapshot(),
		}}, true, nil
	case methods.MethodUsageStatus:
		if usageState == nil {
			return nostruntime.ControlRPCResult{Result: map[string]any{"ok": true, "totals": map[string]any{"requests": 0, "tokens": 0}}}, true, nil
		}
		return nostruntime.ControlRPCResult{Result: map[string]any{"ok": true, "totals": usageState.Status()}}, true, nil
	case methods.MethodUsageCost:
		req, err := methods.DecodeUsageCostParams(in.Params)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		req, err = req.Normalize()
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		if usageState == nil {
			return nostruntime.ControlRPCResult{Result: map[string]any{"ok": true, "total_usd": 0, "filtered": false}}, true, nil
		}
		if req.StartDate != "" || req.EndDate != "" || req.Days > 0 {
			return nostruntime.ControlRPCResult{}, true, fmt.Errorf("usage.cost: date filtering is not supported")
		}
		cost := usageState.Cost()
		result := map[string]any{"ok": true, "total_usd": cost["total_usd"], "estimate": cost, "filtered": false}
		return nostruntime.ControlRPCResult{Result: result}, true, nil
	case methods.MethodMemoryForget:
		out, err := h.handleMemoryForget(ctx, in, cfg)
		return out, true, err
	case methods.MethodMemoryIntentArm, methods.MethodMemoryIntentCancel:
		out, err := h.handleMemoryIntent(ctx, in, method, cfg)
		return out, true, err
	case methods.MethodMemoryList:
		out, err := h.handleMemoryList(ctx, in)
		return out, true, err
	case methods.MethodMemoryLinkEvidence:
		out, err := h.handleMemoryLinkEvidence(ctx, in)
		return out, true, err
	case methods.MethodMemoryGraphGet:
		out, err := h.handleMemoryGraph(ctx, in)
		return out, true, err
	case methods.MethodMemoryEnrichmentRetry:
		out, err := h.handleMemoryEnrichmentRetry(ctx, in)
		return out, true, err
	case methods.MethodMemoryRecordForget, methods.MethodMemoryLinkPut, methods.MethodMemoryLinkRemove, methods.MethodMemoryEntityResolve:
		out, err := h.handleMemoryGraphMutation(ctx, in, method)
		return out, true, err
	case methods.MethodMemoryPut:
		out, err := h.handleMemoryPut(ctx, in)
		return out, true, err
	case methods.MethodMemoryGet, methods.MethodMemoryStatus:
		out, err := h.handleMemoryProvider(ctx, in, method)
		return out, true, err
	case methods.MethodMemorySearch:
		out, err := h.handleMemorySearch(ctx, in)
		return out, true, err

	case methods.MethodMemoryCompact:
		var compactReq methods.MemoryCompactRequest
		if len(in.Params) > 0 {
			_ = json.Unmarshal(in.Params, &compactReq)
		}
		if h.deps.contextEngine == nil {
			return nostruntime.ControlRPCResult{Result: methods.MemoryCompactResponse{OK: false, Summary: "no context engine active"}}, true, nil
		}
		sessionToCompact := compactReq.SessionID
		event := pluginhooks.BeforeCompactionEvent{
			BaseEvent: pluginhooks.BaseEvent{SessionID: sessionToCompact},
			Trigger:   "manual", Reason: "memory.compact",
		}
		cr, cErr := runCompactionHooks(ctx, controlHookInvoker, event, func(_ string, _ *pluginhooks.AfterCompactionEvent) (ctxengine.CompactResult, error) {
			flushOutcome, err := ensureSessionMemoryCurrent(ctx, configState.Get(), sessionToCompact, h.deps.sessionStore)
			if err != nil {
				return ctxengine.CompactResult{}, fmt.Errorf("session memory flush: %w", err)
			}
			cr, err := h.deps.contextEngine.Compact(ctx, sessionToCompact)
			if err == nil {
				recordSessionCompaction(h.deps.sessionStore, sessionToCompact, strings.TrimSpace(flushOutcome.Path) != "", time.Now())
			}
			return cr, err
		})
		if cErr != nil {
			return nostruntime.ControlRPCResult{}, true, fmt.Errorf("memory.compact: %w", cErr)
		}
		if !cr.Compacted && cr.Reason != "" {
			cr.Summary = cr.Reason
		}
		return nostruntime.ControlRPCResult{Result: methods.MemoryCompactResponse{
			OK:           cr.OK,
			SessionsRun:  1,
			TokensBefore: cr.TokensBefore,
			TokensAfter:  cr.TokensAfter,
			Summary:      cr.Summary,
		}}, true, nil
	case methods.MethodGatewayIdentityGet:
		pubkey := strings.TrimSpace(in.FromPubKey)
		if dmBus != nil {
			pubkey = dmBus.PublicKey()
		}
		deviceID := pubkey
		if len(deviceID) > 24 {
			deviceID = deviceID[:24]
		}
		return nostruntime.ControlRPCResult{Result: map[string]any{"deviceId": deviceID, "publicKey": pubkey, "pubkey": pubkey}}, true, nil
	case methods.MethodCronList:
		req, err := methods.DecodeCronListParams(in.Params)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		req, err = req.Normalize()
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		out, err := applyCronList(h.deps.cronJobs, req)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		return nostruntime.ControlRPCResult{Result: methods.ApplyCompatResponseAliases(out)}, true, nil
	case methods.MethodCronGet:
		req, err := methods.DecodeCronGetParams(in.Params)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		req, err = req.Normalize()
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		out, err := applyCronGet(h.deps.cronJobs, req)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		return nostruntime.ControlRPCResult{Result: methods.ApplyCompatResponseAliases(out)}, true, nil
	case methods.MethodCronScratchGet:
		req, err := methods.DecodeCronScratchGetParams(in.Params)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		req, err = req.Normalize()
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		out, err := applyCronScratchGet(h.deps.cronJobs, req)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		return nostruntime.ControlRPCResult{Result: methods.ApplyCompatResponseAliases(out)}, true, nil
	case methods.MethodCronScratchSet:
		req, err := methods.DecodeCronScratchSetParams(in.Params)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		req, err = req.Normalize()
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		out, err := applyCronScratchSetPersisted(ctx, h.deps.cronJobs, docsRepo, req)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		return nostruntime.ControlRPCResult{Result: methods.ApplyCompatResponseAliases(out)}, true, nil
	case methods.MethodCronStatus:
		req, err := methods.DecodeCronStatusParams(in.Params)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		req, err = req.Normalize()
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		out, err := applyCronStatus(h.deps.cronJobs, req)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		return nostruntime.ControlRPCResult{Result: methods.ApplyCompatResponseAliases(out)}, true, nil
	case methods.MethodCronAdd:
		req, err := methods.DecodeCronAddParams(in.Params)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		req, err = req.Normalize()
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		out, err := applyCronAddPersisted(ctx, h.deps.cronJobs, docsRepo, req)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		return nostruntime.ControlRPCResult{Result: methods.ApplyCompatResponseAliases(out)}, true, nil
	case methods.MethodCronUpdate:
		req, err := methods.DecodeCronUpdateParams(in.Params)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		req, err = req.Normalize()
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		out, err := applyCronUpdatePersisted(ctx, h.deps.cronJobs, docsRepo, req)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		return nostruntime.ControlRPCResult{Result: methods.ApplyCompatResponseAliases(out)}, true, nil
	case methods.MethodCronRemove:
		req, err := methods.DecodeCronRemoveParams(in.Params)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		req, err = req.Normalize()
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		out, err := applyCronRemovePersisted(ctx, h.deps.cronJobs, docsRepo, req)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		return nostruntime.ControlRPCResult{Result: methods.ApplyCompatResponseAliases(out)}, true, nil
	case methods.MethodCronRun:
		req, err := methods.DecodeCronRunParams(in.Params)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		req, err = req.Normalize()
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		if _, isWS := gatewayws.PrincipalFromContext(ctx); isWS && !in.Internal {
			out, err := h.runCronFromGateway(ctx, req)
			return out, true, err
		}
		out, err := applyCronRun(h.deps.cronJobs, req)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		return nostruntime.ControlRPCResult{Result: methods.ApplyCompatResponseAliases(out)}, true, nil
	case methods.MethodCronHistory, methods.MethodCronAcknowledgeFailure:
		out, err := h.handleCronHistory(ctx, in, method)
		return out, true, err
	case methods.MethodCronRuns:
		req, err := methods.DecodeCronRunsParams(in.Params)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		req, err = req.Normalize()
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		out, err := applyCronRuns(h.deps.cronJobs, req)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		return nostruntime.ControlRPCResult{Result: methods.ApplyCompatResponseAliases(out)}, true, nil
	case methods.MethodExecApprovalGrantsList:
		req, err := methods.DecodeExecApprovalGrantsListParams(in.Params)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		req, err = req.Normalize()
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		grants, err := listExecApprovalGrants(h.deps.execApprovals, req.Limit)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		return nostruntime.ControlRPCResult{Result: map[string]any{"grants": grants}}, true, nil
	case methods.MethodExecApprovalGrantsRevoke:
		req, err := methods.DecodeExecApprovalGrantsRevokeParams(in.Params)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		req, err = req.Normalize()
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		outcome, err := revokeExecApprovalGrant(h.deps.execApprovals, req.GrantID)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		return nostruntime.ControlRPCResult{Result: map[string]any{"outcome": outcome}}, true, nil
	case methods.MethodExecApprovalsGet:
		req, err := methods.DecodeExecApprovalsGetParams(in.Params)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		req, err = req.Normalize()
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		out, err := applyExecApprovalsGet(h.deps.execApprovals, req)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		return nostruntime.ControlRPCResult{Result: methods.ApplyCompatResponseAliases(out)}, true, nil
	case methods.MethodExecApprovalsSet:
		req, err := methods.DecodeExecApprovalsSetParams(in.Params)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		req, err = req.Normalize()
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		out, err := applyExecApprovalsSet(h.deps.execApprovals, req)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		return nostruntime.ControlRPCResult{Result: methods.ApplyCompatResponseAliases(out)}, true, nil
	case methods.MethodExecApprovalsNodeGet:
		req, err := methods.DecodeExecApprovalsNodeGetParams(in.Params)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		req, err = req.Normalize()
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		out, err := applyExecApprovalsNodeGet(h.deps.execApprovals, req)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		return nostruntime.ControlRPCResult{Result: methods.ApplyCompatResponseAliases(out)}, true, nil
	case methods.MethodExecApprovalsNodeSet:
		req, err := methods.DecodeExecApprovalsNodeSetParams(in.Params)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		req, err = req.Normalize()
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		out, err := applyExecApprovalsNodeSet(h.deps.execApprovals, req)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		return nostruntime.ControlRPCResult{Result: methods.ApplyCompatResponseAliases(out)}, true, nil
	case methods.MethodExecApprovalGet:
		req, err := methods.DecodeExecApprovalGetParams(in.Params)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		req, err = req.Normalize()
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		out, err := applyExecApprovalGet(h.deps.execApprovals, req)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		return nostruntime.ControlRPCResult{Result: out}, true, nil
	case methods.MethodExecApprovalList:
		req, err := methods.DecodeExecApprovalListParams(in.Params)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		req, err = req.Normalize()
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		out, err := applyExecApprovalList(h.deps.execApprovals, req)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		return nostruntime.ControlRPCResult{Result: out}, true, nil
	case methods.MethodExecApprovalRequest:
		req, err := methods.DecodeExecApprovalRequestParams(in.Params)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		req, err = req.Normalize()
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		out, err := applyExecApprovalRequest(h.deps.execApprovals, req)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		return nostruntime.ControlRPCResult{Result: methods.ApplyCompatResponseAliases(out)}, true, nil
	case methods.MethodExecApprovalWaitDecision:
		req, err := methods.DecodeExecApprovalWaitDecisionParams(in.Params)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		req, err = req.Normalize()
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		out, err := applyExecApprovalWaitDecision(ctx, h.deps.execApprovals, req)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		return nostruntime.ControlRPCResult{Result: methods.ApplyCompatResponseAliases(out)}, true, nil
	case methods.MethodExecApprovalResolve:
		req, err := methods.DecodeExecApprovalResolveParams(in.Params)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		req, err = req.Normalize()
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		out, err := applyExecApprovalResolve(h.deps.execApprovals, req)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		return nostruntime.ControlRPCResult{Result: methods.ApplyCompatResponseAliases(out)}, true, nil
	case methods.MethodApprovalGet:
		req, err := methods.DecodeExecApprovalGetParams(in.Params)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		req, err = req.Normalize()
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		out, err := applyApprovalGet(h.deps.execApprovals, req)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		return nostruntime.ControlRPCResult{Result: out}, true, nil
	case methods.MethodApprovalList:
		req, err := methods.DecodeApprovalListParams(in.Params)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		req, err = req.Normalize()
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		out, err := applyApprovalList(h.deps.execApprovals, req)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		return nostruntime.ControlRPCResult{Result: out}, true, nil
	case methods.MethodApprovalResolve:
		req, err := methods.DecodeApprovalResolveParams(in.Params)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		req, err = req.Normalize()
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		out, err := applyApprovalResolve(h.deps.execApprovals, req)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		return nostruntime.ControlRPCResult{Result: out}, true, nil
	case methods.MethodSandboxRun:
		req, err := methods.DecodeSandboxRunParams(in.Params)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		out, err := applySandboxRun(ctx, configState, h.deps.docsRepo, req)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		return nostruntime.ControlRPCResult{Result: methods.ApplyCompatResponseAliases(out)}, true, nil
	case methods.MethodMCPList:
		req, err := methods.DecodeMCPListParams(in.Params)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		req, err = req.Normalize()
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		if h.deps.mcpOps == nil {
			return nostruntime.ControlRPCResult{}, true, fmt.Errorf("mcp operations not configured")
		}
		out, err := h.deps.mcpOps.applyList(ctx, req)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		return nostruntime.ControlRPCResult{Result: methods.ApplyCompatResponseAliases(out)}, true, nil
	case methods.MethodMCPGet:
		req, err := methods.DecodeMCPGetParams(in.Params)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		req, err = req.Normalize()
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		if h.deps.mcpOps == nil {
			return nostruntime.ControlRPCResult{}, true, fmt.Errorf("mcp operations not configured")
		}
		out, err := h.deps.mcpOps.applyGet(ctx, req)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		return nostruntime.ControlRPCResult{Result: methods.ApplyCompatResponseAliases(out)}, true, nil
	case methods.MethodMCPPut:
		req, err := methods.DecodeMCPPutParams(in.Params)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		req, err = req.Normalize()
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		if h.deps.mcpOps == nil {
			return nostruntime.ControlRPCResult{}, true, fmt.Errorf("mcp operations not configured")
		}
		out, err := h.deps.mcpOps.applyPut(ctx, req)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		return nostruntime.ControlRPCResult{Result: methods.ApplyCompatResponseAliases(out)}, true, nil
	case methods.MethodMCPRemove:
		req, err := methods.DecodeMCPRemoveParams(in.Params)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		req, err = req.Normalize()
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		if h.deps.mcpOps == nil {
			return nostruntime.ControlRPCResult{}, true, fmt.Errorf("mcp operations not configured")
		}
		out, err := h.deps.mcpOps.applyRemove(ctx, req)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		return nostruntime.ControlRPCResult{Result: methods.ApplyCompatResponseAliases(out)}, true, nil
	case methods.MethodMCPTest:
		req, err := methods.DecodeMCPTestParams(in.Params)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		req, err = req.Normalize()
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		if h.deps.mcpOps == nil {
			return nostruntime.ControlRPCResult{}, true, fmt.Errorf("mcp operations not configured")
		}
		out, err := h.deps.mcpOps.applyTest(ctx, req)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		return nostruntime.ControlRPCResult{Result: methods.ApplyCompatResponseAliases(out)}, true, nil
	case methods.MethodMCPReconnect:
		req, err := methods.DecodeMCPReconnectParams(in.Params)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		req, err = req.Normalize()
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		if h.deps.mcpOps == nil {
			return nostruntime.ControlRPCResult{}, true, fmt.Errorf("mcp operations not configured")
		}
		out, err := h.deps.mcpOps.applyReconnect(ctx, req)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		return nostruntime.ControlRPCResult{Result: methods.ApplyCompatResponseAliases(out)}, true, nil
	case methods.MethodMCPAuthStatus:
		if err := methods.DecodeMCPAuthStatusParams(in.Params); err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		out, err := h.deps.mcpAuth.status(cfg, time.Now())
		return nostruntime.ControlRPCResult{Result: out}, true, err
	case methods.MethodMCPAuthStart:
		req, err := methods.DecodeMCPAuthStartParams(in.Params)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		req, err = req.Normalize()
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		if h.deps.mcpAuth == nil {
			return nostruntime.ControlRPCResult{}, true, fmt.Errorf("mcp auth not configured")
		}
		out, err := h.deps.mcpAuth.applyStart(ctx, req)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		return nostruntime.ControlRPCResult{Result: methods.ApplyCompatResponseAliases(out)}, true, nil
	case methods.MethodMCPAuthCancel:
		req, err := methods.DecodeMCPAuthCancelParams(in.Params)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		if h.deps.mcpAuth == nil {
			return nostruntime.ControlRPCResult{}, true, fmt.Errorf("mcp auth not configured")
		}
		out, err := h.deps.mcpAuth.cancelFlow(req.Server, req.FlowID)
		return nostruntime.ControlRPCResult{Result: out}, true, err
	case methods.MethodMCPAuthRefresh:
		req, err := methods.DecodeMCPAuthRefreshParams(in.Params)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		req, err = req.Normalize()
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		if h.deps.mcpAuth == nil {
			return nostruntime.ControlRPCResult{}, true, fmt.Errorf("mcp auth not configured")
		}
		out, err := h.deps.mcpAuth.applyRefresh(ctx, req)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		return nostruntime.ControlRPCResult{Result: methods.ApplyCompatResponseAliases(out)}, true, nil
	case methods.MethodMCPAuthClear:
		req, err := methods.DecodeMCPAuthClearParams(in.Params)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		req, err = req.Normalize()
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		if h.deps.mcpAuth == nil {
			return nostruntime.ControlRPCResult{}, true, fmt.Errorf("mcp auth not configured")
		}
		out, err := h.deps.mcpAuth.applyClear(ctx, req)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		return nostruntime.ControlRPCResult{Result: methods.ApplyCompatResponseAliases(out)}, true, nil
	case methods.MethodConfigDesktopSetCredential:
		if !in.Internal {
			if _, ok := gatewayws.ConnectionIDFromContext(ctx); !ok || !in.Authenticated {
				return nostruntime.ControlRPCResult{}, true, fmt.Errorf("forbidden: authenticated WebSocket connection required")
			}
		}
		if h.deps.services == nil || h.deps.services.handlers.secretsStore == nil {
			return nostruntime.ControlRPCResult{}, true, fmt.Errorf("protected secret store unavailable")
		}
		req, err := methods.DecodeDesktopSetCredentialParams(in.Params)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		commit, err := commitRuntimeConfigMutation(ctx, h.deps.docsRepo, h.deps.configState, configMutationCommitRequest{
			BaseHash: req.BaseHash, CheckBaseBeforeBuild: true, SkipIfUnchanged: true, DeferRestart: req.Restart == "defer",
			BuildNext: func(current state.ConfigDoc) (state.ConfigDoc, error) {
				if _, err := h.deps.services.handlers.secretsStore.ResolveStoredCredential(req.SecretName); err != nil {
					return current, err
				}
				return methods.AssociateDesktopCredential(current, req)
			},
		})
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		return nostruntime.ControlRPCResult{Result: methods.ConfigDesktopPatchResult{OK: true, Hash: commit.Next.Hash(), RestartPending: commit.RestartPending}}, true, nil
	case methods.MethodSecretsStoreList, methods.MethodSecretsStoreSet, methods.MethodSecretsStoreDelete:
		if _, ok := gatewayws.ConnectionIDFromContext(ctx); !ok && !in.Internal {
			return nostruntime.ControlRPCResult{}, true, fmt.Errorf("%s requires an authenticated WebSocket connection", method)
		}
		if h.deps.services == nil || h.deps.services.handlers.secretsStore == nil {
			return nostruntime.ControlRPCResult{}, true, fmt.Errorf("protected secret store unavailable")
		}
		store := h.deps.services.handlers.secretsStore
		switch method {
		case methods.MethodSecretsStoreList:
			if _, err := methods.DecodeSecretsStoreListParams(in.Params); err != nil {
				return nostruntime.ControlRPCResult{}, true, err
			}
			records, err := store.ListStoredSecrets()
			if err != nil {
				return nostruntime.ControlRPCResult{}, true, err
			}
			entries := make([]any, 0, len(records))
			for _, record := range records {
				if record.Kind == secretspkg.StoredSecretKindEnv {
					entries = append(entries, methods.SecretsStoreEnvEntry{Name: record.Name, Kind: string(record.Kind), ScopeKind: "team", ScopeID: "", CreatedAtMS: record.CreatedAtMS, UpdatedAtMS: record.UpdatedAtMS, UpdatedBy: record.UpdatedBy, Value: record.Value})
				} else {
					entries = append(entries, methods.SecretsStoreSecretEntry{Name: record.Name, Kind: string(record.Kind), ScopeKind: "team", ScopeID: "", CreatedAtMS: record.CreatedAtMS, UpdatedAtMS: record.UpdatedAtMS, UpdatedBy: record.UpdatedBy, AllowedHosts: append([]string(nil), record.AllowedHosts...)})
				}
			}
			return nostruntime.ControlRPCResult{Result: map[string]any{"entries": entries}}, true, nil
		case methods.MethodSecretsStoreSet:
			req, err := methods.DecodeSecretsStoreSetParams(in.Params)
			if err != nil {
				return nostruntime.ControlRPCResult{}, true, err
			}
			if req, err = req.Normalize(); err != nil {
				return nostruntime.ControlRPCResult{}, true, err
			}
			if _, err := store.SetStoredSecret(req.Name, req.Value, req.Kind, req.AllowedHosts, in.FromPubKey); err != nil {
				return nostruntime.ControlRPCResult{}, true, err
			}
			return nostruntime.ControlRPCResult{Result: map[string]any{"ok": true, "reloaded": true, "warningCount": 0}}, true, nil
		case methods.MethodSecretsStoreDelete:
			req, err := methods.DecodeSecretsStoreDeleteParams(in.Params)
			if err != nil {
				return nostruntime.ControlRPCResult{}, true, err
			}
			if req, err = req.Normalize(); err != nil {
				return nostruntime.ControlRPCResult{}, true, err
			}
			if _, err := store.DeleteStoredSecret(req.Name); err != nil {
				return nostruntime.ControlRPCResult{}, true, err
			}
			return nostruntime.ControlRPCResult{Result: map[string]any{"ok": true, "reloaded": true, "warningCount": 0}}, true, nil
		}
		return nostruntime.ControlRPCResult{}, true, fmt.Errorf("unsupported secret store method")
	case methods.MethodSecretsReload:
		req, err := methods.DecodeSecretsReloadParams(in.Params)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		req, err = req.Normalize()
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		out, err := applySecretsReload(req)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		return nostruntime.ControlRPCResult{Result: methods.ApplyCompatResponseAliases(out)}, true, nil
	case methods.MethodSecretsResolve:
		req, err := methods.DecodeSecretsResolveParams(in.Params)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		req, err = req.Normalize()
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		out, err := applySecretsResolve(req)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		return nostruntime.ControlRPCResult{Result: methods.ApplyCompatResponseAliases(out)}, true, nil
	case methods.MethodWizardStart:
		req, err := methods.DecodeWizardStartParams(in.Params)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		req, err = req.Normalize()
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		out, err := applyWizardStart(h.deps.wizards, req)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		return nostruntime.ControlRPCResult{Result: methods.ApplyCompatResponseAliases(out)}, true, nil
	case methods.MethodWizardNext:
		req, err := methods.DecodeWizardNextParams(in.Params)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		req, err = req.Normalize()
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		out, err := applyWizardNext(h.deps.wizards, req)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		return nostruntime.ControlRPCResult{Result: methods.ApplyCompatResponseAliases(out)}, true, nil
	case methods.MethodWizardCancel:
		req, err := methods.DecodeWizardCancelParams(in.Params)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		req, err = req.Normalize()
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		out, err := applyWizardCancel(h.deps.wizards, req)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		return nostruntime.ControlRPCResult{Result: methods.ApplyCompatResponseAliases(out)}, true, nil
	case methods.MethodWizardStatus:
		req, err := methods.DecodeWizardStatusParams(in.Params)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		req, err = req.Normalize()
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		out, err := applyWizardStatus(h.deps.wizards, req)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		return nostruntime.ControlRPCResult{Result: methods.ApplyCompatResponseAliases(out)}, true, nil
	case methods.MethodUpdateRun:
		req, err := methods.DecodeUpdateRunParams(in.Params)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		req, err = req.Normalize()
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		out, err := applyUpdateRun(h.deps.ops, req)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		return nostruntime.ControlRPCResult{Result: methods.ApplyCompatResponseAliases(out)}, true, nil
	case methods.MethodTalkConfig:
		req, err := methods.DecodeTalkConfigParams(in.Params)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		req, err = req.Normalize()
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		out, err := applyTalkConfig(cfg, h.deps.ops, req)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		return nostruntime.ControlRPCResult{Result: methods.ApplyCompatResponseAliases(out)}, true, nil
	case methods.MethodTalkMode:
		req, err := methods.DecodeTalkModeParams(in.Params)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		req, err = req.Normalize()
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		out, err := applyTalkMode(h.deps.ops, req)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		return nostruntime.ControlRPCResult{Result: methods.ApplyCompatResponseAliases(out)}, true, nil
	case methods.MethodLastHeartbeat:
		req, err := methods.DecodeLastHeartbeatParams(in.Params)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		req, err = req.Normalize()
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		out, err := applyLastHeartbeat(h.deps.ops, req)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		return nostruntime.ControlRPCResult{Result: methods.ApplyCompatResponseAliases(out)}, true, nil
	case methods.MethodSetHeartbeats:
		req, err := methods.DecodeSetHeartbeatsParams(in.Params)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		req, err = req.Normalize()
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		out, err := applySetHeartbeats(h.deps.ops, req)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		return nostruntime.ControlRPCResult{Result: methods.ApplyCompatResponseAliases(out)}, true, nil
	case methods.MethodWake:
		req, err := methods.DecodeWakeParams(in.Params)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		req, err = req.Normalize()
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		out, err := applyWake(h.deps.ops, req)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		return nostruntime.ControlRPCResult{Result: methods.ApplyCompatResponseAliases(out)}, true, nil
	case methods.MethodSystemPresence:
		req, err := methods.DecodeSystemPresenceParams(in.Params)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		req, err = req.Normalize()
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		out, err := applySystemPresence(h.deps.ops, req)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		return nostruntime.ControlRPCResult{Result: methods.ApplyCompatResponseAliases(out)}, true, nil
	case methods.MethodSystemEvent:
		req, err := methods.DecodeSystemEventParams(in.Params)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		req, err = req.Normalize()
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		out, err := applySystemEvent(h.deps.ops, req)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		return nostruntime.ControlRPCResult{Result: methods.ApplyCompatResponseAliases(out)}, true, nil
	case methods.MethodSend:
		req, err := methods.DecodeSendParams(in.Params)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		req, err = req.Normalize()
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		out, err := applySend(ctx, dmBus, req)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		return nostruntime.ControlRPCResult{Result: methods.ApplyCompatResponseAliases(out)}, true, nil
	case methods.MethodBrowserRequest:
		req, err := methods.DecodeBrowserRequestParams(in.Params)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		req, err = req.Normalize()
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		out, err := applyBrowserRequest(req)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		return nostruntime.ControlRPCResult{Result: methods.ApplyCompatResponseAliases(out)}, true, nil
	case methods.MethodVoicewakeGet:
		req, err := methods.DecodeVoicewakeGetParams(in.Params)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		req, err = req.Normalize()
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		out, err := applyVoicewakeGet(h.deps.ops, req)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		return nostruntime.ControlRPCResult{Result: methods.ApplyCompatResponseAliases(out)}, true, nil
	case methods.MethodVoicewakeSet:
		req, err := methods.DecodeVoicewakeSetParams(in.Params)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		req, err = req.Normalize()
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		out, err := applyVoicewakeSet(h.deps.ops, req)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		return nostruntime.ControlRPCResult{Result: methods.ApplyCompatResponseAliases(out)}, true, nil
	case methods.MethodTTSStatus:
		req, err := methods.DecodeTTSStatusParams(in.Params)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		req, err = req.Normalize()
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		out, err := applyTTSStatus(h.deps.ops, req)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		return nostruntime.ControlRPCResult{Result: methods.ApplyCompatResponseAliases(out)}, true, nil
	case methods.MethodTTSProviders:
		req, err := methods.DecodeTTSProvidersParams(in.Params)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		req, err = req.Normalize()
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		out, err := applyTTSProviders(h.deps.ops, req)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		return nostruntime.ControlRPCResult{Result: methods.ApplyCompatResponseAliases(out)}, true, nil
	case methods.MethodTTSSetProvider:
		req, err := methods.DecodeTTSSetProviderParams(in.Params)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		req, err = req.Normalize()
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		out, err := applyTTSSetProvider(h.deps.ops, req)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		return nostruntime.ControlRPCResult{Result: methods.ApplyCompatResponseAliases(out)}, true, nil
	case methods.MethodTTSEnable:
		req, err := methods.DecodeTTSEnableParams(in.Params)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		req, err = req.Normalize()
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		out, err := applyTTSEnable(h.deps.ops, req)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		return nostruntime.ControlRPCResult{Result: methods.ApplyCompatResponseAliases(out)}, true, nil
	case methods.MethodTTSDisable:
		req, err := methods.DecodeTTSDisableParams(in.Params)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		req, err = req.Normalize()
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		out, err := applyTTSDisable(h.deps.ops, req)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		return nostruntime.ControlRPCResult{Result: methods.ApplyCompatResponseAliases(out)}, true, nil
	case methods.MethodTTSConvert:
		req, err := methods.DecodeTTSConvertParams(in.Params)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		req, err = req.Normalize()
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		out, err := applyTTSConvert(ctx, h.deps.ops, req)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		return nostruntime.ControlRPCResult{Result: methods.ApplyCompatResponseAliases(out)}, true, nil

	// ── Hooks ────────────────────────────────────────────────────────────────
	case methods.MethodHooksList:
		var statuses []map[string]any
		if h.deps.hooksMgrFull != nil {
			for _, s := range h.deps.hooksMgrFull.List() {
				statuses = append(statuses, hookspkg.StatusToMap(s))
			}
		}
		if statuses == nil {
			statuses = []map[string]any{}
		}
		return nostruntime.ControlRPCResult{Result: map[string]any{"hooks": statuses}}, true, nil

	case methods.MethodHooksEnable:
		var req struct {
			HookKey string `json:"hookKey"`
			Key     string `json:"key"`
		}
		if len(in.Params) > 0 {
			_ = json.Unmarshal(in.Params, &req)
		}
		key := req.HookKey
		if key == "" {
			key = req.Key
		}
		if key == "" {
			return nostruntime.ControlRPCResult{}, true, fmt.Errorf("hookKey is required")
		}
		if h.deps.hooksMgrFull != nil {
			h.deps.hooksMgrFull.SetEnabled(key, true)
		}
		return nostruntime.ControlRPCResult{Result: map[string]any{"ok": true, "hookKey": key, "enabled": true}}, true, nil

	case methods.MethodHooksDisable:
		var req struct {
			HookKey string `json:"hookKey"`
			Key     string `json:"key"`
		}
		if len(in.Params) > 0 {
			_ = json.Unmarshal(in.Params, &req)
		}
		key := req.HookKey
		if key == "" {
			key = req.Key
		}
		if key == "" {
			return nostruntime.ControlRPCResult{}, true, fmt.Errorf("hookKey is required")
		}
		if h.deps.hooksMgrFull != nil {
			h.deps.hooksMgrFull.SetEnabled(key, false)
		}
		return nostruntime.ControlRPCResult{Result: map[string]any{"ok": true, "hookKey": key, "enabled": false}}, true, nil

	case methods.MethodHooksInfo:
		var req struct {
			HookKey string `json:"hookKey"`
			Key     string `json:"key"`
		}
		if len(in.Params) > 0 {
			_ = json.Unmarshal(in.Params, &req)
		}
		key := req.HookKey
		if key == "" {
			key = req.Key
		}
		if key == "" {
			return nostruntime.ControlRPCResult{}, true, fmt.Errorf("hookKey is required")
		}
		if h.deps.hooksMgrFull == nil {
			return nostruntime.ControlRPCResult{}, true, fmt.Errorf("hook %q not found", key)
		}
		info := h.deps.hooksMgrFull.Info(key)
		if info == nil {
			return nostruntime.ControlRPCResult{}, true, fmt.Errorf("hook %q not found", key)
		}
		return nostruntime.ControlRPCResult{Result: hookspkg.StatusToMap(*info)}, true, nil

	case methods.MethodHooksCheck:
		var statuses []map[string]any
		if h.deps.hooksMgrFull != nil {
			for _, s := range h.deps.hooksMgrFull.List() {
				statuses = append(statuses, hookspkg.StatusToMap(s))
			}
		}
		if statuses == nil {
			statuses = []map[string]any{}
		}
		return nostruntime.ControlRPCResult{Result: map[string]any{
			"hooks":      statuses,
			"totalHooks": len(statuses),
			"eligible":   countEligible(statuses),
		}}, true, nil

	default:
		return nostruntime.ControlRPCResult{}, false, nil
	}
}
