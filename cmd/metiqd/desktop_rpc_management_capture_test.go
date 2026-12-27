package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"metiq/internal/agent"
	"metiq/internal/gateway/channels"
	"metiq/internal/gateway/methods"
	"metiq/internal/gateway/nodepending"
	"metiq/internal/gateway/protocol"
	gatewayws "metiq/internal/gateway/ws"
	pluginmanager "metiq/internal/plugins/manager"
	"metiq/internal/plugins/sdk"
	"metiq/internal/store/state"
	"metiq/pkg/metiqclient"
)

// Run only in the dedicated capture process: ChannelPlugin registration is
// process-global and the exported registry has no unregister operation.
type desktopChannelFixture struct{ connected, closed bool }

func (*desktopChannelFixture) ID() string                   { return "desktop-fixture-channel" }
func (*desktopChannelFixture) Type() string                 { return "Synthetic channel" }
func (*desktopChannelFixture) ConfigSchema() map[string]any { return nil }
func (p *desktopChannelFixture) Connect(_ context.Context, id string, _ map[string]any, _ func(sdk.InboundChannelMessage)) (sdk.ChannelHandle, error) {
	p.connected = true
	return &desktopChannelFixtureHandle{id: id, plugin: p}, nil
}

type desktopChannelFixtureHandle struct {
	id     string
	plugin *desktopChannelFixture
}

func (h *desktopChannelFixtureHandle) ID() string { return h.id }
func (*desktopChannelFixtureHandle) Send(context.Context, string) error {
	return fmt.Errorf("fixture does not send messages")
}
func (h *desktopChannelFixtureHandle) Close() { h.plugin.closed = true }

func TestDesktopManagementCapture(t *testing.T) {
	output := os.Getenv("METIQ_DESKTOP_MANAGEMENT_CAPTURE")
	if output == "" {
		t.Skip("set METIQ_DESKTOP_MANAGEMENT_CAPTURE in a dedicated test process")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	root := t.TempDir()
	t.Chdir(root)
	t.Setenv("HOME", root)
	t.Setenv("METIQ_WORKSPACE", root)
	for _, name := range []string{"XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME"} {
		t.Setenv(name, filepath.Join(root, name))
	}
	relay := newLocalNostrRelay(t)
	t.Cleanup(relay.Close)
	capture := desktopCaptureAt(t, output, strings.NewReplacer(root, "/fixture/management", relay.URL(), "ws://127.0.0.1:12346"))
	withRuntimeConfigFile(t, filepath.Join(root, "config.json"))
	controlServices.handlers.pairingConfigMu = &sync.Mutex{}
	docs := newParityDocs()
	doc := minimalOpenCfg()
	keyer := newMainTestKeyer(t)
	key, err := keyer.GetPublicKey(ctx)
	if err != nil {
		t.Fatal(err)
	}
	doc.Control.Admins = []state.ControlAdmin{{PubKey: key.Hex()}}
	doc.Relays.Read, doc.Relays.Write = []string{relay.URL()}, []string{relay.URL()}
	config := newRuntimeConfigStore(doc)
	plugin := &desktopChannelFixture{}
	channels.RegisterChannelPlugin(plugin)
	channels.ConfigureChannelAccounts(state.NostrChannelsConfig{"fixture": {Kind: plugin.ID(), Enabled: true}})
	t.Cleanup(func() { channels.ConfigureChannelAccounts(nil) })
	accounts := channels.NewAccountRuntime(channels.AccountRuntimeOptions{Context: ctx})
	t.Cleanup(accounts.CloseAll)
	rooms := channels.NewRegistry()
	t.Cleanup(rooms.CloseAll)
	jobs := newCronRegistry()
	h := newControlRPCHandler(controlRPCDeps{configState: config, docsRepo: docs, channels: rooms, keyer: keyer,
		channelState: newChannelRuntimeState(), channelAccounts: accounts, cronJobs: jobs, nodeInvocations: newNodeInvocationRegistry(), nodePending: nodepending.New(), pluginMgr: pluginmanager.New(nil)})
	dispatch := gatewayWSControlHandler(h.Handle)
	admin := gatewayws.ContextWithControlPrincipal(ctx, gatewayws.ControlPrincipal{
		Authenticated: true, Role: "operator", PubKey: key.Hex(), Subject: key.Hex(), Scopes: []string{protocol.MethodScopeOperatorAdmin},
	})
	call := func(method string, params any) json.RawMessage {
		t.Helper()
		raw := setupParams(t, params)
		result, shape := dispatch(admin, protocol.RequestFrame{Method: method, Params: raw})
		if shape != nil {
			t.Fatalf("%s: %+v", method, shape)
		}
		reply := setupParams(t, result)
		capture.record(method, raw, reply, nil)
		return reply
	}
	obj := func(method, params string) json.RawMessage { return call(method, json.RawMessage(params)) }
	field := func(method string, raw json.RawMessage, name string) string {
		t.Helper()
		var fields map[string]json.RawMessage
		var value string
		if json.Unmarshal(raw, &fields) != nil || json.Unmarshal(fields[name], &value) != nil || value == "" {
			t.Fatalf("%s has no %s", method, name)
		}
		return value
	}
	account := map[string]string{"channel": plugin.ID(), "account_id": "fixture"}
	call(methods.MethodChannelsStart, account)
	obj(methods.MethodChannelsStatus, `{}`)
	if !plugin.connected {
		t.Fatal("channel account did not call Connect")
	}
	call(methods.MethodChannelsStop, account)
	if !plugin.closed {
		t.Fatal("channel account did not close its handle")
	}
	group := relay.URL() + "'desktop-fixture"
	joined := call(methods.MethodChannelsJoin, map[string]string{"type": "nip29-group", "group_address": group})
	channelID := field(methods.MethodChannelsJoin, joined, "channel_id")
	obj(methods.MethodChannelsList, `{}`)
	if _, ok := rooms.Get(channelID); !ok {
		t.Fatal("join did not register fixture room")
	}
	call(methods.MethodChannelsLeave, map[string]string{"channel_id": channelID})
	if _, ok := rooms.Get(channelID); ok {
		t.Fatal("leave did not remove fixture room")
	}
	obj(methods.MethodChannelsLogout, `{"channel":"nostr"}`)
	obj(methods.MethodChannelsStatus, `{}`)

	for _, decision := range []string{methods.MethodNodePairApprove, methods.MethodNodePairReject} {
		nodeID := "fixture-" + decision
		pending := call(methods.MethodNodePairRequest, map[string]string{"node_id": nodeID, "display_name": "Fixture node", "platform": "test"})
		var envelope struct{ Request json.RawMessage }
		if err := json.Unmarshal(pending, &envelope); err != nil {
			t.Fatal(err)
		}
		requestID := field(methods.MethodNodePairRequest, envelope.Request, "request_id")
		obj(methods.MethodNodePairList, `{}`)
		call(decision, map[string]string{"request_id": requestID})
		if decision == methods.MethodNodePairApprove {
			call(methods.MethodNodeDescribe, map[string]string{"node_id": nodeID})
			call(methods.MethodNodePairRemove, map[string]string{"node_id": nodeID})
		}
	}
	_, err = applyPairingConfigUpdate(ctx, docs, config, func(pairing map[string]any) (map[string]any, map[string]any, error) {
		pending := []map[string]any{}
		for _, id := range []string{"approve", "reject"} {
			pending = append(pending, map[string]any{"request_id": id, "device_id": "fixture-" + id, "public_key": "fixture-public-key", "role": "operator", "scopes": []string{"operator.read"}, "ts": time.Now().UnixMilli()})
		}
		pairing["device_pending"] = pending
		return pairing, nil, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	obj(methods.MethodDevicePairList, `{}`)
	obj(methods.MethodDevicePairApprove, `{"request_id":"approve"}`)
	obj(methods.MethodDevicePairReject, `{"request_id":"reject"}`)
	obj(methods.MethodDevicePairList, `{}`)

	// Install with loading disabled. The source must be disposable: the
	// lifecycle manager may remove the project-scope install path on uninstall.
	source := filepath.Join(root, "fixture-plugin.js")
	if err := os.WriteFile(source, []byte("module.exports = {};\n"), 0600); err != nil {
		t.Fatal(err)
	}
	call(methods.MethodPluginsInstall, map[string]any{"plugin_id": "desktop-fixture", "install": map[string]string{"source": "path", "sourcePath": source, "version": "1.0.0"}, "enable_entry": false})
	obj(methods.MethodPluginsInspect, `{"pluginId":"desktop-fixture"}`)
	obj(methods.MethodPluginsUninstall, `{"plugin_id":"desktop-fixture"}`)
	if _, err := os.Stat(source); os.IsNotExist(err) {
		t.Log("uninstall removed the disposable path source; do not infer source preservation from the reply")
	} else if err != nil {
		t.Fatal(err)
	}

	// Inject only the executor: cron.run still admits, records, and returns its
	// real retained run via the gateway path, not the legacy non-WS response.
	controlCronExecutorMu.Lock()
	prev := controlCronExecutor
	invocations := 0
	controlCronExecutor = func(_ context.Context, method string, params json.RawMessage) (any, error) {
		if method != methods.MethodHealth {
			return nil, fmt.Errorf("unexpected fixture job method %s", method)
		}
		invocations++
		return map[string]bool{"ok": true}, nil
	}
	controlCronExecutorMu.Unlock()
	t.Cleanup(func() { controlCronExecutorMu.Lock(); controlCronExecutor = prev; controlCronExecutorMu.Unlock() })
	obj(methods.MethodCronAdd, `{"id":"fixture-manual","schedule":"0 0 * * *","method":"health","enabled":false}`)
	obj(methods.MethodCronRun, `{"id":"fixture-manual"}`)
	if invocations != 1 {
		t.Fatalf("cron invoked fixture executor %d times", invocations)
	}
	obj(methods.MethodCronRuns, `{"id":"fixture-manual"}`)

	captureDesktopOperatorInput(t, ctx, capture)
	captureDesktopReasoning(t, ctx, capture)
}

// The daemon's OpenAI-compatible agentic ChatStream path does not forward
// reasoning from its chunks. Exercise the existing reasoning-aware Stream
// adapter and real managed-turn projection without claiming daemon parity.
func captureDesktopReasoning(t *testing.T, ctx context.Context, capture *desktopCapture) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/chat/completions" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, `data: {"choices":[{"index":0,"delta":{"reasoning_content":"synthetic reasoning"}}]}`+"\n\n")
		fmt.Fprint(w, `data: {"choices":[{"index":0,"delta":{"content":"synthetic answer"},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n")
	}))
	defer server.Close()
	provider := &agent.OpenAIChatProvider{BaseURL: server.URL, APIKey: "fixture-only", Model: "fixture-model", Client: server.Client()}
	ctrl, _, jobs, _ := newTestAgentRunController(t)
	ctrl.daemonCtx = ctx
	seen := false
	ctrl.emitEvent = func(name string, payload any) {
		if name == gatewayws.EventThinkingDelta {
			event := payload.(gatewayws.ThinkingDeltaPayload)
			if event.Text != "synthetic reasoning" || event.SessionID != "fixture-session" {
				t.Errorf("unexpected reasoning: %+v", event)
			}
			seen = true
			capture.event(name, setupParams(t, payload))
		}
	}
	const run = "fixture-reasoning-run"
	req := methods.AgentRequest{SessionID: "fixture-session", Message: "Fixture reasoning"}
	jobs.Begin(run, req.SessionID)
	ctrl.executeAgentRunWithFallbacks(ctx, run, req, runtimeFunc(func(ctx context.Context, turn agent.Turn) (agent.TurnResult, error) {
		result, err := provider.Stream(ctx, turn, nil)
		return agent.TurnResult{Text: result.Text}, err
	}), nil, nil, nil, jobs)
	if snapshot, ok := jobs.Get(run); !seen || !ok || snapshot.Err != "" || snapshot.Result != "synthetic answer" {
		t.Fatalf("fixture reasoning turn failed: seen=%v, job=%+v", seen, snapshot)
	}
}

func TestDesktopOperatorInputLiveSocket(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	captureDesktopOperatorInput(t, ctx, desktopCaptureAt(t, filepath.Join(t.TempDir(), "input.jsonl"), strings.NewReplacer()))
}

func captureDesktopOperatorInput(t *testing.T, ctx context.Context, capture *desktopCapture) {
	t.Helper()
	signer := bootstrapFixtureSigner(73)
	pub, err := signer.PublicKey(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cfg := minimalOpenCfg()
	cfg.Control.RequireAuth = true
	cfg.Control.Admins = []state.ControlAdmin{{DeviceID: protocol.DeviceIDFromRawPublicKey(pub), Methods: []string{methods.MethodHealth, methods.MethodAgent}}}
	config, docs := newRuntimeConfigStore(cfg), newParityDocs()
	h := newControlRPCHandler(controlRPCDeps{configState: config, docsRepo: docs})
	realHandler := gatewayWSControlHandler(h.Handle)
	ownerCh := make(chan *gatewayws.OperatorInputOwner, 1)
	names := gatewayWSMethods(cfg)
	rt, err := gatewayws.Start(ctx, gatewayws.RuntimeOptions{Addr: "127.0.0.1:0", Token: "shared-local-secret", Methods: names, MethodDescriptors: methods.MethodDescriptors(names), Events: gatewayws.AllPushEvents,
		ValidateDeviceToken: gatewayDeviceTokenValidator(config), RedeemBootstrapToken: gatewayBootstrapRedeemer(config, docs),
		HandleRequest: func(ctx context.Context, req protocol.RequestFrame) (any, *protocol.ErrorShape) {
			if req.Method == methods.MethodHealth {
				ownerCh <- gatewayws.CaptureOperatorInputOwner(ctx)
			}
			return realHandler(ctx, req)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := rt.Shutdown(ctx); err != nil {
			t.Error(err)
		}
	}()
	f := bootstrapFixture{ctx: ctx, url: "ws://" + rt.Addr() + "/ws", config: config, docs: docs}
	scopes := []string{protocol.MethodScopeOperatorRead, protocol.MethodScopeOperatorApprovals}
	issuer, err := f.dial(signer, []string{protocol.MethodScopeOperatorRead, protocol.MethodScopeOperatorApprovals, protocol.MethodScopeOperatorAdmin}, metiqclient.Credentials{Token: "shared-local-secret"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer issuer.Close()
	code := f.issue(t, issuer, scopes...)
	var token string
	paired, err := f.dial(signer, scopes, metiqclient.Credentials{BootstrapToken: code}, func(_ context.Context, value string) error { token = value; return nil })
	if err != nil {
		t.Fatal(err)
	}
	paired.Close()
	if token == "" {
		t.Fatal("fixture did not mint a paired credential")
	}
	c, err := f.dial(signer, scopes, metiqclient.Credentials{DeviceToken: token}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	sub, err := c.Subscribe(ctx, metiqclient.SubscriptionSpec{Events: []string{gatewayws.EventOperatorInputRequested, gatewayws.EventOperatorInputResolved}})
	if err != nil {
		t.Fatal(err)
	}
	call := func(method string, params any) json.RawMessage {
		t.Helper()
		req := setupParams(t, params)
		payload, err := c.Call(ctx, method, req)
		if err != nil {
			t.Fatalf("%s: %v", method, err)
		}
		capture.record(method, req, payload, nil)
		return payload
	}
	call(methods.MethodOperatorInputList, json.RawMessage(`{}`))
	call(methods.MethodHealth, json.RawMessage(`{}`))
	if _, err := c.Call(ctx, methods.MethodAgent, json.RawMessage(`{"session_id":"fixture","message":"must not run"}`)); err == nil || !strings.Contains(err.Error(), "scope") {
		t.Fatalf("device ACL supplied operator.write without a scope grant: %v", err)
	}
	var owner *gatewayws.OperatorInputOwner
	select {
	case owner = <-ownerCh:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if owner == nil {
		t.Fatal("paired connection cannot own a prompt")
	}
	answerCh := make(chan gatewayws.OperatorInputAnswer, 1)
	go func() {
		answerCh <- owner.Ask(ctx, gatewayws.OperatorInput{Kind: "mcp-elicitation", Mode: "form", Message: "Proceed with fixture?", Schema: json.RawMessage(`{"type":"object","properties":{"label":{"type":"string"}}}`)}, func(a gatewayws.OperatorInputAnswer) bool { return a.Content["label"] == "yes" })
	}()
	next := func(name string) json.RawMessage {
		t.Helper()
		select {
		case evt, ok := <-sub.Events:
			if !ok || evt.Name != name {
				t.Fatalf("wanted %s, got %+v", name, evt)
			}
			capture.event(evt.Name, evt.Payload)
			return evt.Payload
		case <-ctx.Done():
			t.Fatal(ctx.Err())
			return nil
		}
	}
	var prompt gatewayws.OperatorInput
	if err := json.Unmarshal(next(gatewayws.EventOperatorInputRequested), &prompt); err != nil || prompt.ID == "" {
		t.Fatalf("invalid prompt: %v", err)
	}
	var list struct{ Pending []gatewayws.OperatorInput }
	if err := json.Unmarshal(call(methods.MethodOperatorInputList, json.RawMessage(`{}`)), &list); err != nil || len(list.Pending) != 1 || list.Pending[0].ID != prompt.ID {
		t.Fatalf("pending prompt missing: %v", err)
	}
	call(methods.MethodOperatorInputResolve, gatewayws.OperatorInputAnswer{ID: prompt.ID, Action: "accept", Content: map[string]any{"label": "yes"}})
	next(gatewayws.EventOperatorInputResolved)
	select {
	case answer := <-answerCh:
		if answer.ID != prompt.ID || answer.Action != "accept" || answer.Content["label"] != "yes" {
			t.Fatal("answer not delivered to fixture owner")
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}
