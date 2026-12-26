package main

import (
	"context"
	"log"
	"slices"
	"sync"
	"sync/atomic"

	"fiatjaf.com/nostr"
	"metiq/internal/config"
	"metiq/internal/gateway/methods"
	"metiq/internal/gateway/protocol"
	"metiq/internal/gateway/ws"
	"metiq/internal/memory"
	"metiq/internal/nostr/nip46"
	"metiq/internal/store/state"
	"metiq/internal/workspace"
)

type memorySyncService struct {
	mu     sync.RWMutex
	status methods.MemorySyncStatus
	worker *memorySyncWorker
	detach func()
	cancel context.CancelFunc
	done   chan struct{}
}

func startDaemonMemorySync(ctx context.Context, store memory.Store, boot config.BootstrapConfig, signer nostr.Keyer, agent nostr.PubKey, owner nostr.PubKey, configState *runtimeConfigStore, ids *memory.WorkspaceIdentities) *memorySyncService {
	ctx, cancel := context.WithCancel(ctx)
	s := &memorySyncService{cancel: cancel, done: make(chan struct{}), status: methods.MemorySyncStatus{KeyHolder: "none", Relays: []methods.MemorySyncRelayStatus{}, Reason: "disabled"}}
	doc, changed := configState.pairingSnapshot()
	s.refresh(ctx, store, boot, signer, agent, owner, ids, doc)
	go func() {
		defer close(s.done)
		defer s.stopWorker()
		for {
			select {
			case <-ctx.Done():
				return
			case <-changed:
				doc, changed = configState.pairingSnapshot()
				s.refresh(ctx, store, boot, signer, agent, owner, ids, doc)
			}
		}
	}()
	return s
}

func (s *memorySyncService) close() { s.cancel(); <-s.done }

func (s *memorySyncService) stopWorker() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stopWorkerLocked()
}
func (s *memorySyncService) stopWorkerLocked() {
	if s.detach != nil {
		s.detach()
		s.detach = nil
	}
	if s.worker != nil {
		s.worker.close()
		s.worker = nil
	}
}

func (s *memorySyncService) refresh(ctx context.Context, store memory.Store, boot config.BootstrapConfig, signer nostr.Keyer, agent, owner nostr.PubKey, ids *memory.WorkspaceIdentities, doc state.ConfigDoc) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cfg, err := config.MemoryGraphSyncFromConfig(doc)
	health := config.MemoryGraphRelayHealth{Reason: "invalid_config"}
	if err == nil {
		health, err = cfg.Resolve(doc.Relays.Write)
	}
	offline := func(reason string) {
		s.stopWorkerLocked()
		s.status = methods.MemorySyncStatus{Agent: agent.Hex(), Owner: owner.Hex(), KeyHolder: "none", Relays: []methods.MemorySyncRelayStatus{}, Reason: reason}
		if reason != "disabled" {
			log.Printf("memory sync: %s", reason)
		}
	}
	if err != nil {
		offline("invalid_config")
		return
	}
	if !health.Enabled {
		offline(health.Reason)
		return
	}
	if owner == (nostr.PubKey{}) {
		offline("sole_resident_required")
		return
	}
	if cfg.KeyHolder != "" {
		offline("named_key_holder_unavailable")
		return
	}
	profile, ok := resolveAgentConfigByID(doc, "main")
	if !ok {
		if len(doc.Agents) == 0 {
			profile = state.AgentConfig{ID: "main", Name: "main"}
		} else if len(doc.Agents) == 1 {
			profile = doc.Agents[0]
		} else {
			offline("agent_binding_required")
			return
		}
	}
	if s.worker != nil {
		w := s.worker
		current := make([]string, 0, len(w.status.Relays))
		w.mu.Lock()
		for _, r := range w.status.Relays {
			current = append(current, r.URL)
		}
		w.mu.Unlock()
		if slices.Equal(current, health.Relays) && w.codec.LocalAgentID == profile.ID && slices.Equal(w.codec.ConfiguredWorkspaces, workspace.ConfiguredMemoryWorkspaces(doc)) {
			if w.remote != nil {
				w.mu.Lock()
				w.profile, w.profileDirty = profile, true
				w.mu.Unlock()
				w.signerWork()
			} else if err := w.codec.RefreshSyncCore(ctx, profile); err != nil {
				log.Printf("memory sync: refresh core: %v", err)
			} else {
				w.committed()
			}
			w.mu.Lock()
			w.status.Reason = health.Reason
			w.mu.Unlock()
			return
		}
	}
	// Stop sending to the previous set, but retain the transaction hook
	// until the authority has installed the replacement under its write lock.
	if s.worker != nil {
		s.worker.close()
		s.worker = nil
	}
	previousDetach := s.detach
	var holder memory.MemoryKeyHolder
	client, remote := signer.(*nip46.Client)
	if remote {
		holder = &remoteMemoryKey{client: client, recovery: client.RequestRecovery()}
	} else {
		holder, err = config.ResolveLocalMemoryKeyHolder(boot, agent)
		if err != nil {
			offline("local_key_holder_unavailable")
			return
		}
	}
	c := &memory.MemorySyncCodec{Space: memory.MemorySpace{Agent: agent, Owner: owner}, Keys: holder, RemoteKeyHolder: remote, LocalAgentID: profile.ID, Workspaces: ids, ConfiguredWorkspaces: workspace.ConfiguredMemoryWorkspaces(doc)}
	var currentWorker atomic.Pointer[memorySyncWorker]
	replica, detach, err := memory.EnableGraphSyncPublishing(ctx, store, c, func() {
		if w := currentWorker.Load(); w != nil {
			if w.remote != nil {
				w.signerWork()
			} else {
				w.committed()
			}
		}
	})
	if err != nil {
		offline("authority_unavailable")
		return
	}
	if !remote {
		if err := c.RefreshSyncCore(ctx, profile); err != nil {
			log.Printf("memory sync: initialize core: %v", err)
		}
	}
	started, err := startMemorySync(ctx, c, replica, health.Relays, health.Reason)
	if err != nil {
		detach()
		offline("worker_unavailable")
		return
	}
	currentWorker.Store(started)
	// Cover the narrow interval before the publisher could signal this worker.
	if remote {
		started.mu.Lock()
		started.profile, started.profileDirty = profile, true
		started.mu.Unlock()
		started.signerWork()
	} else {
		started.committed()
	}
	s.worker, s.detach = started, detach
	if previousDetach != nil {
		previousDetach()
	}
}

func memorySyncGateway(s *memorySyncService, enabled bool, next ws.RequestHandler) ws.RequestHandler {
	return func(ctx context.Context, req protocol.RequestFrame) (any, *protocol.ErrorShape) {
		if !methods.IsMemorySyncMethod(req.Method) {
			result, shape := next(ctx, req)
			if enabled && shape == nil && req.Method == methods.MethodSupportedMethods {
				if names, ok := result.([]string); ok {
					names = methods.WithMemorySyncMethods(slices.Clone(names))
					slices.Sort(names)
					return names, nil
				}
			}
			return result, shape
		}
		unavailable := func() (any, *protocol.ErrorShape) {
			return nil, protocol.NewError(protocol.ErrorCodeUnavailable, "memory sync unavailable", nil)
		}
		p, err := authenticatedGatewayOperator(ctx)
		if err != nil {
			return nil, protocol.NewError(protocol.ErrorCodeInvalidRequest, "authenticated operator required", nil)
		}
		if req.Method == methods.MethodMemorySyncRetry && !slices.Contains(p.Scopes, protocol.MethodScopeOperatorAdmin) {
			return nil, protocol.NewError(protocol.ErrorCodeInvalidRequest, "memory sync retry requires admin", map[string]any{"code": "MEMORY_FORBIDDEN"})
		}
		input, err := methods.DecodeMemorySyncParams(req.Method, req.Params)
		if err != nil {
			return nil, protocol.NewError(protocol.ErrorCodeInvalidRequest, err.Error(), nil)
		}
		s.mu.RLock()
		defer s.mu.RUnlock()
		if req.Method == methods.MethodMemorySyncStatus {
			if s.worker == nil {
				return s.status, nil
			}
			out, err := s.worker.snapshot(ctx)
			if err != nil {
				return unavailable()
			}
			return out, nil
		}
		if s.worker == nil {
			return unavailable()
		}
		count, err := s.worker.retryTransient(input.Relay)
		if err != nil {
			return nil, protocol.NewError(protocol.ErrorCodeInvalidRequest, err.Error(), nil)
		}
		return map[string]int{"relays": count}, nil
	}
}
