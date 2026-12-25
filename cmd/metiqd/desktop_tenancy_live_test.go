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
	"strings"
	"testing"
	"time"

	"metiq/internal/gateway/protocol"
	"metiq/pkg/metiqclient"
)

type tenancyFixture struct {
	ctx                             context.Context
	t                               *testing.T
	endpoint, token, id, agent, key string
	signer                          metiqclient.DeviceSigner
	client                          *metiqclient.Client
}

var tenancyScopes = []string{"operator.write", "operator.read"}

func (f tenancyFixture) dial(endpoint string, scopes []string, creds metiqclient.Credentials, store func(context.Context, string) error) (*metiqclient.Client, error) {
	return metiqclient.Dial(f.ctx, metiqclient.Options{MinProtocol: 4, MaxProtocol: 4, Endpoint: endpoint,
		Client: metiqclient.ClientMetadata{ID: "contract-live", Version: "test", Platform: "test", Mode: "cli"}, Role: "operator", Scopes: scopes, DeviceSigner: f.signer,
		Credentials: func(context.Context) (metiqclient.Credentials, error) { return creds, nil }, StoreDeviceToken: store})
}

func (f tenancyFixture) call(c *metiqclient.Client, method string, params any, dst any) json.RawMessage {
	f.t.Helper()
	raw, err := c.Call(f.ctx, method, setupParams(f.t, params))
	if err != nil {
		f.t.Fatalf("%s on %s: %v", method, f.agent, err)
	}
	if dst != nil {
		if err = json.Unmarshal(raw, dst); err != nil {
			f.t.Fatalf("%s: %v", method, err)
		}
	}
	return raw
}

func startTenancyFixture(t *testing.T, ctx context.Context, bin string, seed byte, label string) tenancyFixture {
	t.Helper()
	f := tenancyFixture{t: t, ctx: ctx, signer: bootstrapFixtureSigner(seed), agent: label, key: "session-" + label}
	root := t.TempDir()
	for _, dir := range []string{"home/.metiq", "workspace", "tmp"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	relay := newLocalNostrRelay(t)
	t.Cleanup(relay.Close)
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":%q},\"finish_reason\":null}]}\n\ndata: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n", label)
	}))
	t.Cleanup(provider.Close)
	pub, err := f.signer.PublicKey(ctx)
	if err != nil {
		t.Fatal(err)
	}
	shared := "fixture-" + label
	boot := setupParams(t, map[string]any{"private_key": randomSecretKeyHex(t), "relays": []string{relay.URL()}, "admin_listen_addr": "127.0.0.1:0", "gateway_ws_listen_addr": "127.0.0.1:0", "gateway_ws_token": shared, "secret_backend": map[string]string{"type": "none"}})
	bp, cp := filepath.Join(root, "home/.metiq/bootstrap.json"), filepath.Join(root, "home/.metiq/config.json")
	cfg := liveHarnessConfigJSONWithApprovals(relay.URL(), "lmstudio/contract-test", filepath.Join(root, "workspace"), true, protocol.DeviceIDFromRawPublicKey(pub), nil, []string{"my_identity"})
	cfg = strings.Replace(cfg, "http://localhost:1234/v1", provider.URL+"/v1", 1)
	cfg = strings.Replace(cfg, `"extra": {"approvals":`, `"extra": {"gateway":{"roles":{"reader":{"scopes":["operator.read"]}}},"approvals":`, 1)
	for path, data := range map[string][]byte{bp: boot, cp: []byte(cfg)} {
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	log := &conformanceDaemonLog{ready: make(chan struct{})}
	cmd := exec.Command(bin, "--bootstrap", bp, "--config", cp)
	cmd.Dir = root
	cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + filepath.Join(root, "home"), "XDG_CONFIG_HOME=" + filepath.Join(root, "config"), "XDG_STATE_HOME=" + filepath.Join(root, "state"), "XDG_CACHE_HOME=" + filepath.Join(root, "cache"), "XDG_DATA_HOME=" + filepath.Join(root, "data"), "TMPDIR=" + filepath.Join(root, "tmp"), "LANG=C", "LMSTUDIO_BASE_URL=" + provider.URL + "/v1"}
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	t.Cleanup(func() {
		_ = cmd.Process.Signal(os.Interrupt)
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("daemon %s: %v", label, err)
			}
		case <-time.After(5 * time.Second):
			_ = cmd.Process.Kill()
			<-done
			t.Errorf("daemon %s required forced shutdown", label)
		}
		if t.Failed() {
			t.Logf("%s daemon: %s", label, log)
		}
	})
	select {
	case <-log.ready:
	case err := <-done:
		done <- err
		t.Fatalf("daemon died before readiness: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	f.endpoint = "ws://" + log.addr + "/ws"
	issuer, err := f.dial(f.endpoint, []string{"operator.admin", "operator.read", "operator.write"}, metiqclient.Credentials{Token: shared}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { issuer.Close() })
	if build := os.Getenv("METIQ_W74_EXPECT_BUILD"); build != "" && issuer.Features().ServerVersion != build {
		t.Fatalf("hello build %q; want %q", issuer.Features().ServerVersion, build)
	}
	var pair struct{ Code string }
	f.call(issuer, "device.pair.code", map[string]any{"scopes": tenancyScopes}, &pair)
	f.client, err = f.dial(f.endpoint, tenancyScopes, metiqclient.Credentials{BootstrapToken: pair.Code}, func(_ context.Context, token string) error { f.token = token; return nil })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.client.Close() })
	var self struct{ Profile struct{ ID, Role string } }
	f.call(f.client, "users.self", map[string]any{}, &self)
	f.id = self.Profile.ID
	if f.id == "" || f.token == "" {
		t.Fatal("missing paired user or credential")
	}
	role := map[string]any{"profileId": f.id, "role": "reader"}
	if _, err = f.client.Call(ctx, "users.setRole", setupParams(t, role)); err == nil {
		t.Fatal("non-admin assigned role")
	}
	f.call(issuer, "users.setRole", role, nil)
	var users struct{ Profiles []struct{ ID, Role string } }
	f.call(issuer, "users.list", map[string]any{}, &users)
	found := false
	for _, user := range users.Profiles {
		found = found || user.ID == f.id && user.Role == "reader"
	}
	if !found {
		t.Fatal("configured role not listed")
	}
	role["role"] = nil
	cleared := f.call(issuer, "users.setRole", role, nil)
	if bytes.Contains(cleared, []byte(`"role":"reader"`)) {
		t.Fatal("role was not cleared")
	}
	f.call(issuer, "agents.create", map[string]string{"agent_id": f.agent, "name": label, "model": "lmstudio/contract-test"}, nil)
	if catalog := f.call(f.client, "agents.list", map[string]any{}, nil); !bytes.Contains(catalog, []byte(`"agent_id":"`+f.agent+`"`)) {
		t.Fatalf("missing catalog agent: %s", catalog)
	}
	f.call(issuer, "sessions.create", map[string]string{"key": f.key, "agentId": f.agent}, nil)
	return f
}

func TestDesktopTenancyLive(t *testing.T) {
	bin := os.Getenv("METIQ_CONFORMANCE_DAEMON")
	if os.Getenv("METIQ_W74_LIVE") != "1" || bin == "" {
		t.Skip("requires W7.4 standalone daemon fixture")
	}
	if !filepath.IsAbs(bin) {
		t.Fatal("fixture daemon binary must be absolute")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	// As the fixture also exercises the legacy chat ACL, use fixed device IDs
	// accepted by the existing control-admin config validator.
	a, b := startTenancyFixture(t, ctx, bin, 42, "w74-alpha"), startTenancyFixture(t, ctx, bin, 5, "w74-beta")
	if a.id == b.id {
		t.Fatal("pairing did not create distinct users")
	}
	for _, pair := range [][2]tenancyFixture{{a, b}, {b, a}} {
		own, other := pair[0], pair[1]
		foreign, err := own.dial(other.endpoint, tenancyScopes, metiqclient.Credentials{DeviceToken: own.token}, nil)
		if err == nil {
			foreign.Close()
			t.Fatal("foreign daemon accepted paired credential")
		}
		var rejection *metiqclient.GatewayError
		if !errors.As(err, &rejection) || !strings.Contains(string(rejection.Details), "DEVICE_AUTH_NOT_PAIRED") {
			t.Fatalf("expected foreign device denial, got %v", err)
		}
		if sessions := own.call(own.client, "sessions.list", map[string]any{}, nil); !bytes.Contains(sessions, []byte(own.key)) || bytes.Contains(sessions, []byte(other.key)) {
			t.Fatalf("foreign or missing session: %s", sessions)
		}
	}
	subs := make([]*metiqclient.Subscription, 0, 2)
	for _, f := range []tenancyFixture{a, b} {
		sub, err := f.client.Subscribe(ctx, metiqclient.SubscriptionSpec{Events: []string{"chat"}})
		if err != nil {
			t.Fatal(err)
		}
		defer sub.Close()
		subs = append(subs, sub)
	}
	for i, f := range []tenancyFixture{a, b} {
		params := map[string]string{"session_id": f.key, "agent_id": "main", "message": "Bound draft"}
		if _, err := f.client.Call(ctx, "agent", setupParams(t, params)); err == nil {
			t.Fatal("accepted mismatched explicit agent")
		}
		params["agent_id"] = f.agent
		var run struct {
			ID string `json:"run_id"`
		}
		f.call(f.client, "agent", params, &run)
		if run.ID == "" {
			t.Fatal("missing accepted run")
		}
		for done := false; !done; {
			select {
			case event, ok := <-subs[i].Events:
				if !ok {
					t.Fatal("subscription closed before terminal")
				}
				var chat struct {
					Session string `json:"sessionKey"`
					Run     string `json:"runId"`
					State   string
				}
				if err := json.Unmarshal(event.Payload, &chat); err != nil || chat.Session != f.key || chat.Run != run.ID {
					t.Fatalf("foreign or invalid event: %s (%v)", event.Payload, err)
				}
				if chat.State == "error" || chat.State == "aborted" {
					t.Fatalf("fixture run failed: %s", event.Payload)
				}
				done = chat.State == "final"
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		}
		if history := f.call(f.client, "chat.history", map[string]string{"sessionKey": f.key}, nil); !bytes.Contains(history, []byte(f.agent)) {
			t.Fatalf("wrong provider history: %s", history)
		}
	}
	t.Log("two standalone daemons: distinct users, foreign credential denial, isolated session catalogs and chat pushes, admin role set/clear, explicit agent assertion")
	if probe := os.Getenv("METIQ_W74_MACOS_PROBE"); probe != "" {
		if !filepath.IsAbs(probe) {
			t.Fatal("native probe must be an absolute executable path")
		}
		fixture := filepath.Join(t.TempDir(), "native-tenancy.json")
		payload := []map[string]any{
			{"endpoint": a.endpoint, "token": a.token, "agent": a.agent, "key": a.key, "seed": 42},
			{"endpoint": b.endpoint, "token": b.token, "agent": b.agent, "key": b.key, "seed": 5},
		}
		if err := os.WriteFile(fixture, setupParams(t, payload), 0600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(ctx, probe)
		cmd.Env = append(os.Environ(), "METIQ_W74_MACOS_FIXTURE="+fixture)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("native two-daemon probe: %v\n%s", err, out)
		}
		t.Logf("native two-daemon probe:\n%s", out)
		for i, f := range []tenancyFixture{a, b} {
			own, foreign := []byte("W74 native alpha canary"), []byte("W74 native beta canary")
			if i == 1 {
				own, foreign = foreign, own
			}
			history := f.call(f.client, "chat.history", map[string]string{"sessionKey": f.key}, nil)
			if !bytes.Contains(history, own) || bytes.Contains(history, foreign) || bytes.Contains(history, []byte("W74 stale foreign draft")) {
				t.Fatalf("wrong native draft history on %s: %s", f.agent, history)
			}
		}
	}
}
