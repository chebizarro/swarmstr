package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"metiq/internal/daemonservice"
	"metiq/internal/gateway/methods"
	"metiq/internal/gateway/protocol"
	"metiq/internal/store/state"
	"metiq/pkg/metiqclient"
)

func buildDesktopFixtureDaemon(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "metiqd.exe")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if out, err := exec.CommandContext(ctx, "go", "build", "-o", path, ".").CombinedOutput(); err != nil {
		t.Fatalf("build fixture daemon: %v: %s", err, out)
	}
	return path
}

type desktopFixture struct {
	t                                 *testing.T
	ctx                               context.Context
	home, boot, config, relay, binary string
}

func newDesktopFixture(t *testing.T, binary, gatewayAddr string) desktopFixture {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	t.Cleanup(cancel)
	relay := newLocalNostrRelay(t)
	t.Cleanup(relay.Close)
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir := daemonservice.StateDir(home)
	if err := prepareDesktopPaths(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	f := desktopFixture{t: t, ctx: ctx, home: home, boot: filepath.Join(dir, "bootstrap.json"), config: filepath.Join(dir, "config.json"), relay: relay.URL(), binary: binary}
	draft := map[string]any{
		"admin_listen_addr": "127.0.0.1:0", "gateway_ws_listen_addr": gatewayAddr,
		"secret_backend": map[string]string{"type": "none"},
	}
	if err := writeJSONAtomic0600(f.boot, draft); err != nil {
		t.Fatal(err)
	}
	ownDesktopTestFile(t, f.boot)
	return f
}

type desktopChild struct {
	t       *testing.T
	cmd     *exec.Cmd
	lease   *os.File
	scanner *bufio.Scanner
	done    chan struct{}
	err     error
	logPath string
}

func (f desktopFixture) start(handoff bool, extra ...string) *desktopChild {
	t := f.t
	t.Helper()
	args := append([]string{"--bootstrap", f.boot, "--config", f.config}, extra...)
	cmd := exec.CommandContext(f.ctx, f.binary, args...)
	cmd.Dir = f.home
	vars := map[string]string{"HOME": f.home, "USERPROFILE": f.home, "XDG_CONFIG_HOME": f.home, "XDG_STATE_HOME": f.home,
		"XDG_CACHE_HOME": f.home, "XDG_DATA_HOME": f.home, "TMPDIR": f.home, "TEMP": f.home, "TMP": f.home, "APPDATA": f.home, "LOCALAPPDATA": f.home,
		"METIQ_AGENT_PROVIDER": "http", "METIQ_AGENT_HTTP_URL": "http://127.0.0.1:1"}
	for _, name := range []string{"SYSTEMROOT", "WINDIR"} {
		if value := os.Getenv(name); value != "" {
			vars[name] = value
		}
	}
	for k, v := range vars {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	out, err := os.CreateTemp(f.home, "child-log-")
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	cmd.Stdout, cmd.Stderr = out, out
	c := &desktopChild{t: t, cmd: cmd, done: make(chan struct{}), logPath: out.Name()}
	if handoff {
		lifetime, lease := desktopTestPipe(t)
		reader, frames := desktopTestPipe(t)
		defer lifetime.Close()
		defer frames.Close()
		t.Cleanup(func() { lease.Close(); reader.Close() })
		inheritDesktopTestPipes(t, cmd, lifetime, frames)
		c.lease, c.scanner = lease, bufio.NewScanner(reader)
		c.scanner.Buffer(make([]byte, 512), 512)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { c.err = cmd.Wait(); close(c.done) }()
	t.Cleanup(func() {
		select {
		case <-c.done:
		default:
			_ = cmd.Process.Kill()
			<-c.done
		}
		if t.Failed() {
			t.Logf("fixture child exit: %v; log: %s", c.err, c.logs())
		}
	})
	return c
}
func (c *desktopChild) logs() string {
	b, _ := os.ReadFile(c.logPath)
	return string(b)
}
func (c *desktopChild) receive(kind string) desktopHandoffFrame {
	c.t.Helper()
	var frame desktopHandoffFrame
	if !c.scanner.Scan() || json.Unmarshal(c.scanner.Bytes(), &frame) != nil {
		c.t.Fatalf("missing or invalid %s frame: %v", kind, c.scanner.Err())
	}
	if frame.Version != 1 || frame.Type != kind {
		c.t.Fatalf("expected %s frame, got %s (%s)", kind, frame.Type, frame.Code)
	}
	return frame
}
func (c *desktopChild) stop() {
	c.t.Helper()
	c.lease.Close()
	<-c.done
	if c.err != nil {
		c.t.Fatalf("graceful close: %v", c.err)
	}
}
func (f desktopFixture) dial(endpoint string, creds metiqclient.Credentials, store func(context.Context, string) error) *metiqclient.Client {
	f.t.Helper()
	scopes := []string{protocol.MethodScopeOperatorRead}
	if creds.Token != "" {
		scopes = append(scopes, protocol.MethodScopeOperatorAdmin)
	}
	c, err := metiqclient.Dial(f.ctx, metiqclient.Options{
		Endpoint: endpoint, Client: metiqclient.ClientMetadata{ID: "desktop-handoff", Mode: "cli", Version: "test", Platform: "test"},
		Role: "operator", Scopes: scopes, DeviceSigner: bootstrapFixtureSigner(42),
		Credentials: func(context.Context) (metiqclient.Credentials, error) { return creds, nil }, StoreDeviceToken: store,
	})
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { c.Close() })
	return c
}
func (f desktopFixture) call(c *metiqclient.Client, method string, params any) map[string]any {
	f.t.Helper()
	raw, err := c.Call(f.ctx, method, setupParams(f.t, params))
	if err != nil {
		f.t.Fatalf("%s: %v", method, err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		f.t.Fatal(err)
	}
	return out
}
func (f desktopFixture) setup(frame desktopHandoffFrame) *metiqclient.Client {
	f.t.Helper()
	if frame.SetupToken == "" {
		f.t.Fatal("setup token missing")
	}
	return f.dial(frame.Endpoint, metiqclient.Credentials{Token: frame.SetupToken}, nil)
}
func (f desktopFixture) assertPrivate(c *desktopChild, token string) {
	f.t.Helper()
	if strings.Contains(c.logs(), token) || strings.Contains(c.logs(), "FIRST-RUN SETUP TOKEN") ||
		strings.Contains(strings.Join(c.cmd.Args, " "), token) || strings.Contains(strings.Join(c.cmd.Env, " "), token) {
		f.t.Fatal("setup credential escaped the private handoff")
	}
	raw, err := os.ReadFile(defaultOnboardingStatePath(f.boot))
	if err != nil || strings.Contains(string(raw), token) {
		f.t.Fatal("invalid or non-private durable onboarding record")
	}
}
func TestDesktopSetupHandoffResume(t *testing.T) {
	f := newDesktopFixture(t, buildDesktopFixtureDaemon(t), "127.0.0.1:0")
	first := f.start(true)
	frame := first.receive("setup")
	c := f.setup(frame)
	f.call(c, methods.MethodSetupAuthStart, methods.SetupAuthStartRequest{SetupToken: frame.SetupToken, Mode: "generate"})
	concurrent := f.start(true)
	if got := concurrent.receive("failure"); got.Code != "state_unavailable" {
		t.Fatalf("unexpected lock failure code: %s", got.Code)
	}
	<-concurrent.done
	if concurrent.err == nil {
		t.Fatal("concurrent instance did not fail")
	}
	first.stop() // Parent death and explicit close both drop the final pipe writer.
	f.assertPrivate(first, frame.SetupToken)
	next := f.start(true)
	resumed := next.receive("setup")
	if frame.SetupToken == resumed.SetupToken {
		t.Fatal("token was not rotated")
	}
	c = f.setup(resumed)
	if _, err := c.Call(f.ctx, methods.MethodSetupDetect, setupParams(t, methods.SetupTokenRequest{SetupToken: frame.SetupToken})); err == nil {
		t.Fatal("previous setup token accepted after restart")
	}
	detected := f.call(c, methods.MethodSetupDetect, methods.SetupTokenRequest{SetupToken: resumed.SetupToken})
	if detected["phase"] != "identity" || detected["identity_present"] != true {
		t.Fatalf("resume lost identity phase: %v", detected["phase"])
	}
	next.stop()
	f.assertPrivate(next, resumed.SetupToken)
}

func TestActivationResponsePrecedesHandoff(t *testing.T) {
	binary := buildDesktopFixtureDaemon(t)
	for _, occupied := range []bool{false, true} {
		t.Run(fmt.Sprintf("occupied=%t", occupied), func(t *testing.T) {
			addr := "127.0.0.1:0"
			if occupied {
				listener, err := net.Listen("tcp", addr)
				if err != nil {
					t.Fatal(err)
				}
				defer listener.Close()
				addr = listener.Addr().String()
			}
			f := newDesktopFixture(t, binary, addr)
			child := f.start(true)
			setup := child.receive("setup")
			c := f.setup(setup)
			f.call(c, methods.MethodSetupAuthStart, methods.SetupAuthStartRequest{SetupToken: setup.SetupToken, Mode: "generate"})
			f.call(c, methods.MethodSetupPrepareStart, methods.SetupPrepareStartRequest{
				SetupToken: setup.SetupToken, ReadRelays: []string{f.relay}, WriteRelays: []string{f.relay}, WorkspaceDir: filepath.Join(f.home, "workspace"),
				Providers: state.ProvidersConfig{"lmstudio": {Enabled: true, Model: "lmstudio/fixture", APIKey: "fixture", BaseURL: "http://127.0.0.1:1/v1"}},
			})
			params := methods.SetupTokenRequest{SetupToken: setup.SetupToken}
			if f.call(c, methods.MethodSetupVerify, params)["ready"] != true {
				t.Fatal("fixture setup verification failed")
			}
			if f.call(c, methods.MethodSetupActivate, params)["sealed"] != true {
				t.Fatal("missing activation receipt")
			}
			if occupied {
				if child.receive("failure").Code != "gateway_unavailable" {
					t.Fatal("missing gateway startup failure")
				}
				<-child.done
				if child.err == nil {
					t.Fatal("port conflict succeeded")
				}
			} else {
				gateway := child.receive("gateway")
				if gateway.Endpoint == setup.Endpoint || gateway.SetupToken != "" {
					t.Fatal("invalid gateway handoff")
				}
				boot, _, err := loadBootstrapDraft(f.boot)
				if err != nil {
					t.Fatal(err)
				}
				issuer := f.dial(gateway.Endpoint, metiqclient.Credentials{Token: boot.GatewayWSToken}, nil)
				pair := f.call(issuer, methods.MethodDevicePairCode, map[string]any{"scopes": []string{protocol.MethodScopeOperatorRead}})
				code, _ := pair["code"].(string)
				if code == "" {
					t.Fatal("missing pairing code")
				}
				var pairedToken string
				paired := f.dial(gateway.Endpoint, metiqclient.Credentials{BootstrapToken: code}, func(_ context.Context, s string) error { pairedToken = s; return nil })
				paired.Close()
				if pairedToken == "" {
					t.Fatal("missing paired token")
				}
				f.dial(gateway.Endpoint, metiqclient.Credentials{DeviceToken: pairedToken}, nil)
				child.stop()
			}
			f.assertPrivate(child, setup.SetupToken)
			old, err := os.ReadFile(defaultOnboardingStatePath(f.boot))
			if err != nil {
				t.Fatal(err)
			}
			sealed := f.start(true)
			if sealed.receive("failure").Code != "already_configured" {
				t.Fatal("sealed setup was not refused")
			}
			<-sealed.done
			now, err := os.ReadFile(defaultOnboardingStatePath(f.boot))
			if err != nil || string(old) != string(now) {
				t.Fatal("sealed state changed")
			}
		})
	}
}
