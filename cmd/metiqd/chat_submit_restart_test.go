//go:build unix

package main

import (
	"bufio"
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
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"metiq/internal/gateway/methods"
	"metiq/internal/gateway/protocol"
	"metiq/pkg/metiqclient"
)

func TestChatSubmitDaemonProcessRestart(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "metiqd")
	buildCtx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	build := exec.CommandContext(buildCtx, "go", "build", "-tags", "metiq_crash_test", "-o", bin, ".")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build test daemon: %v\n%s", err, output)
	}
	for _, tc := range []struct {
		stage         chatSubmitStage
		want          string
		before, total int32
	}{
		{submitBeforeClaim, "notFound", 0, 1},
		{submitAfterClaim, "unknown", 0, 0},
		{submitAfterLaunch, "accepted", 1, 1},
		{submitBeforeReply, "accepted", 1, 1},
	} {
		t.Run(string(tc.stage), func(t *testing.T) {
			testChatSubmitDaemonRestart(t, bin, tc.stage, tc.want, tc.before, tc.total)
		})
	}
}

func testChatSubmitDaemonRestart(t *testing.T, bin string, stage chatSubmitStage, want string, before, total int32) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	relay := newLocalNostrRelay(t)
	defer relay.Close()
	var launches atomic.Int32
	launched := make(chan struct{}, 1)
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		if launches.Add(1) == 1 {
			launched <- struct{}{}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"fixture reply\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer provider.Close()
	root := t.TempDir()
	for _, dir := range []string{"home/.metiq", "config", "state", "cache", "data", "workspace", "tmp"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	signer := bootstrapFixtureSigner(42)
	pub, err := signer.PublicKey(ctx)
	if err != nil {
		t.Fatal(err)
	}
	bootPath, cfgPath := filepath.Join(root, "home/.metiq/bootstrap.json"), filepath.Join(root, "home/.metiq/config.json")
	boot := setupParams(t, map[string]any{
		"private_key": randomSecretKeyHex(t), "relays": []string{relay.URL()},
		"admin_listen_addr": "127.0.0.1:0", "gateway_ws_listen_addr": "127.0.0.1:0",
		"gateway_ws_token": "restart-fixture-token", "secret_backend": map[string]string{"type": "none"},
	})
	cfg := liveHarnessConfigJSONWithApprovals(relay.URL(), "lmstudio/contract-test", filepath.Join(root, "workspace"), true, protocol.DeviceIDFromRawPublicKey(pub), nil, nil)
	cfg = strings.Replace(cfg, "http://localhost:1234/v1", provider.URL+"/v1", 1)
	for path, contents := range map[string][]byte{bootPath: boot, cfgPath: []byte(cfg)} {
		if err := os.WriteFile(path, contents, 0600); err != nil {
			t.Fatal(err)
		}
	}
	env := []string{"PATH=/usr/bin:/bin", "LANG=C", "LMSTUDIO_BASE_URL=" + provider.URL + "/v1",
		"HOME=" + filepath.Join(root, "home"), "XDG_CONFIG_HOME=" + filepath.Join(root, "config"), "XDG_STATE_HOME=" + filepath.Join(root, "state"),
		"XDG_CACHE_HOME=" + filepath.Join(root, "cache"), "XDG_DATA_HOME=" + filepath.Join(root, "data"), "TMPDIR=" + filepath.Join(root, "tmp")}
	start := func(point chatSubmitStage, barrier *os.File) (*exec.Cmd, <-chan error, string) {
		t.Helper()
		log := &conformanceDaemonLog{ready: make(chan struct{})}
		cmd := exec.CommandContext(ctx, bin, "--bootstrap", bootPath, "--config", cfgPath)
		cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr = root, env, log, log
		if barrier != nil {
			cmd.ExtraFiles = []*os.File{barrier}
			cmd.Env = append(append([]string(nil), env...), "METIQ_TEST_CHAT_SUBMIT_CRASH="+string(point))
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		exited := make(chan struct{})
		go func() { done <- cmd.Wait(); close(exited) }()
		t.Cleanup(func() {
			_ = cmd.Process.Kill()
			<-exited
			if t.Failed() {
				t.Logf("daemon tail: %s", log)
			}
		})
		select {
		case <-log.ready:
			if log.addr == "" {
				t.Fatal("daemon readiness had no address")
			}
		case err := <-done:
			t.Fatalf("daemon exited before readiness: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		return cmd, done, "ws://" + log.addr + "/ws"
	}
	scopes := []string{protocol.MethodScopeOperatorRead, protocol.MethodScopeOperatorWrite}
	dial := func(endpoint string, creds metiqclient.Credentials, scopes []string, save func(context.Context, string) error) *metiqclient.Client {
		t.Helper()
		fixture := bootstrapFixture{ctx: ctx, url: endpoint}
		client, err := fixture.dial(signer, scopes, creds, save)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { client.Close() })
		return client
	}
	call := func(c *metiqclient.Client, method string, params any, response any) {
		t.Helper()
		raw, err := c.Call(ctx, method, setupParams(t, params))
		if err != nil {
			t.Fatalf("%s: %v", method, err)
		}
		if err := json.Unmarshal(raw, response); err != nil {
			t.Fatalf("%s: %s: %v", method, raw, err)
		}
	}
	read, write, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	defer write.Close()
	crash, dead, url := start(stage, write)
	write.Close()
	// Reap before the relay/provider defers on early failures as well.
	defer crash.Process.Kill()
	admin := dial(url, metiqclient.Credentials{Token: "restart-fixture-token"}, []string{protocol.MethodScopeOperatorAdmin, protocol.MethodScopeOperatorRead, protocol.MethodScopeOperatorWrite, protocol.MethodScopeOperatorPairing}, nil)
	var pair struct{ Code string }
	call(admin, "device.pair.code", map[string]any{"scopes": scopes}, &pair)
	var created map[string]any
	call(admin, "sessions.create", map[string]string{"key": "restart-session"}, &created)
	var token string
	paired := dial(url, metiqclient.Credentials{BootstrapToken: pair.Code}, scopes, func(_ context.Context, value string) error { token = value; return nil })
	if token == "" {
		t.Fatal("pairing did not return a restart credential")
	}
	req := submitReq("restart-session", "process crash fixture", "")
	raw := setupParams(t, req)
	sent := make(chan error, 1)
	go func() { _, err := paired.Call(ctx, methods.MethodChatSubmit, raw); sent <- err }()
	paused := make(chan string, 1)
	go func() { line, _ := bufio.NewReader(read).ReadString('\n'); paused <- strings.TrimSpace(line) }()
	select {
	case point := <-paused:
		if point != string(stage) {
			t.Fatalf("wrong crash barrier: %q", point)
		}
	case err := <-sent:
		t.Fatalf("submit returned before SIGKILL: %v", err)
	case err := <-dead:
		t.Fatalf("daemon exited before SIGKILL: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	// Provider entry is downstream of writing the correlated user transcript.
	if before != 0 {
		select {
		case <-launched:
		case <-ctx.Done():
			t.Fatal("no provider launch before crash")
		}
	}
	if err := crash.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	var killed *exec.ExitError
	if err := <-dead; !errors.As(err, &killed) || killed.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
		t.Fatalf("expected SIGKILL, got %v", err)
	}
	if err := <-sent; err == nil {
		t.Fatal("received chat.submit reply despite killing at the barrier")
	}
	if n := launches.Load(); n != before {
		t.Fatalf("launches before restart: %d, want %d", n, before)
	}

	restarted, finished, url := start("", nil)
	defer restarted.Process.Kill()
	peer := dial(url, metiqclient.Credentials{DeviceToken: token}, scopes, nil)
	var status, dup methods.ChatSubmitReceipt
	call(peer, methods.MethodChatSubmitStatus, methods.ChatSubmitStatusRequest{ClientMessageID: req.ClientMessageID}, &status)
	if status.State != want || status.ClientMessageID != req.ClientMessageID || (status.RunID != "") != (want == "accepted") {
		t.Fatalf("restart receipt: %+v, want %s", status, want)
	}
	call(peer, methods.MethodChatSubmit, req, &dup)
	if want == "notFound" {
		if dup.State != "accepted" || dup.RunID == "" {
			t.Fatalf("unclaimed resubmit: %+v", dup)
		}
		select {
		case <-launched:
		case <-ctx.Done():
			t.Fatal("resubmit did not launch")
		}
	} else if dup != status {
		t.Fatalf("duplicate changed receipt: %+v vs %+v", dup, status)
	}
	var again methods.ChatSubmitReceipt
	call(peer, methods.MethodChatSubmit, req, &again)
	if again != dup {
		t.Fatalf("duplicate receipt changed: %+v vs %+v", again, dup)
	}
	if err := restarted.Process.Signal(os.Interrupt); err != nil {
		t.Fatal(err)
	}
	if err := <-finished; err != nil {
		t.Fatalf("restart shutdown: %v", err)
	}
	if n := launches.Load(); n != total {
		t.Fatalf("total launches: %d, want %d", n, total)
	}
	t.Logf("SIGKILL at %s; restarted receipt=%s; provider launches before/total=%d/%d", stage, status.State, before, total)
}
