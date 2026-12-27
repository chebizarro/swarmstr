package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"metiq/internal/gateway/protocol"
	"metiq/internal/gateway/protocol/contractfixture"
	gatewayws "metiq/internal/gateway/ws"
	"metiq/pkg/metiqclient"
)

// Process startup barrier with a bounded diagnostic tail. No probe loop.
type conformanceDaemonLog struct {
	mu    sync.Mutex
	tail  []byte
	ready chan struct{}
	once  sync.Once
	addr  string
}

func (b *conformanceDaemonLog) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.tail = append(b.tail, p...)
	if bytes.Contains(b.tail, []byte("metiqd running pubkey=")) {
		b.once.Do(func() {
			if _, rest, ok := strings.Cut(string(b.tail), "gateway websocket listening on "); ok {
				b.addr, _, _ = strings.Cut(rest, "\n")
				b.addr = strings.TrimSpace(b.addr)
			}
			close(b.ready)
		})
	}
	if len(b.tail) > 32768 {
		b.tail = append([]byte(nil), b.tail[len(b.tail)-32768:]...)
	}
	return len(p), nil
}
func (b *conformanceDaemonLog) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.tail)
}

func TestLiveGatewayClientConformance(t *testing.T) {
	bin := os.Getenv("METIQ_CONFORMANCE_DAEMON")
	if bin == "" {
		t.Skip("run scripts/client-conformance.sh go or c to build and exercise metiqd")
	}
	if !filepath.IsAbs(bin) {
		t.Fatal("fixture daemon binary must be absolute")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	t.Cleanup(cancel)
	relay := newLocalNostrRelay(t)
	t.Cleanup(relay.Close)
	finishSSE := make(chan struct{})
	var finishOnce sync.Once
	releaseSSE := func() { finishOnce.Do(func() { close(finishSSE) }) }
	defer releaseSSE()
	swift := os.Getenv("METIQ_CONFORMANCE_SWIFT")
	macApp := os.Getenv("METIQ_MACOS_APP_SMOKE")
	captureRequested := os.Getenv("METIQ_DESKTOP_CAPTURE") != ""
	pairingLive := os.Getenv("METIQ_CONNECTIONS_PAIRING_LIVE") == "1"
	reasoningLive := os.Getenv("METIQ_W65_REASONING") == "1"
	attachmentLive := os.Getenv("METIQ_W65_ATTACHMENTS") == "1"
	controlsLive := os.Getenv("METIQ_W65_CONTROLS") == "1"
	inboxLive := os.Getenv("METIQ_W65_INBOX") == "1"
	mcpAppLive := os.Getenv("METIQ_W98_LIVE") == "1"
	steeringLive := os.Getenv("METIQ_W65_STEERING") == "1"
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if (swift != "" || macApp != "") && r.Method == "GET" && r.URL.Path == "/fixture/release-model" {
			releaseSSE()
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.Method != "POST" || r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		type message struct {
			Role    string
			Content json.RawMessage
		}
		var req struct {
			Stream   bool
			Model    string
			Messages []message
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || !req.Stream {
			http.Error(w, "expected streaming fixture request", 400)
			return
		}
		if controlsLive && req.Model != "desktop-override" {
			http.Error(w, "session model override missing", http.StatusBadRequest)
			return
		}
		if attachmentLive && !slices.ContainsFunc(req.Messages, func(m message) bool {
			return m.Role == "user" && strings.Contains(string(m.Content), "data:image/png;base64,")
		}) {
			http.Error(w, "normalized inline image missing", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		if os.Getenv("METIQ_W75_SUBAGENTS_LIVE") == "1" && slices.ContainsFunc(req.Messages, func(m message) bool {
			return m.Role == "user" && strings.Contains(string(m.Content), desktopSubagentPrompt)
		}) {
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			return
		}

		if mcpAppLive && !slices.ContainsFunc(req.Messages, func(m message) bool { return m.Role == "tool" }) {
			fmt.Fprint(w, `data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"desktop-clock","type":"function","function":{"name":"mcp_clock_show","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`+"\n\ndata: [DONE]\n\n")
			return
		}
		if captureRequested && !slices.ContainsFunc(req.Messages, func(m message) bool { return m.Role == "tool" }) {
			fmt.Fprint(w, `data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"desktop-fixture-tool","type":"function","function":{"name":"my_identity","arguments":"{}"}},{"index":1,"id":"desktop-fixture-missing-tool","type":"function","function":{"name":"desktop_fixture_missing","arguments":"{}"}}]},"finish_reason":null}]}`+"\n\n")
			fmt.Fprint(w, `data: {"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`+"\n\ndata: [DONE]\n\n")
			return
		}
		if reasoningLive {
			fmt.Fprint(w, `data: {"choices":[{"index":0,"delta":{"reasoning_content":"fixture reasoning"},"finish_reason":null}]}`+"\n\n")
		}
		fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"contract \"},\"finish_reason\":null}]}\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-finishSSE:
		case <-r.Context().Done():
			return
		}
		fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	t.Cleanup(provider.Close)
	var root string
	parent := os.Getenv("METIQ_W910_LIVE_ROOT")
	if parent == "" && os.Getenv("METIQ_W99_LIVE") == "1" {
		parent = os.Getenv("METIQ_W99_LIVE_ROOT")
	}
	if parent != "" {
		if !filepath.IsAbs(parent) {
			t.Fatal("METIQ_W99_LIVE_ROOT must be absolute")
		}
		var err error
		root, err = os.MkdirTemp(parent, "metiq-w99-fixture-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := os.RemoveAll(root); err != nil {
				t.Error(err)
			}
		})
	} else {
		root = filepath.Join(t.TempDir(), "metiq-parity-agent=w2-gateway-families")
	}
	for _, dir := range []string{"home/.metiq", "config", "state", "cache", "data", "tmp", "workspace"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	signer := bootstrapFixtureSigner(42)
	pub, err := signer.PublicKey(ctx)
	if err != nil {
		t.Fatal(err)
	}
	deviceID := protocol.DeviceIDFromRawPublicKey(pub)

	bootPath := filepath.Join(root, "home/.metiq/bootstrap.json")
	cfgPath := filepath.Join(root, "home/.metiq/config.json")
	// The built subprocess is not a Go test binary. HOME isolates its files,
	// but does not isolate the macOS login Keychain or Linux Secret Service.
	bootConfig := map[string]any{
		"private_key": randomSecretKeyHex(t), "relays": []string{relay.URL()},
		"admin_listen_addr": "127.0.0.1:0", "gateway_ws_listen_addr": "127.0.0.1:0",
		"gateway_ws_token": "contract-fixture-shared", "secret_backend": map[string]string{"type": "none"},
	}
	if os.Getenv("METIQ_W75_LIVE") == "1" {
		bootConfig["private_key"] = seedDesktopTaskPlan(ctx, t, relay.URL())
	}
	settingsLive := os.Getenv("METIQ_W71_LIVE") == "1"
	if settingsLive {
		bootConfig["secret_backend"] = desktopSettingsVault(t)
	}
	boot, err := json.Marshal(bootConfig)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bootPath, boot, 0600); err != nil {
		t.Fatal(err)
	}
	cfg := liveHarnessConfigJSONWithApprovals(relay.URL(), "lmstudio/contract-test", filepath.Join(root, "workspace"), true, deviceID, nil, []string{"my_identity"})
	cfg = strings.Replace(cfg, "http://localhost:1234/v1", provider.URL+"/v1", 1)
	var clockCalls func() int32
	if mcpAppLive {
		var endpoint string
		endpoint, clockCalls = desktopMcpAppClock(t)
		cfg = strings.Replace(cfg, `"extra": {"approvals":`, fmt.Sprintf(`"extra": {"mcp":{"enabled":true,"servers":{"clock":{"enabled":true,"type":"http","url":%q}}},"approvals":`, endpoint), 1)
		cfg = strings.Replace(cfg, `"enabled_tools": ["my_identity"]`, `"enabled_tools": ["my_identity", "mcp_clock_show"]`, 1)
	}
	if steeringLive {
		var config map[string]any
		if err := json.Unmarshal([]byte(cfg), &config); err != nil {
			t.Fatal(err)
		}
		extra, _ := config["extra"].(map[string]any)
		if extra == nil {
			extra = map[string]any{}
			config["extra"] = extra
		}
		extra["gateway"] = map[string]any{"sessionControl": map[string]any{"steeringEnabled": true}}
		data, err := json.Marshal(config)
		if err != nil {
			t.Fatal(err)
		}
		cfg = string(data)
	}
	if captureRequested || mcpAppLive {
		// The common fixture's nil approval list serializes as [[]]. Use an
		// empty list for the tool-enabled fixtures.
		cfg = strings.Replace(cfg, `"approvals": {"tools": [[]]}`, `"approvals": {"tools": []}`, 1)
	}
	capture := newDesktopCapture(t, root, provider.URL, relay.URL())
	if capture != nil || os.Getenv("METIQ_W73_LIVE") != "" {
		skillDir := filepath.Join(root, "home", ".metiq", "skills", "desktop-fixture")
		if err := os.MkdirAll(skillDir, 0700); err != nil {
			t.Fatal(err)
		}
		skill := desktopSkill
		if os.Getenv("METIQ_W73_LIVE") != "" {
			download := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/w73-fixture-bin" {
					http.NotFound(w, r)
					return
				}
				fmt.Fprint(w, "W7.3 download fixture")
			}))
			defer download.Close()
			skill = "---\nname: desktop-fixture\ndescription: Synthetic fixture\nmetadata:\n  openclaw:\n    install:\n" +
				"      - id: fixture-download\n        kind: download\n        url: " + download.URL + "/w73-fixture-bin\n---\nFixture only.\n"
		}
		if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(skill), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if settingsLive {
		cfg = strings.Replace(cfg, `"providers": {`, `"providers": {"openai": {"api_key": "original-fixture-credential"},`, 1)
	}
	if pairingLive {
		cfg = connectionsPairingFixture(t, ctx, cfg)
	}
	nativeBoardLive := os.Getenv("METIQ_W73_NATIVE_LIVE") == "1"
	if nativeBoardLive {
		cfg = seedDesktopNativeDescriptor(t, root, cfg)
	}
	if err := os.WriteFile(cfgPath, []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	log := &conformanceDaemonLog{ready: make(chan struct{})}
	cmd := exec.CommandContext(ctx, bin, "--bootstrap", bootPath, "--config", cfgPath)
	cmd.Dir = root
	cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + filepath.Join(root, "home"), "XDG_CONFIG_HOME=" + filepath.Join(root, "config"), "XDG_STATE_HOME=" + filepath.Join(root, "state"), "XDG_CACHE_HOME=" + filepath.Join(root, "cache"), "XDG_DATA_HOME=" + filepath.Join(root, "data"), "TMPDIR=" + filepath.Join(root, "tmp"), "LANG=C", "METIQ_AGENT_PROVIDER=http", "METIQ_AGENT_HTTP_URL=" + provider.URL + "/unexpected-provider", "LMSTUDIO_BASE_URL=" + provider.URL + "/v1"}
	if settingsLive {
		cmd.Env = append(cmd.Env, "METIQ_W71_VAULT_TOKEN=w71-fixture-vault")
	}
	if os.Getenv("METIQ_W911_LIVE") == "1" {
		realtime, speech := desktopTalkProvider(t)
		cmd.Env = append(cmd.Env, "OPENAI_API_KEY=local-loopback-test", "OPENAI_REALTIME_URL="+realtime, "OPENAI_TTS_BASE_URL="+speech)
	}
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	process := make(chan struct{})
	var processErr error
	go func() { processErr = cmd.Wait(); close(process) }()
	t.Cleanup(func() {
		select {
		case <-process:
			if !t.Failed() {
				t.Errorf("fixture daemon exited before requested shutdown: %v", processErr)
			}
		default:
			if err := cmd.Process.Signal(os.Interrupt); err != nil {
				t.Errorf("interrupt fixture daemon: %v", err)
			}
			select {
			case <-process:
				if processErr != nil {
					t.Errorf("unclean fixture daemon exit: %v", processErr)
				}
			case <-time.After(5 * time.Second):
				t.Error("fixture daemon required forced termination")
				_ = cmd.Process.Kill()
				<-process
			}
		}
		if t.Failed() {
			t.Logf("daemon tail: %s", log)
		}
	})
	select {
	case <-log.ready:
	case <-process:
		t.Fatalf("daemon exited before readiness: %v", processErr)
	case <-ctx.Done():
		t.Fatal("daemon did not announce readiness")
	}
	addr := log.addr
	if addr == "" {
		t.Fatal("daemon did not report its WebSocket address")
	}
	if smoke := os.Getenv("METIQ_GTK_SMOKE"); smoke != "" {
		runGTKSmoke(t, ctx, smoke, "ws://"+addr+"/ws", bootPath, cmd.Env, releaseSSE)
		return
	}
	if macApp != "" && os.Getenv("METIQ_MACOS_OUTBOX_SMOKE") == "" {
		if !filepath.IsAbs(macApp) {
			t.Fatal("macOS app executable path must be absolute")
		}
		args := []string{"--isolated-smoke", "ws://" + addr + "/ws", bootPath, provider.URL + "/fixture/release-model"}
		app := exec.CommandContext(ctx, macApp, args...)
		app.Dir, app.Env = root, cmd.Env
		out, err := app.CombinedOutput()
		if err != nil {
			t.Fatalf("macOS app smoke: %v\n%s", err, out)
		}
		t.Logf("%s", out)
		return
	}
	if os.Getenv("METIQ_CONFORMANCE_NATIVE") != "" {
		runNativeLive(t, ctx, "ws://"+addr+"/ws", releaseSSE)
		return
	}
	if swift != "" {
		if !filepath.IsAbs(swift) {
			t.Fatal("Swift runner path must be absolute")
		}
		if out, err := exec.CommandContext(ctx, swift, "live", "ws://"+addr+"/ws", provider.URL+"/fixture/release-model").CombinedOutput(); err != nil {
			t.Fatalf("Swift live gate: %v\n%s", err, out)
		}
		return
	}
	grants := []string{protocol.MethodScopeOperatorRead, protocol.MethodScopeOperatorWrite, protocol.MethodScopeOperatorApprovals}
	if capture != nil || inboxLive {
		grants = append(grants, protocol.MethodScopeOperatorQuestions)
	}
	if capture != nil || pairingLive {
		grants = append(grants, protocol.MethodScopeOperatorPairing)
	}
	dial := func(creds metiqclient.Credentials, scopes []string, store func(context.Context, string) error, versions ...[2]int) *metiqclient.Client {
		t.Helper()
		minProtocol, maxProtocol := 4, 4
		if len(versions) > 0 {
			minProtocol, maxProtocol = versions[0][0], versions[0][1]
		}
		c, err := metiqclient.Dial(ctx, metiqclient.Options{
			MinProtocol: minProtocol, MaxProtocol: maxProtocol,
			Endpoint: "ws://" + addr + "/ws", Client: metiqclient.ClientMetadata{ID: "contract-live", Version: "test", Platform: "test", Mode: "cli"},
			Role: "operator", Scopes: scopes, DeviceSigner: signer, Credentials: func(context.Context) (metiqclient.Credentials, error) { return creds, nil }, StoreDeviceToken: store,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		return c
	}
	call := func(c *metiqclient.Client, method string, params any) json.RawMessage {
		t.Helper()
		raw, err := json.Marshal(params)
		if err != nil {
			t.Fatal(err)
		}
		out, err := c.Call(ctx, method, raw)
		if err != nil {
			t.Fatal(err)
		}
		if capture != nil && c.Features().Protocol == 4 {
			capture.record(method, raw, out, nil)
		}
		return out
	}
	issuer := dial(metiqclient.Credentials{Token: "contract-fixture-shared"}, append(slices.Clone(grants), protocol.MethodScopeOperatorAdmin), nil)
	if os.Getenv("METIQ_W97_LIVE") == "1" {
		reader := dial(metiqclient.Credentials{Token: "contract-fixture-shared"}, []string{protocol.MethodScopeOperatorRead}, nil)
		verifyDesktopCanvas(ctx, t, issuer, reader, "http://"+addr, filepath.Join(root, "workspace"))
		return
	}
	if nativeBoardLive {
		verifyDesktopNativeDescriptor(ctx, t, issuer)
		return
	}
	if os.Getenv("METIQ_W73_LIVE") != "" && os.Getenv("METIQ_W73_CATALOG_LIVE") != "" {
		// Keep the catalog profile within the production write rate limit. The
		// ordinary profile below still exercises the other live gateway families.
		verifyDesktopCapabilities(ctx, t, issuer, root)
		return
	}
	if capture == nil {
		// Synthetic loopback provider/relay and isolated, disposable daemon state.
		// Use the fixture operator with admin scope for the doctor projection.
		for _, method := range []string{
			"config.desktopSchema", "config.desktopGet", "channels.list", "channels.status",
			"plugins.list", "skills.status", "mcp.list", "users.self", "users.list", "agents.list",
			"tasks.list", "cron.list", "artifacts.list", "health", "status", "usage.status", "diagnostics.doctor",
		} {
			out := call(issuer, method, map[string]any{})
			if !json.Valid(out) || string(out) == "null" {
				t.Fatalf("G7 fixture read %s returned no projection", method)
			}
			t.Logf("G7 fixture read: %s", method)
		}
	}
	validate := func(name string, out json.RawMessage) json.RawMessage {
		t.Helper()
		schema, err := contractfixture.Schema(name)
		if err != nil {
			t.Fatal(err)
		}
		var wire any
		if err := json.Unmarshal(out, &wire); err != nil {
			t.Fatal(err)
		}
		if err := schema.Validate(wire); err != nil {
			t.Fatalf("%s rejected live payload: %v", name, err)
		}
		return out
	}
	var pair struct{ Code string }
	if err := json.Unmarshal(validate("PairCodeResult", call(issuer, "device.pair.code", map[string]any{"scopes": grants})), &pair); err != nil || pair.Code == "" {
		t.Fatal("pairing code missing")
	}
	if macApp != "" && os.Getenv("METIQ_MACOS_OUTBOX_SMOKE") != "" {
		if !filepath.IsAbs(macApp) {
			t.Fatal("macOS app executable path must be absolute")
		}
		call(issuer, "sessions.create", map[string]string{"key": "contract-app"})
		codePath := filepath.Join(root, "outbox-pair.code")
		if err := os.WriteFile(codePath, []byte(pair.Code), 0600); err != nil {
			t.Fatal(err)
		}
		app := exec.CommandContext(ctx, macApp, "--isolated-smoke", "ws://"+addr+"/ws", bootPath,
			provider.URL+"/fixture/release-model", "outbox", codePath)
		app.Dir, app.Env = root, cmd.Env
		out, err := app.CombinedOutput()
		if err != nil {
			t.Fatalf("macOS outbox smoke: %v\n%s", err, out)
		}
		t.Logf("%s", out)
		return
	}
	vault := filepath.Join(root, "device-fixture.token")
	c := dial(metiqclient.Credentials{BootstrapToken: pair.Code}, grants, func(_ context.Context, token string) error { return os.WriteFile(vault, []byte(token), 0600) })
	if c.Features().Protocol != 4 {
		t.Fatal("native client did not negotiate v4")
	}
	if os.Getenv("METIQ_DESKTOP_PHASE9_MULTI_CONN") != "" {
		token, err := os.ReadFile(vault)
		if err != nil {
			t.Fatal(err)
		}
		// Reuse the same signer and paired credential with the first socket still open.
		second := dial(metiqclient.Credentials{DeviceToken: string(token)}, grants, nil)
		call(second, "sessions.list", map[string]any{})
		call(c, "sessions.list", map[string]any{})
		second.Close()
		t.Log("two simultaneous operator sockets admitted for one paired device")
	}
	if os.Getenv("METIQ_DESKTOP_PHASE9_REVIEW") != "" {
		for _, method := range []string{"worktrees.status", "worktrees.diff"} {
			if !slices.Contains(c.Features().Methods, method) {
				t.Fatalf("hello-ok omits %s", method)
			}
		}
	}
	got := c.Features().Scopes
	if len(got) != len(grants) {
		t.Fatalf("unexpected device grants %v", got)
	}
	for _, s := range grants {
		if !slices.Contains(got, s) {
			t.Fatalf("missing grant %s", s)
		}
	}
	if _, err := c.Call(ctx, "device.pair.code", json.RawMessage(`{"scopes":["operator.read"]}`)); err == nil {
		t.Fatal("paired client acquired admin scope")
	} else {
		var rejection *metiqclient.GatewayError
		if !errors.As(err, &rejection) || !strings.Contains(string(rejection.Details), "METHOD_SCOPE_REQUIRED") {
			t.Fatalf("unexpected method rejection: %v", err)
		}
	}
	// W7.2: account status and the membership list must both work with
	// the paired operator credential, not just the fixture issuer token.
	for _, method := range []string{"channels.status", "channels.list"} {
		if !slices.Contains(c.Features().Methods, method) {
			t.Fatalf("hello-ok omits %s", method)
		}
		payload, err := c.Call(ctx, method, json.RawMessage(`{}`))
		if err != nil {
			t.Fatalf("%s: %v", method, err)
		}
		var response struct {
			Channels []json.RawMessage `json:"channels"`
		}
		if err := json.Unmarshal(payload, &response); err != nil || response.Channels == nil {
			t.Fatalf("%s: missing channel list: %v", method, err)
		}
	}
	if path := os.Getenv("METIQ_DESKTOP_CURRENT_CAPTURE"); path != "" {
		captureDesktopCurrent(ctx, t, path, issuer, c, releaseSSE)
		return
	}
	names := []string{"chat", "exec.approval.requested", "exec.approval.resolved"}
	if mcpAppLive {
		names = append(names, gatewayws.EventMcpAppViewCreated)
	}
	if reasoningLive && capture == nil {
		names = append(names, "thinking.delta")
	}
	if capture != nil {
		names = append(names, "thinking.delta", "tool.start", "tool.progress", "tool.result", "tool.error")
	}
	subscribe := func(c *metiqclient.Client) *metiqclient.Subscription {
		t.Helper()
		sub, err := c.Subscribe(ctx, metiqclient.SubscriptionSpec{Events: names})
		if err != nil {
			t.Fatal(err)
		}
		return sub
	}
	if os.Getenv("METIQ_W911_LIVE") == "1" {
		peer := dial(metiqclient.Credentials{Token: "contract-fixture-shared"}, append(slices.Clone(grants), protocol.MethodScopeOperatorAdmin), nil)
		verifyDesktopTalk(t, ctx, peer, issuer)
		peer.Close()
	}
	if os.Getenv("METIQ_W912_LIVE") == "1" {
		features := c.Features()
		if features.ServerVersion != "v0.1.0-alpha.11.w911" || !slices.Contains(features.Methods, "wake") {
			t.Fatalf("wake not advertised on the qualified daemon build: %q", features.ServerVersion)
		}
		var reply struct {
			OK     bool   `json:"ok"`
			Woken  bool   `json:"woken"`
			Source string `json:"source"`
		}
		if err := json.Unmarshal(call(c, "wake", map[string]any{"source": "voice", "text": "Desktop wake word"}), &reply); err != nil || !reply.OK || !reply.Woken || reply.Source != "voice" {
			t.Fatalf("voice wake was not acknowledged: %+v (%v)", reply, err)
		}
		t.Log("W9.12 voice wake acknowledged")
	}
	events := subscribe(c)
	var terminal desktopTerminalFixture
	var flooded *metiqclient.Client
	var floodedID string
	if os.Getenv("METIQ_W99_LIVE") == "1" {
		terminal = desktopTerminalFixture{t: t, ctx: ctx, dial: func() *metiqclient.Client {
			return dial(metiqclient.Credentials{Token: "contract-fixture-shared"},
				append(slices.Clone(grants), protocol.MethodScopeOperatorAdmin), nil)
		}}
		flooded, floodedID = terminal.flood()
	}
	if capture != nil || reasoningLive || steeringLive || attachmentLive || controlsLive || mcpAppLive || os.Getenv("METIQ_W910_LIVE_ROOT") != "" {
		call(issuer, "sessions.create", map[string]any{"key": "contract-live", "label": "Capture conversation"})
	}
	if controlsLive {
		var catalog struct{ Models []struct{ ID string } }
		if err := json.Unmarshal(call(issuer, "models.list", map[string]any{}), &catalog); err != nil || len(catalog.Models) == 0 {
			t.Fatalf("model catalog unavailable: %v", err)
		}
		patch := map[string]any{"key": "contract-live", "meta": map[string]any{"model": "lmstudio/desktop-override", "thinking_level": "low"}}
		if _, err := c.Call(ctx, "sessions.patch", setupParams(t, patch)); err == nil {
			t.Fatal("non-admin patched session overrides")
		}
		var receipt struct {
			OK      bool
			Session struct{ Meta map[string]any }
		}
		if err := json.Unmarshal(call(issuer, "sessions.patch", patch), &receipt); err != nil || !receipt.OK ||
			receipt.Session.Meta["model"] != "lmstudio/desktop-override" || receipt.Session.Meta["thinking_level"] != "low" {
			t.Fatalf("session override not confirmed: %+v (%v)", receipt, err)
		}
		receipt.Session.Meta = nil
		if err := json.Unmarshal(call(issuer, "sessions.get", map[string]any{"key": "contract-live"}), &receipt); err != nil ||
			receipt.Session.Meta["model"] != "lmstudio/desktop-override" || receipt.Session.Meta["thinking_level"] != "low" {
			t.Fatalf("session read did not project current overrides: %+v (%v)", receipt, err)
		}
	}
	var observedTarget struct {
		Target struct{ SessionID, RunID string }
	}
	if steeringLive {
		call(c, "users.self", map[string]any{})
	}
	var accepted struct {
		RunID string `json:"run_id"`
	}
	if os.Getenv("METIQ_W83_LIVE") == "1" && capture == nil {
		call(issuer, "sessions.create", map[string]any{"key": "contract-live", "label": "Desktop notification fixture"})
	}
	input := map[string]any{"session_id": "contract-live", "message": "Say contract ok"}
	if attachmentLive {
		var policy struct {
			AgentAttachments struct {
				MaxBytes, MaxCount int
				MimeTypes          []string
				InlineOnly         bool
			}
		}
		if err := json.Unmarshal(call(c, "diagnostics.capabilities", map[string]any{}), &policy); err != nil ||
			policy.AgentAttachments.MaxBytes != managedImageBytes || !policy.AgentAttachments.InlineOnly ||
			!slices.Equal(policy.AgentAttachments.MimeTypes, []string{"image/png", "image/jpeg"}) {
			t.Fatalf("missing attachment policy: %+v (%v)", policy, err)
		}
		input["attachments"] = []map[string]string{{"type": "image", "mime_type": "image/png", "base64": fixtureManagedPNG(t)}}
	}
	if mcpAppLive {
		releaseSSE()
	}
	if err := json.Unmarshal(call(c, "agent", input), &accepted); err != nil || accepted.RunID == "" {
		t.Fatal("agent did not accept run")
	}
	var preview metiqclient.ChatPreview
	var mcpApp gatewayws.McpAppViewCreatedPayload
	reasoningSeen := false
	capturedEvents := map[string]bool{}
	for !preview.Terminal {
		select {
		case ev, ok := <-events.Events:
			if !ok {
				t.Fatalf("stream closed: %+v", events.State())
			}
			if ev.Name != "chat" {
				if mcpAppLive && ev.Name == gatewayws.EventMcpAppViewCreated {
					if err := json.Unmarshal(ev.Payload, &mcpApp); err != nil {
						t.Fatal(err)
					}
				}
				if reasoningLive && ev.Name == "thinking.delta" {
					var payload gatewayws.ThinkingDeltaPayload
					if err := json.Unmarshal(ev.Payload, &payload); err != nil || payload.RunID != accepted.RunID ||
						payload.SessionKey != "contract-live" || payload.TurnID == "" || payload.Text != "fixture reasoning" || preview.Last.RunID != accepted.RunID {
						t.Fatalf("reasoning event not correlated to the preceding chat run: %+v (%v)", payload, err)
					}
					reasoningSeen = true
				}
				if capture != nil {
					switch ev.Name {
					case "thinking.delta", "tool.start", "tool.progress", "tool.result", "tool.error":
						capture.event(ev.Name, ev.Payload)
						capturedEvents[ev.Name] = true
					}
				}
				continue
			}
			validate("Chat", ev.Payload)
			if capture != nil {
				capture.event(ev.Name, ev.Payload)
			}
			chat, err := metiqclient.DecodeChatEvent(ev)
			if err != nil {
				t.Fatal(err)
			}
			if chat.RunID == accepted.RunID {
				preview.Apply(chat)
				if chat.State == "delta" && preview.Text == "contract " {
					if capture != nil {
						call(c, "chat.history", map[string]any{"sessionKey": "contract-live"})
					}
					if steeringLive && observedTarget.Target.RunID == "" {
						raw := call(c, "sessions.steerTarget", map[string]any{"sessionKey": "contract-live"})
						if err := json.Unmarshal(raw, &observedTarget); err != nil || observedTarget.Target.RunID != accepted.RunID || observedTarget.Target.SessionID == "" {
							t.Fatalf("active steering target did not identify the observed run: %s (%v)", raw, err)
						}
					}
					releaseSSE()
				}
			}
		case <-ctx.Done():
			t.Fatal("no chat terminal")
		}
	}
	if mcpAppLive {
		checkDesktopMcpAppLive(t, ctx, c, events, mcpApp, clockCalls)
		return
	}
	if steeringLive {
		var receipt struct {
			Status, Reason, RunID, InputID string
			ReceiptPersisted               bool
		}
		raw := call(c, "sessions.steerActive", map[string]any{"sessionKey": "contract-live", "sessionId": observedTarget.Target.SessionID,
			"runId": observedTarget.Target.RunID, "idempotencyKey": "late-desktop-steer", "message": "Do not start a successor"})
		if err := json.Unmarshal(raw, &receipt); err != nil || receipt.Status != "rejected" || receipt.Reason != "stale_run" ||
			receipt.RunID != accepted.RunID || receipt.InputID != "late-desktop-steer" || receipt.ReceiptPersisted {
			t.Fatalf("steering race did not reject the finished target: %s (%v)", raw, err)
		}
	}
	if reasoningLive && !reasoningSeen {
		t.Fatal("missing correlated reasoning event")
	}
	if preview.Last.State != "final" || preview.Text != "contract ok" {
		t.Fatalf("unexpected chat preview %+v", preview)
	}
	if capture != nil {
		for _, event := range []string{"tool.start", "tool.progress", "tool.result", "tool.error"} {
			if !capturedEvents[event] {
				t.Errorf("fixture turn did not emit %s", event)
			}
		}
		var history struct {
			OlderCursor string `json:"olderCursor"`
		}
		if err := json.Unmarshal(call(c, "chat.history", map[string]any{"sessionKey": "contract-live", "limit": 1}), &history); err != nil {
			t.Fatal(err)
		}
		if history.OlderCursor != "" {
			call(c, "chat.history", map[string]any{"sessionKey": "contract-live", "beforeCursor": history.OlderCursor, "limit": 1})
		}
	}
	c.Close()
	var requested struct{ ID string }
	if err := json.Unmarshal(call(issuer, "exec.approval.request", map[string]any{"command": "/bin/echo fixture", "command_argv": []string{"/bin/echo", "fixture"}, "timeout_ms": 30000}), &requested); err != nil || requested.ID == "" {
		t.Fatal("missing server-assigned approval ID")
	}
	approval := requested.ID
	token, err := os.ReadFile(vault)
	if err != nil {
		t.Fatal(err)
	}
	c = dial(metiqclient.Credentials{DeviceToken: string(token)}, grants, nil)
	events = subscribe(c)
	var pending []struct{ ID string }
	if err := json.Unmarshal(validate("ApprovalListResult", call(c, "exec.approval.list", map[string]any{})), &pending); err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(pending, func(p struct{ ID string }) bool { return p.ID == approval }) {
		t.Fatal("reconnect omitted offline approval")
	}
	if os.Getenv("METIQ_W83_LIVE") == "1" {
		if expected := os.Getenv("METIQ_W83_EXPECT_BUILD"); expected == "" || c.Features().ServerVersion != expected {
			t.Fatalf("W8.3 expected stamped daemon build %q, got %q", expected, c.Features().ServerVersion)
		}
		validate("SessionsListResult", call(c, "sessions.list", map[string]any{"limit": 5}))
		call(c, "chat.history", map[string]any{"sessionKey": "contract-live"})
		limited := dial(metiqclient.Credentials{DeviceToken: string(token)}, []string{protocol.MethodScopeOperatorRead}, nil)
		_, err := limited.Call(ctx, "exec.approval.list", json.RawMessage(`{}`))
		var denied *metiqclient.GatewayError
		if !errors.As(err, &denied) || !strings.Contains(string(denied.Details), "METHOD_SCOPE_REQUIRED") {
			t.Fatalf("W8.3 read-only approval list: wanted gateway scope denial, got %#v", err)
		}
		t.Log("W8.3 live: approval snapshot, recent sessions and session history usable; approval read denied without approval scope")
	}
	validate("ApprovalResolveResult", call(c, "exec.approval.resolve", map[string]any{"id": approval, "decision": "deny"}))
	select {
	case ev, ok := <-events.Events:
		if !ok || ev.Name != "exec.approval.resolved" {
			t.Fatalf("missing resolve event: %s", ev.Name)
		}
		validate("ApprovalResolved", ev.Payload)
		if capture != nil {
			capture.event(ev.Name, ev.Payload)
		}
		var p struct{ ID, Decision string }
		if err := json.Unmarshal(ev.Payload, &p); err != nil || p.ID != approval || p.Decision != "deny" {
			t.Fatalf("wrong resolve event: %s", ev.Payload)
		}
	case <-ctx.Done():
		t.Fatal("no approval resolution")
	}
	if capture == nil {
		// The issuer is a different connection from the paired reviewer that
		// just denied this request. Its stale copy cannot overwrite the decision.
		_, err := issuer.Call(ctx, "exec.approval.resolve", setupParams(t, map[string]any{"id": approval, "decision": "allow-once"}))
		var rejected *metiqclient.GatewayError
		if !errors.As(err, &rejected) || !strings.Contains(rejected.Message, "already resolved") {
			t.Fatalf("G7 expected stale approval rejection, got %v", err)
		}
		pending = nil
		if err := json.Unmarshal(call(c, "exec.approval.list", map[string]any{}), &pending); err != nil ||
			slices.ContainsFunc(pending, func(p struct{ ID string }) bool { return p.ID == approval }) {
			t.Fatalf("G7 resolved approval still pending: %v", err)
		}
		t.Log("G7 live: approval resolved by another connection is no longer pending and cannot be decided again")
	}
	if inboxLive {
		topic := []string{"plugin.approval.requested", "plugin.approval.resolved", "question.requested", "question.resolved", "operator.input.requested", "operator.input.resolved"}
		inbox, err := issuer.Subscribe(ctx, metiqclient.SubscriptionSpec{Events: topic})
		if err != nil {
			t.Fatal(err)
		}
		defer inbox.Close()
		awaitInbox := func(event, id string) {
			select {
			case push := <-inbox.Events:
				var row struct{ ID string }
				if push.Name != event || json.Unmarshal(push.Payload, &row) != nil || row.ID != id {
					t.Fatalf("wanted %s %s, got %s %s", event, id, push.Name, push.Payload)
				}
			case <-ctx.Done():
				t.Fatalf("missing %s: %v", event, ctx.Err())
			}
		}
		var plugin struct{ ID string }
		if err := json.Unmarshal(call(issuer, "plugin.approval.request", map[string]any{"pluginId": "fixture", "action": "fixture.action", "reason": "Synthetic decision"}), &plugin); err != nil || plugin.ID == "" {
			t.Fatalf("could not create plugin approval: %v", err)
		}
		awaitInbox("plugin.approval.requested", plugin.ID)
		if listed := call(issuer, "plugin.approval.list", map[string]any{}); !strings.Contains(string(listed), plugin.ID) {
			t.Fatal("missing pending plugin approval")
		}
		if _, err := c.Call(ctx, "plugin.approval.resolve", setupParams(t, map[string]any{"id": plugin.ID, "decision": "deny"})); err == nil {
			t.Fatal("non-admin resolved plugin approval")
		}
		call(issuer, "plugin.approval.resolve", map[string]any{"id": plugin.ID, "decision": "deny"})
		awaitInbox("plugin.approval.resolved", plugin.ID)
		var question struct{ ID string }
		prompt := map[string]any{"questions": []any{map[string]any{"questionId": "fixture", "header": "Fixture", "question": "Continue?", "options": []any{map[string]any{"label": "Yes"}, map[string]any{"label": "No"}}}}}
		if err := json.Unmarshal(call(issuer, "question.request", prompt), &question); err != nil || question.ID == "" {
			t.Fatalf("could not create question: %v", err)
		}
		awaitInbox("question.requested", question.ID)
		if listed := call(c, "question.list", map[string]any{}); !strings.Contains(string(listed), question.ID) {
			t.Fatal("missing pending question")
		}
		call(c, "question.resolve", map[string]any{"id": question.ID, "answers": map[string]any{"answers": map[string]any{"fixture": []string{"Yes"}}}})
		awaitInbox("question.resolved", question.ID)
		validate("OperatorInputListResult", call(c, "operator.input.list", map[string]any{}))
		if _, err := c.Call(ctx, "operator.input.resolve", json.RawMessage(`{"id":"not-current","action":"accept"}`)); err == nil {
			t.Fatal("operator input accepted an unknown ID")
		}
	}
	validate("SessionsListResult", call(c, "sessions.list", map[string]any{"limit": 10}))
	legacy := dial(metiqclient.Credentials{DeviceToken: string(token)}, grants, nil, [2]int{1, 3})
	if legacy.Features().Protocol != 3 {
		t.Fatal("daemon no longer negotiates legacy CLI v3")
	}
	validate("SessionsListResult", call(legacy, "sessions.list", map[string]any{"limit": 10}))
	if os.Getenv("METIQ_CONNECTIONS_STATUS_LIVE") == "1" {
		checkStatus := func(want bool) {
			t.Helper()
			var snapshot struct {
				Channels []struct {
					Channel   string `json:"channel"`
					LoggedOut bool   `json:"logged_out"`
				} `json:"channels"`
			}
			if err := json.Unmarshal(call(c, "channels.status", map[string]any{}), &snapshot); err != nil {
				t.Fatal(err)
			}
			for _, channel := range snapshot.Channels {
				if channel.Channel == "nostr" && channel.LoggedOut == want {
					return
				}
			}
			t.Fatalf("Nostr logout projection did not become %t: %+v", want, snapshot)
		}
		const event = "channels.status.changed"
		sub, err := c.Subscribe(ctx, metiqclient.SubscriptionSpec{Events: []string{event}})
		if err != nil {
			t.Fatal(err)
		}
		defer sub.Close()
		checkStatus(false)
		call(issuer, "channels.logout", map[string]any{"channel": "nostr"})
		select {
		case push, ok := <-sub.Events:
			if !ok || push.Name != event {
				t.Fatalf("expected %s, got %s", event, push.Name)
			}
			if capture != nil {
				capture.event(push.Name, push.Payload)
			}
			checkStatus(true)
			t.Log("paired operator received channel invalidation after real Nostr logout and reread changed status")
		case <-ctx.Done():
			t.Fatal("no channel invalidation after real logout")
		}
	}

	if flooded != nil {
		terminal.afterChat(flooded, floodedID)
		terminal.replay()
		if os.Getenv("METIQ_W99_LIVE_ROOT") != "" {
			terminal.review(c, root)
		}
	}
	if os.Getenv("METIQ_W910_LIVE_ROOT") != "" {
		verifyDesktopReview(t, ctx, c, func() *metiqclient.Client {
			return dial(metiqclient.Credentials{Token: "contract-fixture-shared"},
				append(slices.Clone(grants), protocol.MethodScopeOperatorAdmin), nil)
		}, root)
	}
	if os.Getenv("METIQ_W73_LIVE") != "" {
		admin := dial(metiqclient.Credentials{Token: "contract-fixture-shared"},
			append(slices.Clone(grants), protocol.MethodScopeOperatorAdmin), nil)
		verifyDesktopCapabilities(ctx, t, admin, root)
	}
	if os.Getenv("METIQ_W75_LIVE") == "1" {
		admin := dial(metiqclient.Credentials{Token: "contract-fixture-shared"},
			append(slices.Clone(grants), protocol.MethodScopeOperatorAdmin), nil)
		reader := dial(metiqclient.Credentials{Token: "contract-fixture-shared"}, []string{protocol.MethodScopeOperatorRead}, nil)
		verifyDesktopTasks(ctx, t, admin, reader, filepath.Join(root, "workspace"))
	}
	if os.Getenv("METIQ_W75_SUBAGENTS_LIVE") == "1" {
		admin := dial(metiqclient.Credentials{Token: "contract-fixture-shared"},
			append(slices.Clone(grants), protocol.MethodScopeOperatorAdmin), nil)
		reader := dial(metiqclient.Credentials{Token: "contract-fixture-shared"}, []string{protocol.MethodScopeOperatorRead}, nil)
		verifyDesktopSubagents(ctx, t, admin, reader)
	}
	if os.Getenv("METIQ_W76_LIVE") != "" {
		admin := dial(metiqclient.Credentials{Token: "contract-fixture-shared"},
			append(slices.Clone(grants), protocol.MethodScopeOperatorAdmin), nil)
		verifyDesktopManagement(ctx, t, admin, filepath.Join(root, "workspace"))
	}
	if pairingLive {
		testConnectionsPairing(t, ctx, "ws://"+addr+"/ws", c)
	}

	if settingsLive {
		verifyDesktopSettings(ctx, t, c, func() *metiqclient.Client {
			return dial(metiqclient.Credentials{Token: "contract-fixture-shared"},
				append(slices.Clone(grants), protocol.MethodScopeOperatorAdmin), nil)
		}, cfgPath)
	}
	if capture != nil {
		runDesktopCapture(ctx, capture, issuer, c, func() *metiqclient.Client {
			return dial(metiqclient.Credentials{Token: "contract-fixture-shared"}, append(slices.Clone(grants), protocol.MethodScopeOperatorAdmin), nil)
		}, provider.URL, filepath.Join(root, "workspace"), deviceID)
	}
}
