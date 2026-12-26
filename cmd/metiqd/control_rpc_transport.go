package main

import (
	"context"
	"errors"
	"log"
	"strings"
	"time"

	"metiq/internal/agent"
	"metiq/internal/gateway/channels"
	"metiq/internal/gateway/chatsubmit"
	"metiq/internal/gateway/methods"
	gatewayprotocol "metiq/internal/gateway/protocol"
	gatewayws "metiq/internal/gateway/ws"
	"metiq/internal/memory"
	nostruntime "metiq/internal/nostr/runtime"
	pluginmanager "metiq/internal/plugins/manager"
	"metiq/internal/store/state"
)

func handleControlRPCRequest(
	ctx context.Context,
	in nostruntime.ControlRPCInbound,
	dmBus nostruntime.DMTransport,
	controlBus *nostruntime.ControlRPCBus,
	chatCancels *chatAbortRegistry,
	usageState *usageTracker,
	logBuffer *runtimeLogBuffer,
	channelState *channelRuntimeState,
	docsRepo *state.DocsRepository,
	transcriptRepo *state.TranscriptRepository,
	memoryIndex memory.Store,
	configState *runtimeConfigStore,
	tools *agent.ToolRegistry,
	pluginMgr *pluginmanager.GojaPluginManager,
	startedAt time.Time,
) (nostruntime.ControlRPCResult, error) {
	// Ensure controlServices is safe for field access (may be nil in tests).
	svc := controlServices
	if svc == nil {
		svc = &daemonServices{
			emitter:   controlWsEmitter,
			emitterMu: &controlWsEmitterMu,
			session: sessionServices{
				sessionStore:       controlSessionStore,
				sessionCoordinator: controlSessionCoordinator,
				toolRegistry:       controlToolRegistry,
				agentJobs:          controlAgentJobs,
				sessionRouter:      controlSessionRouter,
				agentRegistry:      controlAgentRegistry,
				agentRuntime:       controlAgentRuntime,
				subagents:          controlSubagents,
				sessionTurns:       controlSessionTurns,
				ops:                controlOps,
				cronJobs:           controlCronJobs,
				execApprovals:      controlExecApprovals,
				wizards:            controlWizards,
				nodeInvocations:    controlNodeInvocations,
				sessionMemRuntime:  controlSessionMemoryRuntime,
			},
			relay: relayPolicyServices{
				acpPeers:      controlACPPeers,
				acpDispatcher: controlACPDispatcher,
				acpManager:    controlACPManager,
			},
			handlers: handlerServices{
				mcpOps:          controlMCPOps,
				pairingConfigMu: &controlPairingConfigMu,
			},
			runtimeConfig: controlRuntimeConfig,
		}
	}
	// controlServices is nil in unit tests that call handleControlRPCRequest
	// directly; guard the restart-channel bridge so gateway.restart.request is a
	// no-op ("restart scheduler unavailable") rather than a nil deref there.
	var restartChForDeps chan int
	if controlServices != nil {
		restartChForDeps = controlServices.restartCh
	}
	deps := controlRPCDeps{
		dmBus:             dmBus,
		controlBus:        controlBus,
		chatCancels:       chatCancels,
		steeringMailboxes: svc.session.steeringMailboxes,
		usageState:        usageState,
		logBuffer:         logBuffer,
		channelState:      channelState,
		docsRepo:          docsRepo,
		taskService:       svc.tasks.service,
		transcriptRepo:    transcriptRepo,
		chatReceipts:      svc.chatReceipts,
		chatSubmitBarrier: daemonChatSubmitTestBarrier,
		memoryIndex:       memoryIndex,
		memoryProjection:  controlMemoryProjection,
		memoryArchiveDir:  defaultSessionArchiveDir(),
		configState:       configState,
		tools:             tools,
		pluginMgr:         pluginMgr,
		pluginSurface:     controlPluginSurface,
		surfaceDispatch:   pluginMgr,
		startedAt:         startedAt,
		bootstrapPath:     svc.handlers.bootstrapPath,
		onboarding:        svc.handlers.onboarding,

		sessionStore:       svc.session.sessionStore,
		sessionCoordinator: svc.session.sessionCoordinator,
		mediaTranscriber:   svc.handlers.mediaTranscriber,
		toolRegistry:       svc.session.toolRegistry,
		agentJobs:          svc.session.agentJobs,
		sessionRouter:      svc.session.sessionRouter,
		agentRegistry:      svc.session.agentRegistry,
		agentRuntime:       svc.session.agentRuntime,

		sessionMemoryRuntime: svc.session.sessionMemRuntime,
		acpPeers:             svc.relay.acpPeers,
		acpDispatcher:        svc.relay.acpDispatcher,
		acpManager:           svc.relay.acpManager,
		acpFlowRegistry:      controlACPFlowRegistry,

		services: controlServices,

		ops:             svc.session.ops,
		cronJobs:        svc.session.cronJobs,
		execApprovals:   svc.session.execApprovals,
		wizards:         svc.session.wizards,
		contextEngine:   svc.session.contextEngine,
		mcpOps:          svc.handlers.mcpOps,
		mcpAuth:         svc.handlers.mcpAuth,
		nodeInvocations: svc.session.nodeInvocations,
		nodePending:     svc.session.nodePending,
		canvasHost:      svc.handlers.canvasHost,
		channels:        svc.relay.channels,
		channelAccounts: controlChannelAccounts,
		channelPairing:  controlChannelPairing,
		approvePairing: func(approvalCtx context.Context, req channels.PairingRequest) error {
			return applyChannelPairingAllow(approvalCtx, docsRepo, configState, req)
		},
		nostrHub:           svc.relay.hub,
		keyer:              svc.relay.keyer,
		secretResolver:     svc.handlers.secretsStore,
		terminalManager:    controlTerminalManager,
		attachGrants:       controlAttachGrants,
		worktrees:          controlWorktrees,
		boardStore:         controlBoardStore,
		boardNotices:       controlBoardNotices,
		mcpAppViews:        controlMcpAppViews,
		conversations:      controlConversations,
		questions:          controlQuestions,
		pluginApprovals:    controlPluginApprovals,
		userProfiles:       controlUserProfiles,
		permEngine:         controlPermEngine,
		restartCh:          restartChForDeps,
		suspendCoordinator: controlSuspendCoordinator,
		taskSuggestions:    controlTaskSuggestions,
		environments:       controlEnvironments,
		talkSessions:       controlTalkSessions,
		talkClients:        controlTalkClients,
		talkRouting:        controlTalkRouting,
		pluginRegistry:     svc.handlers.pluginRegistry,
	}
	if svc.handlers.hooksMgr != nil {
		deps.hooksMgr = svc.handlers.hooksMgr
		deps.hooksMgrFull = svc.handlers.hooksMgr
	}
	return newControlRPCHandler(deps).Handle(ctx, in)
}

func setControlWSEmitter(emitter gatewayws.EventEmitter) {
	if emitter == nil {
		emitter = gatewayws.NoopEmitter{}
	}
	if controlServices != nil {
		controlServices.emitterMu.Lock()
		controlServices.emitter = emitter
		controlServices.emitterMu.Unlock()
	}
	// Always update the package-level globals so tests (and the fallback svc
	// built in handleControlRPCRequest) see the emitter even when
	// controlServices has not been initialised yet.
	controlWsEmitterMu.Lock()
	controlWsEmitter = emitter
	controlWsEmitterMu.Unlock()
}

func emitControlWSEvent(event string, payload any) {
	controlServicesMu.RLock()
	svc := controlServices
	controlServicesMu.RUnlock()
	if svc != nil && svc.emitterMu != nil {
		svc.emitterMu.RLock()
		emitter := svc.emitter
		svc.emitterMu.RUnlock()
		if emitter != nil {
			emitter.Emit(event, payload)
			return
		}
	}
	// Fallback to package-level globals (used in tests).
	controlWsEmitterMu.RLock()
	emitter := controlWsEmitter
	controlWsEmitterMu.RUnlock()
	if emitter != nil {
		emitter.Emit(event, payload)
	}
}

// sendControlDM sends a DM via the active DM transport (NIP-17 or NIP-04).
// It is best-effort: errors are logged, not returned.
func sendControlDM(ctx context.Context, toPubKey, text string) {
	if controlServices == nil || controlServices.relay.dmBusMu == nil || controlServices.relay.dmBus == nil {
		return
	}
	controlServices.relay.dmBusMu.RLock()
	bus := *controlServices.relay.dmBus
	controlServices.relay.dmBusMu.RUnlock()
	if bus == nil {
		return
	}
	sendCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := bus.SendDM(sendCtx, toPubKey, text); err != nil {
		log.Printf("sendControlDM to=%s err=%v", toPubKey, err)
	}
}

func mapGatewayWSError(err error) *gatewayprotocol.ErrorShape {
	if err == nil {
		return nil
	}
	if errors.Is(err, chatsubmit.ErrConflict) {
		return gatewayprotocol.NewError(gatewayprotocol.ErrorCodeInvalidRequest, err.Error(), map[string]any{"reason": "client_message_id_conflict"})
	}
	var memoryError *memoryEditorError
	if errors.As(err, &memoryError) {
		if memoryError.code == "" {
			return gatewayprotocol.NewError(gatewayprotocol.ErrorCodeUnavailable, memoryError.message, nil)
		}
		return gatewayprotocol.NewError(gatewayprotocol.ErrorCodeInvalidRequest, memoryError.message, map[string]any{"code": memoryError.code})
	}
	var invalidMemory invalidMemoryRequest
	if errors.As(err, &invalidMemory) {
		return gatewayprotocol.NewError(gatewayprotocol.ErrorCodeInvalidRequest, invalidMemory.Error(), nil)
	}
	var conflict *methods.PreconditionConflictError
	if errors.As(err, &conflict) {
		return gatewayprotocol.NewError(gatewayprotocol.ErrorCodeInvalidRequest, err.Error(), map[string]any{
			"resource":         conflict.Resource,
			"expected_version": conflict.ExpectedVersion,
			"current_version":  conflict.CurrentVersion,
			"expected_event":   conflict.ExpectedEvent,
			"current_event":    conflict.CurrentEvent,
		})
	}
	if errors.Is(err, state.ErrNotFound) {
		return gatewayprotocol.NewError(gatewayprotocol.ErrorCodeInvalidRequest, "not found", nil)
	}
	msg := strings.TrimSpace(err.Error())
	lower := strings.ToLower(msg)
	if strings.HasPrefix(lower, "unknown method") || strings.Contains(lower, "unknown agent") || strings.Contains(lower, "not found") || strings.Contains(lower, "invalid") || strings.Contains(lower, "required") {
		return gatewayprotocol.NewError(gatewayprotocol.ErrorCodeInvalidRequest, msg, nil)
	}
	if strings.Contains(lower, "forbidden") || strings.Contains(lower, "unauthorized") || strings.Contains(lower, "not linked") {
		return gatewayprotocol.NewError(gatewayprotocol.ErrorCodeNotLinked, msg, nil)
	}
	return gatewayprotocol.NewError(gatewayprotocol.ErrorCodeUnavailable, msg, nil)
}
