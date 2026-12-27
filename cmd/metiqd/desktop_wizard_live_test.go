//go:build !windows

package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Exercises the exact helper IPC used by the native wizard, not a second
// implementation of the setup calls. The normal daemon restart is a supervisor
// fixture: this test never installs a host service or accesses an OS vault.
func TestDesktopWizardProviderAndSealedRecovery(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	bin := t.TempDir()
	for _, target := range []string{"metiq", "metiqd"} {
		args := []string{"build", "-o", filepath.Join(bin, target), "../" + target}
		if output, err := exec.CommandContext(ctx, "go", args...).CombinedOutput(); err != nil {
			t.Fatalf("build %s: %v: %s", target, err, output)
		}
	}
	var checks atomic.Int32
	var holdCheck atomic.Bool
	started, cancelled := make(chan struct{}), make(chan struct{})
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/chat/completions") {
			http.Error(w, "unexpected call", 404)
			return
		}
		if holdCheck.Load() {
			// Consume the body so net/http can observe a peer disconnect while
			// the fixture is blocked waiting to reply.
			if _, err := io.Copy(io.Discard, r.Body); err != nil {
				return
			}
			close(started)
			select {
			case <-r.Context().Done():
				close(cancelled)
			case <-ctx.Done():
			}
			return
		}
		checks.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"fixture","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}],"usage":{"prompt_tokens":4,"completion_tokens":1,"total_tokens":5}}`)
	}))
	defer provider.Close()
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer occupied.Close()
	f := newDesktopFixture(t, filepath.Join(bin, "metiqd"), occupied.Addr().String())
	t.Setenv("HOME", f.home)
	t.Setenv("XDG_CONFIG_HOME", f.home)
	t.Setenv("XDG_CACHE_HOME", f.home)
	t.Setenv("XDG_STATE_HOME", f.home)
	t.Setenv("XDG_DATA_HOME", f.home)
	t.Setenv("METIQ_AGENT_PROVIDER", "http")
	t.Setenv("METIQ_AGENT_HTTP_URL", "http://127.0.0.1:1")
	meta := filepath.Join(f.home, "desktop")
	type receipt struct{ Phase, Code, Binding, Endpoint, DeviceToken string }
	var send func(string, map[string]any, string, string)
	launch := func() (func(string, map[string]any, string, string) receipt, func()) {
		t.Helper()
		cmd := exec.CommandContext(ctx, filepath.Join(bin, "metiq"), "desktop-onboard", meta)
		in, e := cmd.StdinPipe()
		if e != nil {
			t.Fatal(e)
		}
		out, e := cmd.StdoutPipe()
		if e != nil {
			t.Fatal(e)
		}
		if e = cmd.Start(); e != nil {
			t.Fatal(e)
		}
		done := make(chan struct{})
		wait := func() {
			select {
			case <-done:
				return
			default:
			}
			in.Close()
			err := cmd.Wait()
			close(done)
			if err != nil && !t.Failed() {
				t.Errorf("wizard helper exit: %v", err)
			}
		}
		t.Cleanup(wait)
		enc, scan := json.NewEncoder(in), bufio.NewScanner(out)
		sendRequest := func(action string, params map[string]any, seed, token string) {
			t.Helper()
			if e := enc.Encode(map[string]any{"action": action, "params": params, "seed": seed, "deviceToken": token, "serviceRunning": action == "authenticate"}); e != nil {
				t.Fatal(e)
			}
		}
		send = sendRequest
		return func(action string, params map[string]any, seed, token string) receipt {
			t.Helper()
			sendRequest(action, params, seed, token)
			var result receipt
			if !scan.Scan() || json.Unmarshal(scan.Bytes(), &result) != nil || bytes.Contains(scan.Bytes(), []byte("setupToken")) {
				t.Fatalf("no safe response to %s: %v", action, scan.Err())
			}
			return result
		}, wait
	}
	expect := func(got receipt, phase, code string) {
		t.Helper()
		if got.Phase != phase || got.Code != code {
			t.Fatalf("wanted %s/%s, got %s/%s", phase, code, got.Phase, got.Code)
		}
	}
	call, stop := launch()
	expect(call("discover", nil, "", ""), "identity", "")
	// A second wizard cannot treat an occupied state lock as proof that
	// setup is complete, or take ownership from a running wizard.
	otherCall, otherStop := launch()
	expect(otherCall("discover", nil, "", ""), "recoverableFailure", "discovery")
	otherStop()
	stop()
	call, stop = launch()
	expect(call("discover", nil, "", ""), "identity", "")
	expect(call("identity", map[string]any{"mode": "generate"}, "", ""), "configuration", "")
	stop()
	call, stop = launch()
	expect(call("discover", nil, "", ""), "configuration", "")
	expect(call("configure", map[string]any{
		"read_relays": []string{f.relay}, "write_relays": []string{f.relay}, "workspace_dir": filepath.Join(f.home, "workspace"),
		"providers": map[string]any{"lmstudio": map[string]string{"api_key": "fixture", "model": "lmstudio/fixture", "base_url": provider.URL + "/v1"}},
	}, "", ""), "verifying", "")
	stop()
	call, stop = launch()
	expect(call("discover", nil, "", ""), "verifying", "")
	holdCheck.Store(true)
	send("verify", map[string]any{"consent": true}, "", "")
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("provider check did not start")
	}
	stop()
	select {
	case <-cancelled:
	case <-ctx.Done():
		t.Fatal("closing the wizard did not cancel the provider request")
	}
	holdCheck.Store(false)
	call, stop = launch()
	expect(call("discover", nil, "", ""), "verifying", "")
	expect(call("verify", map[string]any{"consent": true}, "", ""), "activating", "")
	if checks.Load() != 1 {
		t.Fatalf("expected one live provider request, got %d", checks.Load())
	}
	stop()
	verified, err := os.ReadFile(defaultOnboardingStatePath(f.boot))
	if err != nil {
		t.Fatal(err)
	}
	defer clear(verified)
	call, stop = launch()
	expect(call("discover", nil, "", ""), "activating", "")
	failure := call("activate", nil, "", "")
	expect(failure, "pairing", "activation")
	stop()
	committed, err := os.ReadFile(f.boot)
	if err != nil {
		t.Fatal(err)
	}
	// Replay the durable crash cut: both configs committed, but the old
	// verified state still present because the last atomic seal did not run.
	if err := writeJSONAtomic0600(defaultOnboardingStatePath(f.boot), json.RawMessage(verified)); err != nil {
		t.Fatal(err)
	}
	// A no-marker app must only offer to pair, and a still-occupied port
	// must not receive a bootstrap bearer even after a matching-marker resume.
	otherMeta := filepath.Join(f.home, "other-app")
	original := meta
	meta = otherMeta
	call, stop = launch()
	expect(call("discover", nil, "", ""), "existing", "")
	stop()
	meta = original
	call, stop = launch()
	resumed := call("discover", nil, "", "")
	expect(resumed, "pairing", "")
	if resumed.Binding == "" || resumed.Binding != failure.Binding {
		t.Fatal("activation marker did not preserve binding")
	}
	const seed = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="
	expect(call("pair", nil, seed, ""), "pairing", "pairing")
	if err := occupied.Close(); err != nil {
		t.Fatal(err)
	}
	got := call("pair", nil, seed, "")
	expect(got, "pairing", "")
	if got.DeviceToken == "" {
		t.Fatal("device credential missing")
	}
	expect(call("confirm", nil, seed, got.DeviceToken), "service", "")
	expect(call("release", nil, "", ""), "service", "")
	stop()
	// Treat release followed by no supervisor registration as a failed service
	// handoff; after app exit, the committed setup and stored device survive.
	after, err := os.ReadFile(f.boot)
	if err != nil || !bytes.Equal(committed, after) {
		t.Fatal("service failure changed committed bootstrap")
	}
	call, stop = launch()
	expect(call("discover", nil, "", ""), "pairing", "")
	expect(call("confirm", nil, seed, got.DeviceToken), "service", "")
	expect(call("release", nil, "", ""), "service", "")
	var bootstrap map[string]any
	if json.Unmarshal(committed, &bootstrap) != nil {
		t.Fatal("bad committed bootstrap")
	}
	identity := bootstrapIdentityFromFixture(t, f.boot)
	running := f.start(true, "--desktop-resume", identity)
	running.receive("gateway")
	expect(call("authenticate", nil, seed, got.DeviceToken), "ready", "")
	stop()
	meta = otherMeta
	call, stop = launch()
	existing := call("discover", nil, "", "")
	expect(existing, "existing", "")
	if existing.Endpoint != resumed.Endpoint || existing.Binding != "" {
		t.Fatal("unmanaged discovery did not return only the local endpoint")
	}
	expect(call("activate", nil, "", ""), "existing", "invalid-transition")
	expect(call("release", nil, "", ""), "existing", "invalid-transition")
	stop()
	after, err = os.ReadFile(f.boot)
	if err != nil || !bytes.Equal(committed, after) {
		t.Fatal("unmanaged discovery changed committed bootstrap")
	}
	meta = original
	call, stop = launch()
	expect(call("discover", nil, "", ""), "pairing", "")
	expect(call("authenticate", nil, seed, got.DeviceToken), "ready", "")
	stop()
	running.stop()
}

func bootstrapIdentityFromFixture(t *testing.T, path string) string {
	t.Helper()
	boot, _, err := loadBootstrapDraft(path)
	if err != nil {
		t.Fatal(err)
	}
	key := bootstrapIdentityPublicKey(boot)
	if key == "" {
		t.Fatal("fixture identity missing")
	}
	return key
}
