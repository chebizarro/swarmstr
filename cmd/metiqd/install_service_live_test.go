package main

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestInstallerSystemdLive(t *testing.T) {
	if runtime.GOOS != "linux" || os.Getenv("METIQ_INSTALL_SYSTEMD_LIVE") != "1" {
		t.Skip("requires an unprivileged Linux user manager with no installed metiqd unit")
	}
	testInstallerNativeService(t)
}

func TestInstallerLaunchdLive(t *testing.T) {
	if runtime.GOOS != "darwin" || os.Getenv("METIQ_INSTALL_LAUNCHD_LIVE") != "1" {
		t.Skip("requires a macOS GUI launchd domain; uses a test-unique service label")
	}
	testInstallerNativeService(t)
}

func testInstallerNativeService(t *testing.T) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Fatal("requires an unprivileged user")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 18*time.Minute)
	defer cancel()
	relay := newLocalNostrRelay(t)
	defer relay.Close()
	admin, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := admin.Addr().String()
	if err := admin.Close(); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	boot := map[string]any{
		"private_key": randomSecretKeyHex(t), "relays": []string{relay.URL()},
		"admin_listen_addr": addr, "admin_token": "installer-test-token", "gateway_ws_listen_addr": "127.0.0.1:0",
		"gateway_ws_token": "installer-test-ws-token", "secret_backend": map[string]string{"type": "none"},
	}
	raw, err := json.Marshal(boot)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "bootstrap.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	cfg := liveHarnessConfigJSONWithApprovals(relay.URL(), "lmstudio/contract-test", dir, true, "", nil, []string{})
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, "python3", "-B", "scripts/release/installer-e2e.py")
	cmd.Dir = "../.."
	cmd.Env = append(os.Environ(), "METIQ_INSTALL_NATIVE_CONFIG="+dir)
	out, err := cmd.CombinedOutput()
	t.Log(string(out))
	if err != nil {
		t.Fatal(err)
	}
}
