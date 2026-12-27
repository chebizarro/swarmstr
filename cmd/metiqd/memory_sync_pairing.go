package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"fiatjaf.com/nostr"
	cascadia "git.sharegap.net/cascadia/cascadia-go"
	"github.com/google/uuid"
	"metiq/internal/config"
	"metiq/internal/gateway/methods"
	"metiq/internal/gateway/protocol"
	"metiq/internal/gateway/ws"
	"metiq/internal/memory"
	"metiq/internal/nostr/nip46"
	"metiq/internal/nostr/nipab"
	"metiq/internal/nostr/nipae"
	"metiq/internal/secrets"
	"metiq/internal/store/state"
)

const (
	memoryPairingNamespace = "memory-sync-key-holders"
	// This is an interactive invitation lifetime, not completion of signer
	// work or relay history. Established signer work retains MG6.8 recovery.
	memoryConnectInviteLifetime = 2 * time.Minute
	memoryLogoutCourtesy        = 5 * time.Second
)

var (
	errMemoryPairBusy        = errors.New("a memory pairing operation is already active")
	errMemoryPairSpace       = errors.New("device already holds a different memory space")
	errMemoryPairHolder      = errors.New("disconnect the existing memory key holder first")
	errMemoryPairLocal       = errors.New("pairing source requires a local memory key")
	errMemoryPairRelays      = &methods.MemoryPairingParamError{Field: "relays"}
	errMemoryPairUnavailable = errors.New("memory pairing unavailable")
	errMemoryPairKeyMissing  = errors.New("memory key holder not found")
)

type memoryNamedKey struct {
	// Secret is the local agent key or the NIP-46 transport client key.
	Secret       nostr.SecretKey `json:"secret"`
	Agent        nostr.PubKey    `json:"agent"`
	Owner        nostr.PubKey    `json:"owner"`
	Signer       *nostr.PubKey   `json:"signer,omitempty"`
	RPCRelays    []string        `json:"rpcRelays,omitempty"`
	MemoryRelays []string        `json:"memoryRelays,omitempty"`
}

func (k memoryNamedKey) remote() bool { return k.Signer != nil }

func (k memoryNamedKey) open(ctx context.Context) (*nip46.Client, error) {
	return nip46.NewClient(ctx, nip46.ClientOptions{ClientKey: k.Secret, RemoteSigner: *k.Signer, VerifiedUser: k.Agent, Relays: k.RPCRelays})
}

type memoryPairing struct {
	ctx                 context.Context
	vault               secrets.OpaqueJSONNamespace
	commit              func(context.Context, func(state.ConfigDoc) (state.ConfigDoc, error)) error
	state               *runtimeConfigStore
	service             *memorySyncService
	replica             memory.SyncReplicaStore
	defaultAgent, owner nostr.PubKey
	boot                config.BootstrapConfig
	defaultRemote       bool
	mu                  sync.Mutex
	active              *memoryPairOperation
	closed              bool
	wg                  sync.WaitGroup
}

type memoryPairOperation struct {
	id, kind, conn string
	relays         []string
	ctx            context.Context
	cancel         context.CancelFunc
	stop           func() bool
	emit           func(methods.MemorySyncPairingEvent) bool
	confirm        chan memoryPairConfirm
}
type memoryPairConfirm struct {
	matches    bool
	passphrase string
	reply      chan memoryPairConfirmResult
}
type memoryPairConfirmResult struct {
	state string
	err   error
}

func (p *memoryPairing) begin(ctx context.Context, kind string, relays []string) (*memoryPairOperation, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.ctx.Err() != nil || ctx.Err() != nil {
		return nil, errMemoryPairUnavailable
	}
	if p.active != nil {
		return nil, errMemoryPairBusy
	}
	life, cancel := context.WithCancel(p.ctx)
	conn, _ := ws.ConnectionIDFromContext(ctx)
	op := &memoryPairOperation{conn: conn, id: uuid.NewString(), kind: kind, relays: relays, ctx: life, cancel: cancel,
		emit: ws.MemoryPairingEmitter(ctx), confirm: make(chan memoryPairConfirm)}
	op.stop = context.AfterFunc(ctx, cancel)
	p.active = op
	p.wg.Add(1)
	return op, nil
}
func (p *memoryPairing) finish(op *memoryPairOperation) {
	op.stop()
	op.cancel()
	p.retire(op)
	p.wg.Done()
}

// A connection may submit its next operation as soon as it sees a terminal
// event. Release the single active slot before making that event visible.
func (p *memoryPairing) retire(op *memoryPairOperation) {
	p.mu.Lock()
	if p.active == op {
		p.active = nil
	}
	p.mu.Unlock()
}
func (p *memoryPairing) terminal(op *memoryPairOperation, state, reason string, ignored uint64) {
	p.retire(op)
	op.event(state, "", "", reason, ignored)
}
func (p *memoryPairing) close() {
	p.mu.Lock()
	p.closed = true
	if p.active != nil {
		p.active.cancel()
	}
	p.mu.Unlock()
	p.wg.Wait()
}
func (op *memoryPairOperation) event(state, code, authURL, reason string, ignored uint64) {
	if op.emit != nil && op.ctx.Err() == nil && !op.emit(methods.MemorySyncPairingEvent{
		ID: op.id, Kind: op.kind, State: state, Relays: op.relays, Code: code, AuthURL: authURL, Reason: reason, IgnoredOffers: ignored,
	}) {
		op.cancel()
	}
}

func (p *memoryPairing) ready() bool {
	if p == nil || p.vault == nil || p.commit == nil || p.replica == nil || p.owner == nostr.ZeroPK {
		return false
	}
	doc := p.state.Get()
	_, err := config.MemoryGraphSyncFromConfig(doc)
	_, profile := memorySyncProfile(doc)
	return err == nil && profile
}
func (p *memoryPairing) key(ctx context.Context, name string) (memoryNamedKey, error) {
	var k memoryNamedKey
	if p == nil || p.vault == nil {
		return k, errMemoryPairUnavailable
	}
	found, err := p.vault.Get(ctx, name, &k)
	if err == nil && !found {
		return memoryNamedKey{}, errMemoryPairKeyMissing
	}
	if err != nil || k.Owner != p.owner || k.Agent == nostr.ZeroPK || k.Secret == (nostr.SecretKey{}) ||
		(!k.remote() && k.Secret.Public() != k.Agent) || (k.remote() && len(k.RPCRelays) == 0) {
		return memoryNamedKey{}, errMemoryPairUnavailable
	}
	return k, nil
}

func memoryPairChooseRelays(request []string, cfg config.MemoryGraphSyncConfig, replication []string) ([]string, error) {
	if request != nil {
		return slices.Clone(request), nil
	}
	if cfg.PairingRelays != nil {
		return slices.Clone(cfg.PairingRelays), nil
	}
	if len(replication) == 0 {
		return nil, errMemoryPairRelays
	}
	return slices.Clone(replication[:min(3, len(replication))]), nil
}

func setMemoryPairConfig(doc state.ConfigDoc, enabled bool, key string, replication []string) state.ConfigDoc {
	doc.Extra = maps.Clone(doc.Extra)
	if doc.Extra == nil {
		doc.Extra = map[string]any{}
	}
	m, _ := doc.Extra["memory"].(map[string]any)
	m = maps.Clone(m)
	if m == nil {
		m = map[string]any{}
	}
	old, _ := m["graph_sync"].(map[string]any)
	next := maps.Clone(old)
	if next == nil {
		next = map[string]any{}
	}
	next["enabled"] = enabled
	if key == "" {
		delete(next, "key_holder")
	} else {
		next["key_holder"] = key
	}
	if replication != nil {
		next["relays"] = slices.Clone(replication)
	}
	m["graph_sync"] = next
	doc.Extra["memory"] = m
	return doc
}

func (p *memoryPairing) checkSpace(ctx context.Context, cfg config.MemoryGraphSyncConfig, agent nostr.PubKey) error {
	if cfg.KeyHolder != "" {
		k, err := p.key(ctx, cfg.KeyHolder)
		if err != nil {
			return err
		}
		if k.Agent != agent {
			return errMemoryPairSpace
		}
		return errMemoryPairHolder
	}
	if cfg.Enabled && agent != p.defaultAgent {
		return errMemoryPairSpace
	}
	spaces, err := memory.MemorySyncSpaces(ctx, p.replica)
	if err != nil {
		return errMemoryPairUnavailable
	}
	for _, s := range spaces {
		if s.Agent != agent || s.Owner != p.owner {
			return errMemoryPairSpace
		}
	}
	return nil
}

func (p *memoryPairing) install(ctx context.Context, key memoryNamedKey, relays []string) error {
	name := "memory-" + uuid.NewString()
	if err := p.vault.Put(ctx, name, key); err != nil {
		_ = p.vault.Delete(context.WithoutCancel(ctx), name)
		return errMemoryPairUnavailable
	}
	err := p.commit(ctx, func(doc state.ConfigDoc) (state.ConfigDoc, error) {
		if ctx.Err() != nil {
			return doc, ctx.Err()
		}
		cfg, err := config.MemoryGraphSyncFromConfig(doc)
		if err != nil {
			return doc, errMemoryPairUnavailable
		}
		if err := p.checkSpace(ctx, cfg, key.Agent); err != nil {
			return doc, err
		}
		return setMemoryPairConfig(doc, true, name, relays), nil
	})
	if err != nil {
		_ = p.vault.Delete(context.WithoutCancel(ctx), name)
	}
	return err
}

func memoryPairReason(err error) string {
	switch {
	case errors.Is(err, errMemoryPairSpace):
		return "different_memory_space"
	case errors.Is(err, errMemoryPairHolder):
		return "existing_key_holder"
	case errors.Is(err, errMemoryPairLocal):
		return "local_key_required"
	case errors.Is(err, nipab.ErrUnknown):
		return "transfer_outcome_unknown_check_target"
	case errors.Is(err, nipab.ErrMismatch):
		return "codes_do_not_match"
	case errors.Is(err, nipab.ErrTimeout):
		return "pairing_expired"
	case errors.Is(err, nipab.ErrRejected):
		return "key_import_rejected"
	case errors.Is(err, nipab.ErrDenied):
		return "pairing_denied"
	case errors.Is(err, nipab.ErrTransport):
		return "ceremony_relay_unavailable"
	case errors.Is(err, context.DeadlineExceeded):
		return "signer_invitation_expired"
	default:
		return "ceremony_failed"
	}
}

func (p *memoryPairing) connect(ctx context.Context, req methods.MemoryPairingRequest, cfg config.MemoryGraphSyncConfig, replication []string) (any, error) {
	key := nostr.Generate()
	meta := nip46.ClientMetadata{Name: req.Label}
	if meta.Name == "" {
		meta.Name = "Metiq memory sync"
	}
	perms, err := nip46.ParsePermissions(fmt.Sprintf("sign_event:%d,sign_event:%d,sign_event:%d,sign_event:%d,%s,%s,%s:%s",
		cascadia.NIPAE_AGENT_ENGRAM, cascadia.NIP78_APP_DATA_REGULAR, nostr.KindDeletion, nostr.KindClientAuthentication,
		nip46.MethodNIP44Encrypt, nip46.MethodNIP44Decrypt, nip46.MethodNIP44Derive, nipae.DerivationLabel))
	if err != nil {
		return nil, errMemoryPairUnavailable
	}
	var relays []string
	var uri string
	if req.SignerURI != "" {
		token, err := nip46.ParseBunkerURL(req.SignerURI)
		if err != nil || !safeMemoryCeremonyRelays(token.Relays) {
			return nil, &methods.MemoryPairingParamError{Field: "signerUri"}
		}
		relays = token.Relays
	} else {
		relays, err = memoryPairChooseRelays(req.Relays, cfg, replication)
		if err != nil {
			return nil, err
		}
		uri, _, err = nip46.GenerateNostrConnectURL(key, relays, perms, meta)
		if err != nil {
			return nil, errMemoryPairRelays
		}
	}
	op, err := p.begin(ctx, "connect", relays)
	if err != nil {
		return nil, err
	}
	ready := make(chan struct{})
	go func() {
		defer p.finish(op)
		defer clear(key[:])
		handshake, cancel := context.WithTimeout(op.ctx, memoryConnectInviteLifetime)
		defer cancel()
		var cli *nip46.Client
		onAuth := func(raw string) {
			parsed, err := url.Parse(raw)
			if err == nil && parsed.Hostname() != "" && parsed.User == nil && (parsed.Scheme == "https" || parsed.Scheme == "http") {
				op.event("authorize", "", raw, "", 0)
			}
		}
		onReady := func() { op.event("waiting", "", "", "", 0); close(ready) }
		if req.SignerURI != "" {
			onReady()
			cli, err = nip46.ConnectBunker(handshake, key, req.SignerURI, nil, perms, meta, onAuth)
		} else {
			cli, err = nip46.AcceptNostrConnectReady(handshake, key, uri, nil, onAuth, onReady)
		}
		if err != nil {
			reason := "signer_connection_failed"
			if errors.Is(handshake.Err(), context.DeadlineExceeded) {
				reason = "signer_invitation_expired"
			}
			p.terminal(op, "failed", reason, 0)
			op.cancel()
			return
		}
		installed := false
		defer func() {
			if installed {
				cli.Close()
				return
			}
			// No local key reference remains with which to revoke this grant.
			// Try the NIP-46 courtesy logout even if the invitation expired.
			cleanup, stop := context.WithTimeout(context.WithoutCancel(op.ctx), memoryLogoutCourtesy)
			defer stop()
			_ = cli.Logout(cleanup)
		}()
		agent, err := cli.GetPublicKey(handshake)
		if err != nil {
			p.terminal(op, "failed", "signer_identity_unavailable", 0)
			return
		}
		if err = p.checkSpace(handshake, cfg, agent); err == nil {
			var discovered []string
			if cfg.Relays == nil {
				discovered, err = p.replicationRelays(handshake, agent)
			} else if len(cfg.Relays) == 0 {
				err = errMemoryPairRelays
			}
			if err == nil {
				remote := cli.RemoteSignerPubKey()
				err = p.install(handshake, memoryNamedKey{Secret: key, Agent: agent, Owner: p.owner, Signer: &remote, RPCRelays: cli.Relays(), MemoryRelays: discovered}, nil)
			}
		}
		if err != nil {
			p.terminal(op, "failed", memoryPairReason(err), 0)
			return
		}
		installed = true
		p.terminal(op, "complete", "", 0)
	}()
	select {
	case <-ready:
		return methods.MemorySyncConnectResult{ConnectID: op.id, URI: uri, Relays: relays}, nil
	case <-op.ctx.Done():
		select {
		case <-ready:
			return methods.MemorySyncConnectResult{ConnectID: op.id, URI: uri, Relays: relays}, nil
		default:
			return nil, errMemoryPairUnavailable
		}
	}
}

func safeMemoryCeremonyRelays(relays []string) bool {
	// Invitation and bunker handoff URLs may use ws only for loopback.
	cfg := config.MemoryGraphSyncConfig{Relays: relays}
	health, err := cfg.Resolve(nil)
	return len(relays) > 0 && err == nil && len(health.Relays) > 0
}

// A separate NIP-65 backfill uses configured discovery routes, never the
// invitation relay list. The owner's local replication override takes priority.
func (p *memoryPairing) replicationRelays(ctx context.Context, agent nostr.PubKey) ([]string, error) {
	doc := p.state.Get()
	if agent == p.defaultAgent {
		health, err := (config.MemoryGraphSyncConfig{}).Resolve(doc.Relays.Write)
		if err != nil || len(health.Relays) == 0 {
			return nil, errMemoryPairRelays
		}
		return health.Relays, nil
	}
	return discoverMemoryAgentRelays(ctx, agent, append(slices.Clone(doc.Relays.Read), doc.Relays.Write...))
}

func (p *memoryPairing) pair(ctx context.Context, req methods.MemoryPairingRequest, cfg config.MemoryGraphSyncConfig, replication []string, source bool) (any, error) {
	var relays []string
	var key memoryNamedKey
	var err error
	if source {
		if cfg.KeyHolder != "" {
			key, err = p.key(ctx, cfg.KeyHolder)
		} else {
			if p.defaultRemote {
				return nil, errMemoryPairLocal
			}
			key.Agent, key.Owner = p.defaultAgent, p.owner
			key.Secret, err = config.ResolveMemoryCopyKey(p.boot, p.defaultAgent)
		}
		defer clear(key.Secret[:])
		if err != nil || key.remote() {
			return nil, errMemoryPairLocal
		}
		relays, err = memoryPairChooseRelays(req.Relays, cfg, replication)
		if err != nil {
			return nil, err
		}
		if len(replication) == 0 {
			return nil, errMemoryPairRelays
		}
	} else {
		inv, err := nipab.ParseURI(req.URI)
		defer inv.Clear()
		if err != nil || !safeMemoryCeremonyRelays(inv.Relays) {
			return nil, &methods.MemoryPairingParamError{Field: "uri"}
		}
		relays = inv.Relays
	}

	op, err := p.begin(ctx, "pair", relays)
	if err != nil {
		return nil, err
	}
	transport := &memoryPairRelay{ctx: op.ctx}
	var actor *nipab.Session
	var uri string
	// Target passphrase is scoped to the serialized state machine and is only
	// assigned once the operator confirms. It never enters an event or a logger.
	var pass []byte
	if source {
		actor, uri, err = nipab.StartSource(op.ctx, transport, nipab.SystemClock{}, relays)
	} else {
		actor, err = nipab.StartTarget(op.ctx, transport, nipab.SystemClock{}, req.URI, func(importCtx context.Context, raw []byte) error {
			return p.importCopy(importCtx, raw, pass)
		})
	}
	if err != nil {
		p.finish(op)
		return nil, nipab.ErrTransport
	}
	var expires *time.Time
	if source {
		at := actor.Deadline()
		expires = &at
	}
	go p.runPair(op, actor, transport, source, key, req.Label, cfg.KeyHolder, replication, &pass)
	return methods.MemorySyncPairResult{PairingID: op.id, URI: uri, ExpiresAt: expires, Relays: relays}, nil
}

func (p *memoryPairing) runPair(op *memoryPairOperation, actor *nipab.Session, t *memoryPairRelay, source bool, key memoryNamedKey, label, keyName string, replication []string, pass *[]byte) {
	defer p.finish(op)
	defer clear(key.Secret[:])
	defer func() { clear(*pass); *pass = nil }()
	var previous nipab.Status
	for {
		status := actor.Status()
		if status.State != previous.State || status.Code != previous.Code || status.IgnoredOffers != previous.IgnoredOffers {
			state := string(status.State)
			var reason string
			if status.State == nipab.Failed || status.State == nipab.Unknown {
				state, reason = "failed", memoryPairReason(status.Err)
			}
			// Confirming consumes the displayed code; no new compare prompt is needed.
			if actor.Deadline().IsZero() {
				p.terminal(op, state, reason, status.IgnoredOffers)
			} else if status.State != nipab.Compare || status.Code != "" {
				op.event(state, status.Code, "", reason, status.IgnoredOffers)
			}
			previous = status
		}
		deadline := actor.Deadline()
		if deadline.IsZero() {
			return
		}
		timer := time.NewTimer(time.Until(deadline))
		select {
		case <-op.ctx.Done():
			_ = actor.Cancel(op.ctx)
		case <-timer.C:
			_ = actor.Expire(op.ctx)
		case event, ok := <-t.events:
			if !ok {
				actor.RelayFailed(errors.Join(nipab.ErrTransport, t.terminal))
			} else {
				_ = actor.Receive(op.ctx, event)
			}
		case input := <-op.confirm:
			var prepare nipab.PreparePayload
			var beforeTransfer func(context.Context) error
			if source {
				prepare = func(ctx context.Context) ([]byte, error) {
					return encodeMemoryCopy(ctx, key, replication, input.passphrase)
				}
				beforeTransfer = func(ctx context.Context) error {
					// Persist a disclosure before releasing encrypted key material. If the
					// acknowledgement is lost, the copy cannot safely be treated as absent.
					if err := p.commit(ctx, func(doc state.ConfigDoc) (state.ConfigDoc, error) {
						cfg, err := config.MemoryGraphSyncFromConfig(doc)
						if err != nil || cfg.KeyHolder != keyName {
							return doc, errMemoryPairHolder
						}
						return setMemoryPairConfig(doc, true, keyName, nil), nil
					}); err != nil {
						return err
					}
					return p.replica.RecordSyncDevice(ctx, memory.MemorySpace{Agent: key.Agent, Owner: key.Owner}, memory.SyncDevice{ID: op.id, Label: label, PairedAt: time.Now().UTC()})
				}
			} else if input.matches && *pass == nil {
				*pass = []byte(input.passphrase)
			}
			err := actor.ConfirmTransfer(op.ctx, input.matches, prepare, beforeTransfer)
			s := actor.Status()
			if !source && errors.Is(err, nipab.ErrState) && s.State == nipab.Compare {
				clear(*pass)
				*pass = nil
			}
			// Account for a committed target import even when the advisory ACK failed.
			result := string(s.State)
			if s.State == nipab.Unknown {
				result = "failed"
			}
			if !errors.Is(err, nipab.ErrState) {
				err = nil
			}
			input.reply <- memoryPairConfirmResult{state: result, err: err}
		}
		timer.Stop()
	}
}

func (p *memoryPairing) confirm(ctx context.Context, req methods.MemoryPairingRequest) (any, error) {
	conn, _ := ws.ConnectionIDFromContext(ctx)
	p.mu.Lock()
	op := p.active
	p.mu.Unlock()
	if op == nil || op.kind != "pair" || op.id != req.PairingID || op.conn != conn {
		return nil, nipab.ErrState
	}
	in := memoryPairConfirm{matches: req.Matches, passphrase: req.Passphrase, reply: make(chan memoryPairConfirmResult, 1)}
	select {
	case op.confirm <- in:
	case <-op.ctx.Done():
		return nil, nipab.ErrState
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	select {
	case v := <-in.reply:
		return methods.MemorySyncStateResult{State: v.state}, v.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (p *memoryPairing) devices(ctx context.Context) (any, error) {
	spaces, err := memory.MemorySyncSpaces(ctx, p.replica)
	if err != nil {
		return nil, errMemoryPairUnavailable
	}
	out := methods.MemorySyncDevicesResult{Devices: []methods.MemorySyncDevice{}}
	for _, s := range spaces {
		if s.Owner != p.owner {
			continue
		}
		copies, err := p.replica.SyncDevices(ctx, s)
		if err != nil {
			return nil, errMemoryPairUnavailable
		}
		for _, dev := range copies {
			out.Devices = append(out.Devices, methods.MemorySyncDevice{ID: dev.ID, Label: dev.Label, PairedAt: dev.PairedAt})
		}
	}
	slices.SortFunc(out.Devices, func(a, b methods.MemorySyncDevice) int { return strings.Compare(a.ID, b.ID) })
	return out, nil
}

func (p *memoryPairing) disconnect(ctx context.Context, cfg config.MemoryGraphSyncConfig) (any, error) {
	op, err := p.begin(ctx, "disconnect", nil)
	if err != nil {
		return nil, err
	}
	defer p.finish(op)
	var key memoryNamedKey
	if cfg.KeyHolder != "" {
		key, err = p.key(ctx, cfg.KeyHolder)
		defer clear(key.Secret[:])
		if err != nil && !errors.Is(err, errMemoryPairKeyMissing) {
			return nil, err
		}
	}
	if err := p.commit(ctx, func(doc state.ConfigDoc) (state.ConfigDoc, error) {
		current, err := config.MemoryGraphSyncFromConfig(doc)
		if err != nil || current.KeyHolder != cfg.KeyHolder {
			return doc, errMemoryPairHolder
		}
		return setMemoryPairConfig(doc, false, cfg.KeyHolder, nil), nil
	}); err != nil {
		return nil, err
	}
	p.service.stopWorker()
	// A default daemon signer is shared with other subsystems and is not a
	// memory-only credential. Disabling replication leaves that signer alone.
	if cfg.KeyHolder == "" {
		return methods.MemorySyncStateResult{State: "disconnected"}, nil
	}
	if key.remote() {
		cli, err := key.open(op.ctx)
		if err == nil {
			// Logout is advisory in NIP-46. Bound the courtesy attempt, not local
			// logout: this device must delete its client key even without an ACK.
			logoutCtx, cancel := context.WithTimeout(op.ctx, memoryLogoutCourtesy)
			err = cli.Logout(logoutCtx)
			cancel()
		}
		if err != nil {
			if err := p.forget(ctx, cfg.KeyHolder); err != nil {
				return nil, err
			}
			return methods.MemorySyncStateResult{State: "disconnected_logout_unconfirmed"}, nil
		}
	}
	if err := p.forget(ctx, cfg.KeyHolder); err != nil {
		return nil, err
	}
	return methods.MemorySyncStateResult{State: "disconnected"}, nil
}

func (p *memoryPairing) forget(ctx context.Context, name string) error {
	local := context.WithoutCancel(ctx)
	if err := p.vault.Delete(local, name); err != nil {
		return errMemoryPairUnavailable
	}
	return p.commit(local, func(doc state.ConfigDoc) (state.ConfigDoc, error) {
		cfg, err := config.MemoryGraphSyncFromConfig(doc)
		if err != nil || cfg.KeyHolder != name {
			return doc, errMemoryPairHolder
		}
		return setMemoryPairConfig(doc, false, "", nil), nil
	})
}

func (p *memoryPairing) handle(ctx context.Context, method string, raw json.RawMessage) (any, *protocol.ErrorShape) {
	failure := func(err error) (any, *protocol.ErrorShape) {
		var field *methods.MemoryPairingParamError
		if errors.As(err, &field) {
			return nil, protocol.NewError(protocol.ErrorCodeInvalidRequest, field.Error(), map[string]any{"code": "invalid_params", "field": field.Field})
		}
		for _, exposed := range []error{errMemoryPairBusy, errMemoryPairHolder, errMemoryPairLocal, nipab.ErrState, nipab.ErrTransport} {
			if errors.Is(err, exposed) {
				return nil, protocol.NewError(protocol.ErrorCodeUnavailable, exposed.Error(), nil)
			}
		}
		return nil, protocol.NewError(protocol.ErrorCodeUnavailable, errMemoryPairUnavailable.Error(), nil)
	}
	if !p.ready() || ws.MemoryPairingEmitter(ctx) == nil {
		return failure(errMemoryPairUnavailable)
	}
	principal, err := authenticatedGatewayOperator(ctx)
	if err != nil || !slices.Contains(principal.Scopes, protocol.MethodScopeOperatorAdmin) {
		return nil, protocol.NewError(protocol.ErrorCodeInvalidRequest, "memory pairing requires admin", map[string]any{"code": "MEMORY_FORBIDDEN"})
	}
	req, err := methods.DecodeMemoryPairingParams(method, raw)
	if err != nil {
		return failure(err)
	}
	doc := p.state.Get()
	cfg, err := config.MemoryGraphSyncFromConfig(doc)
	if err != nil {
		return failure(err)
	}
	write := doc.Relays.Write
	if cfg.KeyHolder != "" && cfg.Relays == nil {
		if k, err := p.key(ctx, cfg.KeyHolder); err == nil && k.Agent != p.defaultAgent {
			write = k.MemoryRelays
		}
	}
	health, err := cfg.Resolve(write)
	if err != nil {
		return failure(err)
	}
	var out any
	switch method {
	case methods.MethodMemorySyncConnectStart:
		out, err = p.connect(ctx, req, cfg, health.Relays)
	case methods.MethodMemorySyncPairStart, methods.MethodMemorySyncPairAccept:
		out, err = p.pair(ctx, req, cfg, health.Relays, method == methods.MethodMemorySyncPairStart)
	case methods.MethodMemorySyncPairConfirm:
		out, err = p.confirm(ctx, req)
	case methods.MethodMemorySyncDevicesList:
		out, err = p.devices(ctx)
	case methods.MethodMemorySyncDisconnect:
		out, err = p.disconnect(ctx, cfg)
	default:
		err = errMemoryPairUnavailable
	}
	if err != nil {
		return failure(err)
	}
	return out, nil
}
