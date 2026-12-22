package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"metiq/internal/admin"
	"metiq/internal/agent"
	"metiq/internal/gateway/methods"
	"metiq/internal/memory"
	nostruntime "metiq/internal/nostr/runtime"
	pluginmanager "metiq/internal/plugins/manager"
	"metiq/internal/store/state"
)

func adminControlMutationCaller(ctx context.Context, fallback string) string {
	if caller := admin.CallerPubKeyFromContext(ctx); caller != "" {
		return caller
	}
	return strings.TrimSpace(fallback)
}

func dispatchAdminDelegatedControlCall(
	ctx context.Context,
	fromPubKey string,
	method string,
	params json.RawMessage,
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
) (any, int, error) {
	res, err := handleControlRPCRequest(ctx, nostruntime.ControlRPCInbound{
		FromPubKey:    fromPubKey,
		Method:        method,
		Params:        params,
		Authenticated: true,
	}, dmBus, controlBus, chatCancels, usageState, logBuffer, channelState, docsRepo, transcriptRepo, memoryIndex, configState, tools, pluginMgr, startedAt)
	if err != nil {
		return nil, controlAdminMethodStatus(err), err
	}
	return res.Result, http.StatusOK, nil
}

func dispatchAdminControlConfigMutation(
	ctx context.Context,
	fromPubKey string,
	method string,
	params any,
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
) (map[string]any, int, error) {
	raw, err := json.Marshal(params)
	if err != nil {
		return nil, http.StatusBadRequest, err
	}
	res, err := handleControlRPCRequest(ctx, nostruntime.ControlRPCInbound{
		FromPubKey:    fromPubKey,
		Method:        method,
		Params:        raw,
		Authenticated: true,
	}, dmBus, controlBus, chatCancels, usageState, logBuffer, channelState, docsRepo, transcriptRepo, memoryIndex, configState, tools, pluginMgr, startedAt)
	if err != nil {
		return nil, controlConfigMutationStatus(err), err
	}
	out, ok := res.Result.(map[string]any)
	if ok {
		return out, http.StatusOK, nil
	}
	encoded, err := json.Marshal(res.Result)
	if err != nil {
		return nil, http.StatusInternalServerError, fmt.Errorf("marshal %s admin parity result: %w", method, err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		return nil, http.StatusInternalServerError, fmt.Errorf("decode %s admin parity result: %w", method, err)
	}
	return decoded, http.StatusOK, nil
}

func controlAdminMethodStatus(err error) int {
	if err == nil {
		return http.StatusOK
	}
	if errors.Is(err, state.ErrNotFound) {
		return http.StatusNotFound
	}
	if errors.Is(err, methods.ErrConfigConflict) {
		return http.StatusConflict
	}
	var precondition *methods.PreconditionConflictError
	if errors.As(err, &precondition) {
		return http.StatusConflict
	}
	return http.StatusBadRequest
}

func controlConfigMutationStatus(err error) int {
	if err == nil {
		return http.StatusOK
	}
	if errors.Is(err, methods.ErrConfigConflict) {
		return http.StatusConflict
	}
	var precondition *methods.PreconditionConflictError
	if errors.As(err, &precondition) {
		return http.StatusConflict
	}
	return http.StatusBadRequest
}
