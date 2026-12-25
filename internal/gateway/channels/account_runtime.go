package channels

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"metiq/internal/nostr/secure"
	"metiq/internal/plugins/sdk"
	"metiq/internal/secrets"
)

// AccountState is derived from the real extension handle lifecycle.
type AccountState string

const (
	AccountStopped  AccountState = "stopped"
	AccountStarting AccountState = "starting"
	AccountRunning  AccountState = "running"
	AccountStopping AccountState = "stopping"
	AccountFailed   AccountState = "failed"
)

// AccountSnapshot is the public, credential-free state of one account.
type AccountSnapshot struct {
	Channel            string       `json:"channel"`
	AccountID          string       `json:"account_id"`
	State              AccountState `json:"state"`
	Running            bool         `json:"running"`
	LastTransitionAtMS int64        `json:"last_transition_at_ms"`
	LastError          string       `json:"last_error,omitempty"`
}

// AccountConnection exposes an already-running account without transferring
// ownership of its handles.
type AccountConnection struct {
	Handle    Channel
	RawHandle sdk.ChannelHandle
}

type accountRuntimeEntry struct {
	mu               sync.Mutex
	snapshot         AccountSnapshot
	connection       AccountConnection
	providerHandle   sdk.ChannelHandle
	cancel           context.CancelFunc
	generation       uint64
	activeGeneration atomic.Uint64
}

// AccountLifecyclePlugin is an optional extension hook for providers whose
// account lifecycle needs more than the standard Connect/Close contract.
type AccountLifecyclePlugin interface {
	sdk.ChannelPlugin
	StartAccount(context.Context, string, map[string]any, func(sdk.InboundChannelMessage)) (sdk.ChannelHandle, error)
	StopAccount(context.Context, string, sdk.ChannelHandle) error
}

// AccountRuntimeOptions configure the daemon-owned account runtime.
type AccountRuntimeOptions struct {
	Context         context.Context
	OnMessage       func(sdk.InboundChannelMessage)
	OnStart         func(AccountSnapshot, AccountConnection)
	OnStop          func(AccountSnapshot)
	OnStatusChanged func()
	// Secrets resolves secret references in account config before connect and
	// backs the sdk.ChannelCredentialWriter installed on the connect ctx.
	Secrets *secrets.Store
}

// AccountRuntime owns real extension handles and serializes lifecycle changes
// per configured account. It does not persist synthetic desired-state flags.
type AccountRuntime struct {
	ctx             context.Context
	onMessage       func(sdk.InboundChannelMessage)
	onStart         func(AccountSnapshot, AccountConnection)
	onStop          func(AccountSnapshot)
	onStatusChanged func()
	secrets         *secrets.Store

	mu      sync.RWMutex
	entries map[string]*accountRuntimeEntry
}

func NewAccountRuntime(opts AccountRuntimeOptions) *AccountRuntime {
	ctx := opts.Context
	if ctx == nil {
		ctx = context.Background()
	}
	r := &AccountRuntime{ctx: ctx, onMessage: opts.OnMessage, onStart: opts.OnStart, onStop: opts.OnStop, onStatusChanged: opts.OnStatusChanged, secrets: opts.Secrets, entries: map[string]*accountRuntimeEntry{}}
	for _, account := range ConfiguredChannelAccounts() {
		if _, ok := GetChannelPlugin(account.Provider); !ok {
			continue
		}
		key := accountRuntimeKey(account.Provider, account.ID)
		r.entries[key] = &accountRuntimeEntry{snapshot: AccountSnapshot{Channel: account.Provider, AccountID: account.ID, State: AccountStopped, LastTransitionAtMS: time.Now().UnixMilli()}}
	}
	return r
}

func accountRuntimeKey(provider, accountID string) string {
	return normalizeChannelProvider(provider) + "\x00" + strings.TrimSpace(accountID)
}

func (r *AccountRuntime) entry(provider, accountID string) (*accountRuntimeEntry, ResolvedChannelAccount, error) {
	account, err := ResolveConfiguredChannelAccount(provider, accountID)
	if err != nil {
		return nil, ResolvedChannelAccount{}, err
	}
	key := accountRuntimeKey(account.Provider, account.ID)
	r.mu.Lock()
	entry := r.entries[key]
	if entry == nil {
		entry = &accountRuntimeEntry{snapshot: AccountSnapshot{Channel: account.Provider, AccountID: account.ID, State: AccountStopped, LastTransitionAtMS: time.Now().UnixMilli()}}
		r.entries[key] = entry
	}
	r.mu.Unlock()
	return entry, account, nil
}

// Start connects a configured account once. Repeated calls return the same
// running state without invoking the backend again.
func (r *AccountRuntime) Start(ctx context.Context, provider, accountID string) (AccountSnapshot, error) {
	entry, account, err := r.entry(provider, accountID)
	if err != nil {
		return AccountSnapshot{}, err
	}
	entry.mu.Lock()
	defer r.finishStatusMutation(entry, entry.snapshot)
	if entry.connection.Handle != nil {
		return entry.snapshot, nil
	}
	select {
	case <-r.ctx.Done():
		return entry.snapshot, fmt.Errorf("channel runtime is shutting down")
	default:
	}
	plugin, ok := GetChannelPlugin(account.Provider)
	if !ok {
		return entry.snapshot, fmt.Errorf("channel provider %q is not registered", account.Provider)
	}
	entry.snapshot.State = AccountStarting
	entry.snapshot.LastError = ""
	entry.snapshot.LastTransitionAtMS = time.Now().UnixMilli()
	fail := func(err error) (AccountSnapshot, error) {
		entry.snapshot.State = AccountFailed
		entry.snapshot.Running = false
		entry.snapshot.LastError = err.Error()
		entry.snapshot.LastTransitionAtMS = time.Now().UnixMilli()
		return entry.snapshot, err
	}
	connectCfg, storedFields, err := resolveAccountSecrets(ctx, r.secrets, account.Config)
	if err != nil {
		return fail(fmt.Errorf("channel %s/%s: %w", account.Provider, account.ID, err))
	}
	entry.generation++
	generation := entry.generation
	accountCtx, cancel := context.WithCancel(r.ctx)
	accountCtx = sdk.WithChannelCredentialWriter(accountCtx, accountCredentialWriter{
		store:     r.secrets,
		updatedBy: "channel:" + account.Provider + "/" + account.ID,
		stored:    storedFields,
	})
	onMessage := func(msg sdk.InboundChannelMessage) {
		if entry.activeGeneration.Load() == generation && r.onMessage != nil {
			r.onMessage(msg)
		}
	}
	connect := plugin.Connect
	if lifecycle, ok := plugin.(AccountLifecyclePlugin); ok {
		connect = lifecycle.StartAccount
	}
	var resolver secure.SecretResolver
	if r.secrets != nil {
		resolver = r.secrets
	}
	var providerHandle sdk.ChannelHandle
	handle, connectErr := secure.ConnectEncryptedChannel(accountCtx, account.ID, connectCfg, resolver,
		func(ctx context.Context, id string, cfg map[string]any, receive func(sdk.InboundChannelMessage)) (sdk.ChannelHandle, error) {
			var err error
			providerHandle, err = connect(ctx, id, cfg, receive)
			return providerHandle, err
		}, onMessage)
	if connectErr != nil {
		cancel()
		return fail(connectErr)
	}
	if handle == nil {
		cancel()
		entry.snapshot.State = AccountFailed
		entry.snapshot.LastError = "channel provider returned a nil handle"
		entry.snapshot.LastTransitionAtMS = time.Now().UnixMilli()
		return entry.snapshot, fmt.Errorf("channel provider %q returned a nil handle", account.Provider)
	}
	var capabilities sdk.ChannelCapabilities
	if cp, ok := plugin.(sdk.ChannelPluginWithCapabilities); ok {
		capabilities = cp.Capabilities()
		if err := sdk.ValidateChannelCapabilityContract(capabilities, providerHandle); err != nil {
			cancel()
			handle.Close()
			return fail(err)
		}
	}
	connection := AccountConnection{Handle: &ExtensionHandle{handle: handle, edits: capabilities.Edit}, RawHandle: handle}
	if _, encrypted := handle.(*secure.EncryptedHandle); encrypted {
		// Optional raw operations (edits, drafts, etc.) cannot bypass the envelope.
		connection = AccountConnection{Handle: &ExtensionHandle{handle: handle}}
	}
	entry.providerHandle = providerHandle
	entry.connection = connection
	entry.cancel = cancel
	entry.activeGeneration.Store(generation)
	entry.snapshot.State = AccountRunning
	entry.snapshot.Running = true
	entry.snapshot.LastError = ""
	entry.snapshot.LastTransitionAtMS = time.Now().UnixMilli()
	if r.onStart != nil {
		r.onStart(entry.snapshot, connection)
	}
	return entry.snapshot, nil
}

// Stop closes the real extension handle. Repeated calls are idempotent.
func (r *AccountRuntime) Stop(ctx context.Context, provider, accountID string) (AccountSnapshot, error) {
	entry, _, err := r.entry(provider, accountID)
	if err != nil {
		return AccountSnapshot{}, err
	}
	entry.mu.Lock()
	defer r.finishStatusMutation(entry, entry.snapshot)
	if entry.connection.Handle == nil {
		entry.snapshot.State = AccountStopped
		entry.snapshot.Running = false
		entry.snapshot.LastError = ""
		return entry.snapshot, nil
	}
	entry.snapshot.State = AccountStopping
	entry.snapshot.LastTransitionAtMS = time.Now().UnixMilli()
	if lifecycle, ok := func() (AccountLifecyclePlugin, bool) {
		plugin, exists := GetChannelPlugin(entry.snapshot.Channel)
		if !exists {
			return nil, false
		}
		lifecycle, exists := plugin.(AccountLifecyclePlugin)
		return lifecycle, exists
	}(); ok {
		if err := lifecycle.StopAccount(ctx, entry.snapshot.AccountID, entry.providerHandle); err != nil {
			entry.snapshot.State = AccountRunning
			entry.snapshot.Running = true
			entry.snapshot.LastError = err.Error()
			return entry.snapshot, err
		}
	}
	entry.generation++
	entry.activeGeneration.Store(0)
	if entry.cancel != nil {
		entry.cancel()
	}
	entry.connection.Handle.Close()
	entry.connection = AccountConnection{}
	entry.providerHandle = nil
	entry.cancel = nil
	entry.snapshot.State = AccountStopped
	entry.snapshot.Running = false
	entry.snapshot.LastError = ""
	entry.snapshot.LastTransitionAtMS = time.Now().UnixMilli()
	if r.onStop != nil {
		r.onStop(entry.snapshot)
	}
	return entry.snapshot, nil
}

// Report observable lifecycle and health changes after releasing the account
// lock, so a consumer can immediately re-read the authoritative status.
func (r *AccountRuntime) finishStatusMutation(entry *accountRuntimeEntry, before AccountSnapshot) {
	after := entry.snapshot
	entry.mu.Unlock()
	if r.onStatusChanged != nil && (before.State != after.State || before.LastError != after.LastError) {
		r.onStatusChanged()
	}
}

func (r *AccountRuntime) Get(provider, accountID string) (AccountConnection, bool) {
	account, err := ResolveConfiguredChannelAccount(provider, accountID)
	if err != nil {
		return AccountConnection{}, false
	}
	r.mu.RLock()
	entry := r.entries[accountRuntimeKey(account.Provider, account.ID)]
	r.mu.RUnlock()
	if entry == nil {
		return AccountConnection{}, false
	}
	entry.mu.Lock()
	defer entry.mu.Unlock()
	return entry.connection, entry.connection.Handle != nil
}

func (r *AccountRuntime) List() []AccountSnapshot {
	r.mu.RLock()
	entries := make([]*accountRuntimeEntry, 0, len(r.entries))
	for _, entry := range r.entries {
		entries = append(entries, entry)
	}
	r.mu.RUnlock()
	out := make([]AccountSnapshot, 0, len(entries))
	for _, entry := range entries {
		entry.mu.Lock()
		out = append(out, entry.snapshot)
		entry.mu.Unlock()
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Channel == out[j].Channel {
			return out[i].AccountID < out[j].AccountID
		}
		return out[i].Channel < out[j].Channel
	})
	return out
}

func (r *AccountRuntime) StartAll(ctx context.Context) []error {
	accounts := r.List()
	var errs []error
	for _, account := range accounts {
		if _, err := r.Start(ctx, account.Channel, account.AccountID); err != nil {
			errs = append(errs, fmt.Errorf("%s/%s: %w", account.Channel, account.AccountID, err))
		}
	}
	return errs
}

func (r *AccountRuntime) CloseAll() {
	for _, account := range r.List() {
		_, _ = r.Stop(context.Background(), account.Channel, account.AccountID)
	}
}
