package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"metiq/internal/config"
	"metiq/internal/gateway/methods"
	gatewayws "metiq/internal/gateway/ws"
	nostruntime "metiq/internal/nostr/runtime"
	"metiq/internal/policy"
	securitypkg "metiq/internal/security"
	"metiq/internal/store/state"
)

var runtimeConfigCommitMu sync.Mutex

type configMutationCommitRequest struct {
	BaseHash             string
	RestartDelayMS       int
	ExpectedVersion      int
	ExpectedVersionSet   bool
	ExpectedEvent        string
	SkipIfUnchanged      bool
	CheckBaseBeforeBuild bool
	DeferRestart         bool
	BuildNext            func(current state.ConfigDoc) (state.ConfigDoc, error)
	PrepareNext          func(current, next state.ConfigDoc) (state.ConfigDoc, error)
}

type configMutationCommitResult struct {
	Current        state.ConfigDoc
	Next           state.ConfigDoc
	RuntimeApplied bool
	RestartPending bool
}

func commitRuntimeConfigMutation(ctx context.Context, docsRepo *state.DocsRepository, configState *runtimeConfigStore, req configMutationCommitRequest) (configMutationCommitResult, error) {
	if docsRepo == nil {
		return configMutationCommitResult{}, fmt.Errorf("config repository is not configured")
	}
	if configState == nil {
		return configMutationCommitResult{}, fmt.Errorf("runtime config state is not configured")
	}
	if req.BuildNext == nil {
		return configMutationCommitResult{}, fmt.Errorf("config mutation builder is not configured")
	}

	result, err := commitRuntimeConfigMutationLocked(ctx, docsRepo, configState, req)
	if err != nil {
		return configMutationCommitResult{}, err
	}
	if req.DeferRestart {
		result.RestartPending = policy.ConfigChangedNeedsRestart(result.Current, result.Next)
	} else {
		result.RestartPending = scheduleRestartIfNeeded(result.Current, result.Next, req.RestartDelayMS)
	}
	return result, nil
}

func commitRuntimeConfigMutationLocked(ctx context.Context, docsRepo *state.DocsRepository, configState *runtimeConfigStore, req configMutationCommitRequest) (configMutationCommitResult, error) {
	runtimeConfigCommitMu.Lock()
	defer runtimeConfigCommitMu.Unlock()

	if configState.authority != nil {
		if err := configState.authority.checkDisk(); err != nil {
			return configMutationCommitResult{}, err
		}
	}
	current := policy.NormalizeConfig(configState.Get())
	if req.ExpectedVersionSet || strings.TrimSpace(req.ExpectedEvent) != "" {
		if err := checkConfigMutationPreconditions(ctx, docsRepo, configState, req); err != nil {
			return configMutationCommitResult{}, err
		}
	}

	if req.CheckBaseBeforeBuild {
		if err := methods.CheckDesktopConfigBase(current, req.BaseHash); err != nil {
			return configMutationCommitResult{}, err
		}
	}
	next, err := req.BuildNext(current)
	if err != nil {
		return configMutationCommitResult{}, err
	}
	if !req.CheckBaseBeforeBuild {
		if err := methods.CheckBaseHash(current, req.BaseHash); err != nil {
			return configMutationCommitResult{}, err
		}
	}
	next = policy.NormalizeConfig(next)
	if req.PrepareNext != nil {
		next, err = req.PrepareNext(current, next)
		if err != nil {
			return configMutationCommitResult{}, err
		}
		next = policy.NormalizeConfig(next)
	}
	if err := policy.ValidateConfig(next); err != nil {
		return configMutationCommitResult{}, err
	}
	if err := config.EnforceManagedSettings(current, next); err != nil {
		return configMutationCommitResult{}, err
	}
	if err := validateRoleConfig(next, configState.roleRecoveryPath); err != nil {
		return configMutationCommitResult{}, err
	}
	if req.SkipIfUnchanged && current.Hash() == next.Hash() {
		return configMutationCommitResult{Current: current, Next: next}, nil
	}
	if _, err := commitConfigRevisionLocked(ctx, docsRepo, configState, next); err != nil {
		return configMutationCommitResult{}, err
	}

	result := configMutationCommitResult{Current: current, Next: next}
	if configState.Get().Hash() != next.Hash() {
		configState.Set(next)
		result.RuntimeApplied = true
	}
	return result, nil
}

// Some domain operations prepare a config snapshot while doing external work.
// Serialize their final write with full config edits and reject stale snapshots
// rather than letting them restore an earlier authorization policy.
func commitPreparedRuntimeConfig(ctx context.Context, repo *state.DocsRepository, store *runtimeConfigStore, baseHash string, next state.ConfigDoc) (config.Projection, error) {
	runtimeConfigCommitMu.Lock()
	defer runtimeConfigCommitMu.Unlock()
	if store.authority != nil {
		if err := store.authority.checkDisk(); err != nil {
			return config.Projection{}, err
		}
	}
	if err := methods.CheckBaseHash(store.Get(), baseHash); err != nil {
		return config.Projection{}, err
	}
	if err := validateRoleConfig(next, store.roleRecoveryPath); err != nil {
		return config.Projection{}, err
	}
	if err := config.EnforceManagedSettings(store.Get(), next); err != nil {
		return config.Projection{}, err
	}
	if store.authority != nil && store.Get().Hash() == policy.NormalizeConfig(next).Hash() {
		return store.authority.current, nil
	}
	projected, err := commitConfigRevisionLocked(ctx, repo, store, next)
	if err != nil {
		return config.Projection{}, err
	}
	store.Set(next)
	return projected, nil
}

func commitConfigRevisionLocked(ctx context.Context, repo *state.DocsRepository, store *runtimeConfigStore, next state.ConfigDoc) (config.Projection, error) {
	if store.authority != nil {
		next = policy.NormalizeConfig(config.ApplyManagedSettings(next, store.managed))
		return store.authority.commit(next)
	}
	// Repositories injected by in-process fixtures have no daemon config file.
	event, err := repo.PutConfig(ctx, next)
	if err != nil {
		return config.Projection{}, err
	}
	return config.Projection{Hash: next.Hash(), State: configAccepted, EventID: event.ID}, nil
}

func checkConfigMutationPreconditions(ctx context.Context, docsRepo *state.DocsRepository, store *runtimeConfigStore, req configMutationCommitRequest) error {
	expectedEvent := strings.TrimSpace(req.ExpectedEvent)
	if store.authority != nil {
		current, projection := store.Get(), store.authority.current
		conflict := &methods.PreconditionConflictError{Resource: "config", ExpectedVersion: req.ExpectedVersion, CurrentVersion: current.Version, ExpectedEvent: expectedEvent}
		if projection.State == configAccepted && projection.Hash == current.Hash() {
			conflict.CurrentEvent = projection.EventID
		} else if expectedEvent != "" {
			conflict.Reason = "config projection " + projection.State + "; re-read and retry"
			return conflict
		}
		if req.ExpectedVersionSet && (req.ExpectedVersion == 0 || req.ExpectedVersion != current.Version) || expectedEvent != "" && expectedEvent != conflict.CurrentEvent {
			return conflict
		}
		return nil
	}
	current, evt, err := docsRepo.GetConfigWithEvent(ctx)
	if err != nil {
		if errors.Is(err, state.ErrNotFound) {
			if req.ExpectedVersionSet && req.ExpectedVersion == 0 && expectedEvent == "" {
				return nil
			}
			return &methods.PreconditionConflictError{
				Resource:        "config",
				ExpectedVersion: req.ExpectedVersion,
				CurrentVersion:  0,
				ExpectedEvent:   expectedEvent,
			}
		}
		return err
	}
	if req.ExpectedVersionSet {
		if req.ExpectedVersion == 0 || current.Version != req.ExpectedVersion {
			return &methods.PreconditionConflictError{
				Resource:        "config",
				ExpectedVersion: req.ExpectedVersion,
				CurrentVersion:  current.Version,
				ExpectedEvent:   expectedEvent,
				CurrentEvent:    evt.ID,
			}
		}
	}
	if expectedEvent != "" && evt.ID != expectedEvent {
		return &methods.PreconditionConflictError{
			Resource:        "config",
			ExpectedVersion: req.ExpectedVersion,
			CurrentVersion:  current.Version,
			ExpectedEvent:   expectedEvent,
			CurrentEvent:    evt.ID,
		}
	}
	return nil
}

func publishConfigUpdated(emitter gatewayws.EventEmitter) {
	emitter.Emit(gatewayws.EventConfigUpdated, gatewayws.ConfigUpdatedPayload{TS: time.Now().UnixMilli()})
}

func reloadRuntimeConfigFile(ctx context.Context, path string, docsRepo *state.DocsRepository, configState *runtimeConfigStore, validate func(state.ConfigDoc) (state.ConfigDoc, error)) error {
	runtimeConfigCommitMu.Lock()
	defer runtimeConfigCommitMu.Unlock()
	raw, observed, err := readConfigDisk(path)
	if err != nil {
		return err
	}
	doc, metadata, err := config.ParseConfigRevision(raw, path)
	if err != nil {
		return err
	}

	doc, err = validate(doc)
	if err != nil {
		return err
	}
	if err := validateRoleConfig(doc, configState.roleRecoveryPath); err != nil {
		return err
	}
	doc = policy.NormalizeConfig(config.ApplyManagedSettings(doc, configState.managed))
	unchanged := configState.Get().Hash() == doc.Hash()
	if authority := configState.authority; authority != nil {
		if unchanged && authority.active && observed == authority.disk {
			return nil
		}
		previous := authority.disk
		authority.disk = observed
		// An unrelated external change in formatting alone is not a commit
		// when the same generation survived the editor's save.
		if unchanged && authority.active && metadata.Revision == authority.current.Revision {
			return nil
		}
		if _, err := commitConfigRevisionLocked(ctx, docsRepo, configState, doc); err != nil {
			authority.disk = previous
			return err
		}
	} else {
		if unchanged {
			return nil
		}
		if _, err := commitConfigRevisionLocked(ctx, docsRepo, configState, doc); err != nil {
			return err
		}
	}
	if unchanged {
		return nil
	}

	// Share the Set hook (including config.updated) with RPC mutations.
	configState.Set(doc)
	return nil
}

func (h controlRPCHandler) handleConfigRPC(ctx context.Context, in nostruntime.ControlRPCInbound, method string, cfg state.ConfigDoc) (nostruntime.ControlRPCResult, bool, error) {
	dmBus := h.deps.dmBus
	controlBus := h.deps.controlBus
	docsRepo := h.deps.docsRepo
	configState := h.deps.configState

	_ = dmBus
	_ = controlBus
	switch method {
	case methods.MethodConfigDesktopPatch:
		// Do not inherit the legacy synthetic-dispatch auth fallback. The
		// WebSocket descriptor additionally requires operator.admin.
		if !in.Internal && !in.Authenticated {
			return nostruntime.ControlRPCResult{}, true, fmt.Errorf("forbidden: authenticated control admin required")
		}
		req, err := methods.DecodeConfigDesktopPatchParams(in.Params)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		commit, err := commitRuntimeConfigMutation(ctx, docsRepo, configState, configMutationCommitRequest{
			BaseHash: req.BaseHash, CheckBaseBeforeBuild: true, SkipIfUnchanged: true, DeferRestart: req.Restart == "defer",
			BuildNext: func(current state.ConfigDoc) (state.ConfigDoc, error) {
				return methods.ApplyDesktopConfigChanges(current, req.Changes)
			},
		})
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		return nostruntime.ControlRPCResult{Result: methods.ConfigDesktopPatchResult{
			OK: true, Hash: commit.Next.Hash(), RestartPending: commit.RestartPending,
		}}, true, nil
	case methods.MethodConfigDesktopSchema, methods.MethodConfigDesktopGet:
		if !in.Authenticated && !in.Internal {
			return nostruntime.ControlRPCResult{}, true, fmt.Errorf("forbidden: authenticated operator required")
		}
		if _, err := methods.DecodeConfigDesktopReadParams(in.Params); err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		if method == methods.MethodConfigDesktopSchema {
			return nostruntime.ControlRPCResult{Result: methods.ProjectDesktopConfigSchema(cfg)}, true, nil
		}
		return nostruntime.ControlRPCResult{Result: methods.ProjectDesktopConfig(cfg)}, true, nil
	case methods.MethodConfigGet:
		return nostruntime.ControlRPCResult{Result: runtimeConfigSnapshot(configState, cfg)}, true, nil
	case methods.MethodRelayPolicyGet:
		dmRelays := []string{}
		controlRelays := []string{}
		if dmBus != nil {
			dmRelays = dmBus.Relays()
		}
		if controlBus != nil {
			controlRelays = controlBus.Relays()
		}
		return nostruntime.ControlRPCResult{Result: methods.RelayPolicyResponse{
			ReadRelays:           append([]string{}, cfg.Relays.Read...),
			WriteRelays:          append([]string{}, cfg.Relays.Write...),
			RuntimeDMRelays:      dmRelays,
			RuntimeControlRelays: controlRelays,
		}}, true, nil
	case methods.MethodListGet:
		req, err := methods.DecodeListGetParams(in.Params)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		req, err = req.Normalize()
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		list, err := docsRepo.GetList(ctx, req.Name)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		return nostruntime.ControlRPCResult{Result: list}, true, nil
	case methods.MethodListPut:
		req, err := methods.DecodeListPutParams(in.Params)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		req, err = req.Normalize()
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		if req.ExpectedVersionSet || req.ExpectedEvent != "" {
			current, evt, err := docsRepo.GetListWithEvent(ctx, req.Name)
			if err != nil {
				if errors.Is(err, state.ErrNotFound) {
					if req.ExpectedVersionSet && req.ExpectedVersion == 0 && req.ExpectedEvent == "" {
						goto controlListPreconditionsSatisfied
					}
					return nostruntime.ControlRPCResult{}, true, &methods.PreconditionConflictError{
						Resource:        "list:" + req.Name,
						ExpectedVersion: req.ExpectedVersion,
						CurrentVersion:  0,
						ExpectedEvent:   req.ExpectedEvent,
					}
				}
				return nostruntime.ControlRPCResult{}, true, err
			}
			if req.ExpectedVersionSet {
				if req.ExpectedVersion == 0 {
					return nostruntime.ControlRPCResult{}, true, &methods.PreconditionConflictError{
						Resource:        "list:" + req.Name,
						ExpectedVersion: req.ExpectedVersion,
						CurrentVersion:  current.Version,
						ExpectedEvent:   req.ExpectedEvent,
						CurrentEvent:    evt.ID,
					}
				} else if current.Version != req.ExpectedVersion {
					return nostruntime.ControlRPCResult{}, true, &methods.PreconditionConflictError{
						Resource:        "list:" + req.Name,
						ExpectedVersion: req.ExpectedVersion,
						CurrentVersion:  current.Version,
						ExpectedEvent:   req.ExpectedEvent,
						CurrentEvent:    evt.ID,
					}
				}
			}
			if req.ExpectedEvent != "" && evt.ID != req.ExpectedEvent {
				return nostruntime.ControlRPCResult{}, true, &methods.PreconditionConflictError{
					Resource:        "list:" + req.Name,
					ExpectedVersion: req.ExpectedVersion,
					CurrentVersion:  current.Version,
					ExpectedEvent:   req.ExpectedEvent,
					CurrentEvent:    evt.ID,
				}
			}
		}
	controlListPreconditionsSatisfied:
		newVersion := 1
		if req.ExpectedVersionSet && req.ExpectedVersion > 0 {
			newVersion = req.ExpectedVersion + 1
		}
		if _, err := docsRepo.PutList(ctx, req.Name, state.ListDoc{Version: newVersion, Name: req.Name, Items: req.Items}); err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		return nostruntime.ControlRPCResult{Result: map[string]any{"ok": true}}, true, nil
	case methods.MethodConfigPut:
		req, err := methods.DecodeConfigPutParams(in.Params)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		req, err = req.Normalize()
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		commit, err := commitRuntimeConfigMutation(ctx, docsRepo, configState, configMutationCommitRequest{
			BaseHash:           req.BaseHash,
			ExpectedVersion:    req.ExpectedVersion,
			ExpectedVersionSet: req.ExpectedVersionSet,
			ExpectedEvent:      req.ExpectedEvent,
			BuildNext: func(current state.ConfigDoc) (state.ConfigDoc, error) {
				return req.Config, nil
			},
			PrepareNext: func(_ state.ConfigDoc, next state.ConfigDoc) (state.ConfigDoc, error) {
				next.Version = 1
				return advanceConditionalConfigVersion(req, next), nil
			},
		})
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		return nostruntime.ControlRPCResult{Result: map[string]any{"ok": true, "hash": commit.Next.Hash(), "restart_pending": commit.RestartPending}}, true, nil
	case methods.MethodConfigSet:
		req, err := methods.DecodeConfigSetParams(in.Params)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		req, err = req.Normalize()
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		commit, err := commitRuntimeConfigMutation(ctx, docsRepo, configState, configMutationCommitRequest{
			BaseHash: req.BaseHash,
			BuildNext: func(current state.ConfigDoc) (state.ConfigDoc, error) {
				return methods.ApplyConfigSet(current, req.Key, req.Value)
			},
		})
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		return nostruntime.ControlRPCResult{Result: map[string]any{"ok": true, "hash": commit.Next.Hash(), "restart_pending": commit.RestartPending}}, true, nil
	case methods.MethodConfigApply:
		req, err := methods.DecodeConfigApplyParams(in.Params)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		req, err = req.Normalize()
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		commit, err := commitRuntimeConfigMutation(ctx, docsRepo, configState, configMutationCommitRequest{
			BaseHash:       req.BaseHash,
			RestartDelayMS: req.RestartDelayMS,
			BuildNext: func(current state.ConfigDoc) (state.ConfigDoc, error) {
				return req.Config, nil
			},
		})
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		return nostruntime.ControlRPCResult{Result: map[string]any{"ok": true, "hash": commit.Next.Hash(), "restart_pending": commit.RestartPending}}, true, nil
	case methods.MethodConfigPatch:
		req, err := methods.DecodeConfigPatchParams(in.Params)
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		req, err = req.Normalize()
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		commit, err := commitRuntimeConfigMutation(ctx, docsRepo, configState, configMutationCommitRequest{
			BaseHash:       req.BaseHash,
			RestartDelayMS: req.RestartDelayMS,
			BuildNext: func(current state.ConfigDoc) (state.ConfigDoc, error) {
				return methods.ApplyConfigPatch(current, req.Patch)
			},
		})
		if err != nil {
			return nostruntime.ControlRPCResult{}, true, err
		}
		return nostruntime.ControlRPCResult{Result: map[string]any{"ok": true, "hash": commit.Next.Hash(), "restart_pending": commit.RestartPending}}, true, nil
	case methods.MethodConfigSchema:
		return nostruntime.ControlRPCResult{Result: methods.ConfigSchema(cfg)}, true, nil
	case methods.MethodConfigSchemaLookup:
		// Look up a schema property by dot-notation path (e.g. "agents.model").
		// Returns the full schema when path is empty.
		path := ""
		if in.Params != nil {
			var p struct {
				Path  string `json:"path"`
				Field string `json:"field"`
			}
			if err := json.Unmarshal(in.Params, &p); err == nil {
				path = strings.TrimSpace(p.Path)
				if path == "" {
					path = strings.TrimSpace(p.Field)
				}
			}
		}
		full := methods.ConfigSchema(cfg)
		if path == "" {
			return nostruntime.ControlRPCResult{Result: full}, true, nil
		}
		// Walk the schema map by dot-separated segments.
		var cur any = full
		for _, seg := range strings.Split(path, ".") {
			m, ok := cur.(map[string]any)
			if !ok {
				cur = nil
				break
			}
			if v, found := m[seg]; found {
				cur = v
			} else if props, hasProps := m["properties"].(map[string]any); hasProps {
				cur = props[seg]
			} else {
				cur = nil
				break
			}
		}
		if cur == nil {
			return nostruntime.ControlRPCResult{}, true, fmt.Errorf("schema path %q not found", path)
		}
		return nostruntime.ControlRPCResult{Result: cur}, true, nil
	case methods.MethodSecurityAudit:
		// Run security posture checks and return findings.
		report := securitypkg.Audit(securitypkg.AuditOptions{
			BootstrapPath: h.deps.bootstrapPath,
			ConfigDoc:     &cfg,
		})
		return nostruntime.ControlRPCResult{Result: map[string]any{
			"findings": report.Findings,
			"critical": report.Critical,
			"warn":     report.Warn,
			"info":     report.Info,
		}}, true, nil

		// ── ACP (Agent Control Protocol) ────────────────────────────────────────
	default:
		return nostruntime.ControlRPCResult{}, false, nil
	}
}

func runtimeConfigSnapshot(configState *runtimeConfigStore, cfg state.ConfigDoc) map[string]any {
	runtimeConfigCommitMu.Lock()
	defer runtimeConfigCommitMu.Unlock()
	if configState != nil {
		cfg = configState.Get()
	}
	result := map[string]any{
		"config":    config.Redact(cfg),
		"hash":      cfg.Hash(),
		"base_hash": cfg.Hash(),
	}
	if configState != nil && configState.authority != nil {
		projection := configState.authority.current
		result["revision"] = projection.Revision
		result["projection"] = projection.State
		if projection.EventID != "" {
			result["projected_event_id"] = projection.EventID
		}
	}
	return result
}

func advanceConditionalConfigVersion(req methods.ConfigPutRequest, next state.ConfigDoc) state.ConfigDoc {
	if req.ExpectedVersionSet {
		next.Version = req.ExpectedVersion + 1
	}
	return next
}
