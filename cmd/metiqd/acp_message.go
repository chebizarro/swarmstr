package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"time"

	acppkg "metiq/internal/acp"
	"metiq/internal/agent"
	"metiq/internal/gateway/methods"
	gatewayws "metiq/internal/gateway/ws"
	nostruntime "metiq/internal/nostr/runtime"
	"metiq/internal/store/state"
)

// handleACPMessage processes an incoming ACP control message from a registered peer.
// For task messages, it runs the agent and sends a result DM back to the sender.
func handleACPMessage(
	ctx context.Context,
	msg acppkg.Message,
	fromPubKey string,
	dm nostruntime.InboundDM,
	agentReg *agent.AgentRuntimeRegistry,
	sessRouter *agent.AgentSessionRouter,
	tools *agent.ToolRegistry,
	docsRepo *state.DocsRepository,
	transcriptRepo *state.TranscriptRepository,
) error {
	switch msg.ACPType {
	case "task":
		sendResult := func(resultMsg acppkg.Message) error {
			payload, marshalErr := json.Marshal(resultMsg)
			if marshalErr != nil {
				return fmt.Errorf("acp result marshal: %w", marshalErr)
			}
			replyTo := fromPubKey
			if msg.Payload != nil {
				if v, ok := msg.Payload["reply_to"].(string); ok && strings.TrimSpace(v) != "" {
					replyTo = strings.TrimSpace(v)
				}
			}
			if replyTo != "" && replyTo != fromPubKey {
				cfg := state.ConfigDoc{}
				if controlServices.runtimeConfig != nil {
					cfg = controlServices.runtimeConfig.Get()
				}
				bus, scheme, transportErr := resolveACPDMTransport(cfg, replyTo)
				if transportErr != nil {
					return fmt.Errorf("acp result send failed to=%s task_id=%s: %w", replyTo, msg.TaskID, transportErr)
				}
				if sendErr := sendACPDMWithTransport(ctx, bus, scheme, replyTo, string(payload)); sendErr != nil {
					return fmt.Errorf("acp result send failed to=%s task_id=%s: %w", replyTo, msg.TaskID, sendErr)
				}
				return nil
			}
			if sendErr := dm.Reply(ctx, string(payload)); sendErr != nil {
				return fmt.Errorf("acp result send failed to=%s task_id=%s: %w", replyTo, msg.TaskID, sendErr)
			}
			return nil
		}
		taskPayload, err := acppkg.DecodeTaskPayload(msg.Payload)
		if err != nil {
			return sendResult(acppkg.NewResult(msg.TaskID, "", acppkg.ResultPayload{Error: fmt.Sprintf("invalid task payload: %v", err)}))
		}
		instructions := strings.TrimSpace(taskPayload.Instructions)
		if instructions == "" {
			log.Printf("acp task from=%s task_id=%s: missing instructions", fromPubKey, msg.TaskID)
			return sendResult(acppkg.NewResult(msg.TaskID, "", acppkg.ResultPayload{Error: "instructions are required"}))
		}
		log.Printf("acp task from=%s task_id=%s instructions=%q", fromPubKey, msg.TaskID, instructions)
		mirroredChildTask := false
		if taskPayload.ParentContext != nil && controlServices != nil && controlServices.relay.acpDispatcher != nil {
			if _, err := controlServices.relay.acpDispatcher.RegisterTaskWithError(ctx, acppkg.TaskRecord{
				TaskID:              msg.TaskID,
				RequesterSessionKey: strings.TrimSpace(taskPayload.ParentContext.SessionID),
				Instructions:        instructions,
				Worker:              &acppkg.WorkerTaskMetadata{PubKey: fromPubKey},
			}); err == nil {
				mirroredChildTask = true
				controlServices.relay.acpDispatcher.MarkRunning(ctx, msg.TaskID)
				controlServices.relay.acpDispatcher.RecordProgress(ctx, msg.TaskID, "child turn started")
			} else {
				log.Printf("acp child task mirror register failed task_id=%s err=%v", msg.TaskID, err)
			}
		}

		// Route to the assigned agent for this peer, falling back to "main".
		agentID := ""
		if sessRouter != nil {
			agentID = sessRouter.Get(fromPubKey)
		}
		agentID = defaultAgentID(agentID)
		rt := agentReg.Get(agentID)

		sessionID := "acp:" + fromPubKey
		turnStartedAt := time.Now()
		cfg := state.ConfigDoc{}
		if controlServices.runtimeConfig != nil {
			cfg = controlServices.runtimeConfig.Get()
		}
		taskTimeout := 60 * time.Second
		if taskPayload.TimeoutMS > 0 {
			taskTimeout = time.Duration(taskPayload.TimeoutMS) * time.Millisecond
		}
		timeoutCtx, timeoutCancel := context.WithTimeout(ctx, taskTimeout)
		defer timeoutCancel()
		processCtx, processCancel := context.WithCancelCause(timeoutCtx)
		defer processCancel(nil)
		if controlServices != nil && controlServices.relay.acpDispatcher != nil {
			releaseExecution := controlServices.relay.acpDispatcher.BindExecution(msg.TaskID, fromPubKey, processCancel)
			defer releaseExecution()
		}
		var result agent.TurnResult
		var historyEntryIDs []string
		var workerTask state.TaskSpec
		var workerRun state.TaskRun
		var cleanupWorkerTask func()
		procErr := withExclusiveSessionTurn(processCtx, sessionID, taskTimeout, func() (err error) {
			scopeCtx := resolveMemoryScopeContext(processCtx, cfg, docsRepo, controlServices.session.sessionStore, sessionID, agentID, taskPayload.MemoryScope)
			persistSessionMemoryScope(controlServices.session.sessionStore, sessionID, agentID, scopeCtx.Scope)
			workerTask, workerRun, cleanupWorkerTask, err = beginACPWorkerTask(processCtx, docsRepo, sessionID, fromPubKey, agentID, msg.TaskID, taskPayload, turnStartedAt)
			if err != nil {
				return fmt.Errorf("acp worker task start: %w", err)
			}
			defer cleanupWorkerTask()
			defer func() {
				if r := recover(); r != nil {
					err = fmt.Errorf("acp worker panic: %v", r)
				}
			}()
			turnCtx := contextWithMemoryScope(processCtx, scopeCtx)
			turnCtx = contextWithACPTaskPayload(turnCtx, taskPayload)
			filteredRuntime, turnExecutor, turnTools := resolveAgentTurnToolSurface(
				turnCtx,
				cfg,
				docsRepo,
				sessionID,
				agentID,
				rt,
				tools,
				turnToolConstraints{ToolProfile: taskPayload.ToolProfile, EnabledTools: taskPayload.EnabledTools},
			)
			seedHistory := decodeACPConversationMessages(taskPayload.ContextMessages)
			historyEntryIDs = append(historyEntryIDs, persistACPContextHistory(processCtx, transcriptRepo, controlServices.session.contextEngine, sessionID, msg.TaskID, fromPubKey, taskPayload.ParentContext, seedHistory)...)
			prepared := buildAgentRunTurn(turnCtx, methods.AgentRequest{
				SessionID: sessionID,
				Message:   instructions,
			}, controlServices.session.memoryStore, scopeCtx, workspaceDirForAgent(cfg, agentID), controlServices.session.sessionStore)
			prepared.Turn.Tools = turnTools
			prepared.Turn.Executor = turnExecutor
			prepared.Turn.ToolEventSink = toolLifecyclePersistenceSink(controlServices.session.sessionStore, sessionID, toolLifecycleEmitter(runtimeEventEmitterFunc(emitControlWSEvent), agentID))
			prepared = applyPromptEnvelopeToPreparedTurn(prepared, turnPromptBuilderParams{Config: cfg, SessionID: sessionID, WorkingDir: sessionPromptWorkingDir(controlServices.session.sessionStore, sessionID), AgentID: agentID, Channel: "nostr", StaticSystemPrompt: prepared.Turn.StaticSystemPrompt, Context: prepared.Turn.Context, Tools: turnTools})
			prepared.Turn.TurnID = msg.TaskID
			if len(seedHistory) > 0 {
				mergedHistory := make([]agent.ConversationMessage, 0, len(prepared.Turn.History)+len(seedHistory))
				mergedHistory = append(mergedHistory, prepared.Turn.History...)
				mergedHistory = append(mergedHistory, seedHistory...)
				prepared.Turn.History = mergedHistory
			}
			result, err = filteredRuntime.ProcessTurn(turnCtx, prepared.Turn)
			if err != nil {
				if partial, ok := agent.PartialTurnResult(err); ok {
					historyEntryIDs = append(historyEntryIDs, persistACPTurnHistory(processCtx, transcriptRepo, controlServices.session.contextEngine, sessionID, msg.TaskID, fromPubKey, taskPayload.ParentContext, partial.HistoryDelta, turnResultMetadataPtr(result, err))...)
				}
				return err
			}
			if prepared.MemoryRecallSample != nil {
				prepared.MemoryRecallSample.TaskID = firstNonEmptyTrimmed(workerTask.TaskID, msg.TaskID)
				prepared.MemoryRecallSample.RunID = strings.TrimSpace(workerRun.RunID)
				prepared.MemoryRecallSample.GoalID = strings.TrimSpace(workerTask.GoalID)
			}
			commitMemoryRecallArtifacts(controlServices.session.sessionStore, sessionID, prepared.Turn.TurnID, prepared.MemoryRecallSample, prepared.SurfacedFileMemory)
			delta := result.HistoryDelta
			if len(delta) == 0 && strings.TrimSpace(result.Text) != "" {
				delta = []agent.ConversationMessage{{Role: "assistant", Content: strings.TrimSpace(result.Text)}}
			}
			historyEntryIDs = append(historyEntryIDs, persistACPTurnHistory(processCtx, transcriptRepo, controlServices.session.contextEngine, sessionID, msg.TaskID, fromPubKey, taskPayload.ParentContext, delta, turnResultMetadataPtr(result, nil))...)
			return err
		})
		if controlServices.session.sessionStore != nil && (result.Usage.InputTokens > 0 || result.Usage.OutputTokens > 0) {
			_ = controlServices.session.sessionStore.AddTokens(sessionID, result.Usage.InputTokens, result.Usage.OutputTokens, result.Usage.CacheReadTokens, result.Usage.CacheCreationTokens)
		}
		turnTelemetry := buildTurnTelemetry(msg.TaskID, turnStartedAt, time.Now(), result, procErr, false, "", "", "", false)
		turnTelemetry.Trace = agent.TraceContext{
			GoalID:       strings.TrimSpace(workerTask.GoalID),
			TaskID:       firstNonEmptyTrimmed(workerTask.TaskID, msg.TaskID),
			RunID:        strings.TrimSpace(workerRun.RunID),
			ParentTaskID: strings.TrimSpace(workerTask.ParentTaskID),
			ParentRunID:  strings.TrimSpace(workerRun.ParentRunID),
		}

		var parentContext *acppkg.ParentContext
		if taskPayload.ParentContext != nil {
			parentContext = &acppkg.ParentContext{
				SessionID: strings.TrimSpace(taskPayload.ParentContext.SessionID),
				AgentID:   strings.TrimSpace(taskPayload.ParentContext.AgentID),
			}
		}
		resultRef := state.TaskResultRef{Kind: "acp_result", ID: msg.TaskID}
		if len(historyEntryIDs) > 0 {
			resultRef = state.TaskResultRef{Kind: "transcript_entry", ID: historyEntryIDs[len(historyEntryIDs)-1]}
		}
		if controlServices.session.sessionStore != nil {
			if err := controlServices.session.sessionStore.RecordTurn(sessionID, state.TurnTelemetry{
				TurnID:         turnTelemetry.TurnID,
				TaskID:         firstNonEmptyTrimmed(workerTask.TaskID, msg.TaskID),
				RunID:          strings.TrimSpace(workerRun.RunID),
				ParentTaskID:   strings.TrimSpace(workerTask.ParentTaskID),
				ParentRunID:    strings.TrimSpace(workerRun.ParentRunID),
				StartedAtMS:    turnTelemetry.StartedAtMS,
				EndedAtMS:      turnTelemetry.EndedAtMS,
				DurationMS:     turnTelemetry.DurationMS,
				Outcome:        string(turnTelemetry.Outcome),
				StopReason:     string(turnTelemetry.StopReason),
				LoopBlocked:    turnTelemetry.LoopBlocked,
				Error:          turnTelemetry.Error,
				FallbackUsed:   turnTelemetry.FallbackUsed,
				FallbackFrom:   turnTelemetry.FallbackFrom,
				FallbackTo:     turnTelemetry.FallbackTo,
				FallbackReason: turnTelemetry.FallbackReason,
				InputTokens:    turnTelemetry.Usage.InputTokens,
				OutputTokens:   turnTelemetry.Usage.OutputTokens,
				Result:         resultRef,
			}); err != nil {
				log.Printf("session store turn telemetry failed session=%s: %v", sessionID, err)
			}
		}
		emitControlWSEvent(gatewayws.EventTurnResult, turnTelemetryPayload(agentID, sessionID, turnTelemetry))
		if strings.TrimSpace(workerTask.TaskID) != "" && strings.TrimSpace(workerRun.RunID) != "" {
			persistCtx, persistCancel := context.WithTimeout(context.Background(), 5*time.Second)
			if err := finishACPWorkerTaskDocs(persistCtx, docsRepo, sessionID, workerTask, workerRun, resultRef, turnResultMetadataPtr(result, procErr), procErr, historyEntryIDs); err != nil {
				log.Printf("acp worker task completion persist failed session=%s task_id=%s run_id=%s err=%v", sessionID, workerTask.TaskID, workerRun.RunID, err)
			}
			persistCancel()
		}
		worker := &acppkg.WorkerMetadata{
			TaskID:          firstNonEmptyTrimmed(workerTask.TaskID, msg.TaskID),
			RunID:           workerRun.RunID,
			SessionID:       sessionID,
			AgentID:         agentID,
			ParentTaskID:    workerTask.ParentTaskID,
			ParentRunID:     workerRun.ParentRunID,
			ParentContext:   parentContext,
			HistoryEntryIDs: cloneACPStringSlice(historyEntryIDs),
			Result:          resultRef,
			TurnResult:      turnResultMetadataPtr(result, procErr),
		}
		senderPubKey := ""
		if controlServices != nil && controlServices.relay.dmBusMu != nil {
			controlServices.relay.dmBusMu.RLock()
			if controlServices.relay.dmBus != nil && *controlServices.relay.dmBus != nil {
				senderPubKey = (*controlServices.relay.dmBus).PublicKey()
			}
			controlServices.relay.dmBusMu.RUnlock()
		}

		if mirroredChildTask && controlServices != nil && controlServices.relay.acpDispatcher != nil {
			mirrorResult := acppkg.TaskResult{
				TaskID:       msg.TaskID,
				Text:         result.Text,
				SenderPubKey: senderPubKey,
				Worker:       worker,
				TokensUsed:   int(result.Usage.InputTokens + result.Usage.OutputTokens),
				CompletedAt:  time.Now().Unix(),
			}
			if procErr != nil {
				mirrorResult.Error = procErr.Error()
			}
			controlServices.relay.acpDispatcher.Deliver(mirrorResult)
		}

		// Build and send result DM back to the sender.
		var resultMsg acppkg.Message
		if procErr != nil {
			resultMsg = acppkg.NewResult(msg.TaskID, senderPubKey, acppkg.ResultPayload{
				Error:       procErr.Error(),
				CompletedAt: time.Now().Unix(),
				Worker:      worker,
			})
		} else {
			resultMsg = acppkg.NewResult(msg.TaskID, senderPubKey, acppkg.ResultPayload{
				Text:        result.Text,
				TokensUsed:  int(result.Usage.InputTokens + result.Usage.OutputTokens),
				CompletedAt: time.Now().Unix(),
				Worker:      worker,
			})
		}

		return sendResult(resultMsg)

	case "cancel":
		cancelPayload, err := acppkg.DecodeCancelPayload(msg.Payload)
		if err != nil {
			return fmt.Errorf("acp cancel decode task_id=%s: %w", msg.TaskID, err)
		}
		if controlServices == nil || controlServices.relay.acpDispatcher == nil {
			return fmt.Errorf("acp cancel task_id=%s: dispatcher unavailable", msg.TaskID)
		}
		if !controlServices.relay.acpDispatcher.CancelExecution(msg.TaskID, fromPubKey, cancelPayload.Reason) {
			log.Printf("acp cancel ignored from=%s task_id=%s", fromPubKey, msg.TaskID)
			return nil
		}
		log.Printf("acp cancel accepted from=%s task_id=%s reason=%q", fromPubKey, msg.TaskID, cancelPayload.Reason)
		return nil

	case "result":
		// Incoming result from a peer for a previously dispatched task.
		taskID := msg.TaskID
		resultPayload, err := acppkg.DecodeResultPayload(msg.Payload)
		if err != nil {
			return fmt.Errorf("acp result decode task_id=%s: %w", taskID, err)
		}
		text := resultPayload.Text
		errStr := resultPayload.Error
		log.Printf("acp result from=%s task_id=%s ok=%v text=%q err=%q", fromPubKey, taskID, errStr == "", text, errStr)
		// Deliver to any waiting Dispatch() caller.
		if controlServices.relay.acpDispatcher != nil {
			controlServices.relay.acpDispatcher.Deliver(acppkg.TaskResult{
				TaskID:       taskID,
				Text:         text,
				Error:        errStr,
				SenderPubKey: strings.TrimSpace(msg.SenderPubKey),
				Worker:       cloneACPWorkerMetadata(resultPayload.Worker),
				TokensUsed:   resultPayload.TokensUsed,
				CompletedAt:  resultPayload.CompletedAt,
			})
		}
		return nil

	case "ping":
		// Liveness probe: respond with a pong.
		pingPayload, err := acppkg.DecodePingPayload(msg.Payload)
		if err != nil {
			return fmt.Errorf("acp ping decode task_id=%s: %w", msg.TaskID, err)
		}
		pong := acppkg.NewPong(msg.TaskID, "", acppkg.PongPayload{Nonce: pingPayload.Nonce})
		payload, _ := json.Marshal(pong)
		if sendErr := dm.Reply(ctx, string(payload)); sendErr != nil {
			log.Printf("acp pong send failed to=%s err=%v", fromPubKey, sendErr)
		}
		return nil

	case "pong":
		pongPayload, err := acppkg.DecodePongPayload(msg.Payload)
		if err != nil {
			return fmt.Errorf("acp pong decode task_id=%s: %w", msg.TaskID, err)
		}
		log.Printf("acp pong from=%s task_id=%s nonce=%q", fromPubKey, msg.TaskID, pongPayload.Nonce)
		if controlServices.relay.acpDispatcher != nil {
			controlServices.relay.acpDispatcher.Deliver(acppkg.TaskResult{
				TaskID:       msg.TaskID,
				Text:         "pong",
				SenderPubKey: strings.TrimSpace(msg.SenderPubKey),
				CompletedAt:  time.Now().Unix(),
			})
		}
		return nil

	default:
		log.Printf("acp unknown message type=%q from=%s", msg.ACPType, fromPubKey)
		return nil
	}
}
