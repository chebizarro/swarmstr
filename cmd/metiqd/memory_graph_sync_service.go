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
	"metiq/internal/nostr/nipae"
	"metiq/internal/store/state"
	"metiq/internal/workspace"
)

type memorySyncService struct {
	mu          sync.RWMutex
	status      methods.MemorySyncStatus
	worker      *memorySyncWorker
	detach      func()
	cancel      context.CancelFunc
	done        chan struct{}
	pairing     *memoryPairing
	namedClient *nip46.Client
	workerKey   string
}

func startDaemonMemorySync(ctx context.Context, store memory.Store, boot config.BootstrapConfig, signer nostr.Keyer, agent nostr.PubKey, owner nostr.PubKey, configState *runtimeConfigStore, ids *memory.WorkspaceIdentities, pairing ...*memoryPairing) *memorySyncService {
	ctx, cancel := context.WithCancel(ctx)
	s := &memorySyncService{cancel: cancel, done: make(chan struct{}), status: methods.MemorySyncStatus{KeyHolder: "none", Relays: []methods.MemorySyncRelayStatus{}, Reason: "disabled"}}
	if len(pairing) != 0 && pairing[0] != nil {
		p := pairing[0]
		_, p.defaultRemote = signer.(*nip46.Client)
		p.ctx, p.service, p.state, p.replica, p.boot, p.owner, p.defaultAgent = ctx, s, configState, memory.MemorySyncReplica(store), boot, owner, agent
		s.pairing = p
	}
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

func (s *memorySyncService) close() {
	s.cancel()
	if s.pairing != nil {
		s.pairing.close()
	}
	<-s.done
}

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
	if s.namedClient != nil {
		s.namedClient.Close()
		s.namedClient = nil
	}
	s.workerKey = ""
}

func (s *memorySyncService) refresh(ctx context.Context, store memory.Store, boot config.BootstrapConfig, signer nostr.Keyer, agent, owner nostr.PubKey, ids *memory.WorkspaceIdentities, doc state.ConfigDoc) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cfg, err := config.MemoryGraphSyncFromConfig(doc)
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
	if !cfg.Enabled {
		offline("disabled")
		return
	}
	if owner == nostr.ZeroPK {
		offline("sole_resident_required")
		return
	}
	write := doc.Relays.Write
	var named memoryNamedKey
	if cfg.KeyHolder != "" {
		named, err = s.pairing.key(ctx, cfg.KeyHolder)
		if err != nil {
			offline("named_key_holder_unavailable")
			return
		}
		defer clear(named.Secret[:])
		if named.Agent != agent {
			write = named.MemoryRelays
		}
		agent = named.Agent
	}
	health, err := cfg.Resolve(write)
	if err != nil {
		offline("invalid_config")
		return
	}
	if !health.Enabled {
		offline(health.Reason)
		return
	}
	profile, ok := memorySyncProfile(doc)
	if !ok {
		offline("agent_binding_required")
		return
	}
	if s.worker != nil {
		w := s.worker
		current := make([]string, 0, len(w.status.Relays))
		w.mu.Lock()
		for _, r := range w.status.Relays {
			current = append(current, r.URL)
		}
		w.mu.Unlock()
		if s.workerKey == cfg.KeyHolder && w.codec.Space.Agent == agent && slices.Equal(current, health.Relays) && w.codec.LocalAgentID == profile.ID && slices.Equal(w.codec.ConfiguredWorkspaces, workspace.ConfiguredMemoryWorkspaces(doc)) {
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
	if cfg.KeyHolder != s.workerKey && s.namedClient != nil {
		s.namedClient.Close()
		s.namedClient = nil
	}
	if cfg.KeyHolder != "" {
		remote = named.remote()
		if remote {
			if s.namedClient == nil {
				s.namedClient, err = named.open(ctx)
			}
			if err != nil {
				offline("named_key_holder_unavailable")
				return
			}
			client = s.namedClient
		} else {
			holder = nipae.NewLocalKeyHolder(named.Secret)
		}
	}
	if remote {
		holder = &remoteMemoryKey{client: client, recovery: client.RequestRecovery()}
	} else if holder == nil {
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
	s.worker, s.detach, s.workerKey = started, detach, cfg.KeyHolder
	if previousDetach != nil {
		previousDetach()
	}
}

func memorySyncProfile(doc state.ConfigDoc) (state.AgentConfig, bool) {
	if profile, ok := resolveAgentConfigByID(doc, "main"); ok {
		return profile, true
	}
	switch len(doc.Agents) {
	case 0:
		return state.AgentConfig{ID: "main", Name: "main"}, true
	case 1:
		return doc.Agents[0], true
	default:
		return state.AgentConfig{}, false
	}
}

func memorySyncGateway(s *memorySyncService, enabled bool, next ws.RequestHandler) ws.RequestHandler {
	pairingAdvertised := s.pairing.ready()
	return func(ctx context.Context, req protocol.RequestFrame) (any, *protocol.ErrorShape) {
		if methods.IsMemoryPairingMethod(req.Method) {
			return s.pairing.handle(ctx, req.Method, req.Params)
		}
		if !methods.IsMemorySyncMethod(req.Method) {
			result, shape := next(ctx, req)
			if shape == nil && req.Method == methods.MethodSupportedMethods {
				if names, ok := result.([]string); ok {
					names = slices.Clone(names)
					if enabled {
						names = methods.WithMemorySyncMethods(names)
					}
					if pairingAdvertised {
						names = methods.WithMemoryPairingMethods(names)
					}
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
