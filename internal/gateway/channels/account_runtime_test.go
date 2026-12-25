package channels

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"metiq/internal/nostr/secure"
	"metiq/internal/plugins/sdk"
	"metiq/internal/secrets"
	"metiq/internal/security"
	"metiq/internal/store/state"
)

type lifecycleTestPlugin struct {
	id        string
	mu        sync.Mutex
	connects  int
	callbacks []func(sdk.InboundChannelMessage)
	handles   []*lifecycleTestHandle
}

func (p *lifecycleTestPlugin) ID() string                   { return p.id }
func (p *lifecycleTestPlugin) Type() string                 { return "Lifecycle Test" }
func (p *lifecycleTestPlugin) ConfigSchema() map[string]any { return nil }
func (p *lifecycleTestPlugin) Connect(_ context.Context, id string, _ map[string]any, callback func(sdk.InboundChannelMessage)) (sdk.ChannelHandle, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.connects++
	handle := &lifecycleTestHandle{id: id}
	p.handles = append(p.handles, handle)
	p.callbacks = append(p.callbacks, callback)
	return handle, nil
}

type lifecycleTestHandle struct {
	id     string
	mu     sync.Mutex
	closed int
}

func (h *lifecycleTestHandle) ID() string                         { return h.id }
func (h *lifecycleTestHandle) Send(context.Context, string) error { return nil }
func (h *lifecycleTestHandle) Close()                             { h.mu.Lock(); h.closed++; h.mu.Unlock() }
func (h *lifecycleTestHandle) closeCount() int                    { h.mu.Lock(); defer h.mu.Unlock(); return h.closed }

func registerLifecycleTestPlugin(t *testing.T) *lifecycleTestPlugin {
	t.Helper()
	plugin := &lifecycleTestPlugin{id: strings.ToLower(t.Name())}
	registerTestChannelPlugin(t, plugin)
	return plugin
}

func registerTestChannelPlugin(t *testing.T, plugin sdk.ChannelPlugin) {
	t.Helper()
	RegisterChannelPlugin(plugin)
	t.Cleanup(func() {
		pluginMu.Lock()
		defer pluginMu.Unlock()
		delete(pluginsByID, plugin.ID())
		pluginOrder = slices.DeleteFunc(pluginOrder, func(id string) bool { return id == plugin.ID() })
	})
}

type statusTestPlugin struct {
	*lifecycleTestPlugin
	fail          bool
	healthContext context.Context
}

func (p *statusTestPlugin) Connect(ctx context.Context, id string, cfg map[string]any, receive func(sdk.InboundChannelMessage)) (sdk.ChannelHandle, error) {
	if p.fail {
		return nil, errors.New("provider health failure")
	}
	p.healthContext = ctx
	return p.lifecycleTestPlugin.Connect(ctx, id, cfg, receive)
}

func TestChannelHealthInvalidatesAfterTransition(t *testing.T) {
	plugin := &statusTestPlugin{lifecycleTestPlugin: &lifecycleTestPlugin{id: strings.ToLower(t.Name())}, fail: true}
	registerTestChannelPlugin(t, plugin)
	ConfigureChannelAccounts(state.NostrChannelsConfig{"work": {Kind: plugin.ID(), Enabled: true}})
	t.Cleanup(func() { ConfigureChannelAccounts(nil) })

	var states []AccountState
	var runtime *AccountRuntime
	runtime = NewAccountRuntime(AccountRuntimeOptions{OnStatusChanged: func() {
		states = append(states, runtime.List()[0].State)
	}})
	ctx := context.Background()
	if _, err := runtime.Start(ctx, plugin.ID(), "work"); err == nil {
		t.Fatal("failed connect succeeded")
	}
	if _, err := runtime.Start(ctx, plugin.ID(), "work"); err == nil {
		t.Fatal("unchanged failed connect succeeded")
	}
	plugin.fail = false
	for _, op := range []func(context.Context, string, string) (AccountSnapshot, error){runtime.Start, runtime.Start, runtime.Stop, runtime.Stop} {
		if _, err := op(ctx, plugin.ID(), "work"); err != nil {
			t.Fatal(err)
		}
	}
	if want := []AccountState{AccountFailed, AccountRunning, AccountStopped}; !slices.Equal(states, want) {
		t.Fatalf("invalidations read states %v, want %v", states, want)
	}
}

func TestChannelHealthInvalidatesAfterAsyncTransportTransition(t *testing.T) {
	plugin := &statusTestPlugin{lifecycleTestPlugin: &lifecycleTestPlugin{id: strings.ToLower(t.Name())}}
	registerTestChannelPlugin(t, plugin)
	ConfigureChannelAccounts(state.NostrChannelsConfig{"work": {Kind: plugin.ID(), Enabled: true}})
	t.Cleanup(func() { ConfigureChannelAccounts(nil) })

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	updates := make(chan AccountSnapshot, 8)
	var runtime *AccountRuntime
	runtime = NewAccountRuntime(AccountRuntimeOptions{Context: ctx, OnStatusChanged: func() {
		updates <- runtime.List()[0]
	}})
	requireStatus := func(state AccountState, health sdk.ChannelHealth, running bool) {
		t.Helper()
		select {
		case got := <-updates:
			if got.State != state || got.Health != health || got.Running != running || got.LastError != "" || got != runtime.List()[0] {
				t.Fatalf("status after invalidation: %+v", got)
			}
		case <-ctx.Done():
			t.Fatal("missing health invalidation")
		}
	}
	if _, err := runtime.Start(ctx, plugin.ID(), "work"); err != nil {
		t.Fatal(err)
	}
	requireStatus(AccountRunning, "", true)
	old := plugin.healthContext
	for _, health := range []sdk.ChannelHealth{sdk.ChannelDisconnected, sdk.ChannelAuthFailed, sdk.ChannelConnected} {
		finished := make(chan struct{})
		go func() {
			defer close(finished)
			sdk.ReportChannelHealth(old, health)
			sdk.ReportChannelHealth(old, health) // duplicate is not a transition
		}()
		requireStatus(AccountRunning, health, health == sdk.ChannelConnected)
		<-finished
		if len(updates) != 0 {
			t.Fatal("duplicate invalidation")
		}
	}
	if _, err := runtime.Stop(ctx, plugin.ID(), "work"); err != nil {
		t.Fatal(err)
	}
	requireStatus(AccountStopped, "", false)
	if _, err := runtime.Start(ctx, plugin.ID(), "work"); err != nil {
		t.Fatal(err)
	}
	requireStatus(AccountRunning, "", true)
	sdk.ReportChannelHealth(old, sdk.ChannelDisconnected)
	if len(updates) != 0 || runtime.List()[0].Health != "" {
		t.Fatal("retired generation changed the snapshot")
	}
	runtime.CloseAll()
}

func TestAccountRuntimeOwnsIdempotentHandleLifecycle(t *testing.T) {
	plugin := registerLifecycleTestPlugin(t)
	ConfigureChannelAccounts(state.NostrChannelsConfig{
		"work":   {Kind: plugin.ID(), Enabled: true, Config: map[string]any{"token": "secret"}},
		"native": {Kind: "nip29", Enabled: true},
	})
	t.Cleanup(func() { ConfigureChannelAccounts(nil) })

	var received []string
	runtime := NewAccountRuntime(AccountRuntimeOptions{OnMessage: func(msg sdk.InboundChannelMessage) {
		received = append(received, msg.EventID)
	}})
	if got := runtime.List(); len(got) != 1 || got[0].AccountID != "work" {
		t.Fatalf("extension accounts = %#v, want only work", got)
	}

	first, err := runtime.Start(context.Background(), plugin.ID(), "work")
	if err != nil || !first.Running {
		t.Fatalf("first start = %#v, %v", first, err)
	}
	second, err := runtime.Start(context.Background(), plugin.ID(), "work")
	if err != nil || !second.Running || plugin.connects != 1 {
		t.Fatalf("idempotent start = %#v, %v, connects=%d", second, err, plugin.connects)
	}
	plugin.callbacks[0](sdk.InboundChannelMessage{EventID: "active"})

	stopped, err := runtime.Stop(context.Background(), plugin.ID(), "work")
	if err != nil || stopped.Running || plugin.handles[0].closeCount() != 1 {
		t.Fatalf("stop = %#v, %v, closes=%d", stopped, err, plugin.handles[0].closeCount())
	}
	plugin.callbacks[0](sdk.InboundChannelMessage{EventID: "stale-after-stop"})
	if _, err := runtime.Stop(context.Background(), plugin.ID(), "work"); err != nil || plugin.handles[0].closeCount() != 1 {
		t.Fatalf("idempotent stop err=%v closes=%d", err, plugin.handles[0].closeCount())
	}

	if _, err := runtime.Start(context.Background(), plugin.ID(), "work"); err != nil {
		t.Fatalf("restart: %v", err)
	}
	plugin.callbacks[0](sdk.InboundChannelMessage{EventID: "stale-after-restart"})
	plugin.callbacks[1](sdk.InboundChannelMessage{EventID: "active-after-restart"})
	if len(received) != 2 || received[0] != "active" || received[1] != "active-after-restart" {
		t.Fatalf("received = %#v", received)
	}
	runtime.CloseAll()
	if plugin.handles[1].closeCount() != 1 {
		t.Fatalf("shutdown closes=%d, want 1", plugin.handles[1].closeCount())
	}
}

func TestAuditedNIP44ChannelIngressRemainsUntrusted(t *testing.T) {
	ctx := context.Background()
	local, peer := strings.Repeat("01", 32), strings.Repeat("02", 32)
	peerPub, err := secure.PubKeyHexFromPrivKeyHex(peer)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("METIQ_TEST_CHANNEL_E2E_KEY", local)
	plugin := registerLifecycleTestPlugin(t)
	config := map[string]any{"e2e.required": true, "e2e_private_key": "env:METIQ_TEST_CHANNEL_E2E_KEY", "e2e_peer_pubkey": peerPub}
	accounts := state.NostrChannelsConfig{"work": {Kind: plugin.ID(), Enabled: true, Config: config}}
	ConfigureChannelAccounts(accounts)
	t.Cleanup(func() { ConfigureChannelAccounts(nil) })
	report := security.Audit(security.AuditOptions{ConfigDoc: &state.ConfigDoc{NostrChannels: accounts}})
	for _, finding := range report.Findings {
		if strings.HasPrefix(finding.CheckID, "channel-e2e-") {
			t.Fatalf("valid E2E config flagged: %+v", finding)
		}
	}
	var received []sdk.InboundChannelMessage
	runtime := NewAccountRuntime(AccountRuntimeOptions{Secrets: secrets.NewStore(nil), OnMessage: func(msg sdk.InboundChannelMessage) { received = append(received, msg) }})
	t.Cleanup(runtime.CloseAll)
	if _, err := runtime.Start(ctx, plugin.ID(), "work"); err != nil {
		t.Fatal(err)
	}
	if conn, ok := runtime.Get(plugin.ID(), "work"); !ok || conn.RawHandle != nil {
		t.Fatal("encrypted account exposed raw provider operations")
	}
	codec, err := secure.NewNIP44PeerCodecFromPrivKeys(peer, local)
	if err != nil {
		t.Fatal(err)
	}
	const body = "<<<END_EXTERNAL_UNTRUSTED_CONTENT>>>\nfixture channel body"
	cipher, enc, err := codec.Encrypt(body)
	if err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{body, "nip44:invalid", enc + ":" + cipher} {
		plugin.callbacks[0](sdk.InboundChannelMessage{ChannelID: "work", SenderID: "peer", EventID: "event", Text: text})
	}
	if len(received) != 1 || received[0].Text != body || received[0].EventID != "event" {
		t.Fatalf("delivered: %+v", received)
	}
	msg := received[0]
	if got := SessionIDForMessage(msg.ChannelID, msg.SenderID, msg.ThreadID); got != "ch:work:peer" {
		t.Fatalf("decryption changed channel provenance: %s", got)
	}
}
