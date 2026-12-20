//go:build darwin || (linux && (amd64 || arm64))

package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
	"time"
)

func testNativeDriver() string {
	if runtime.GOOS == "darwin" {
		return "seatbelt"
	}
	return "bwrap"
}

func TestSandboxDriverFailsClosed(t *testing.T) {
	name := testNativeDriver()
	if _, err := ResolveBackend(name); err != nil {
		t.Fatal(err)
	}
	for _, cfg := range []Config{{AllowNetwork: true}, {EgressEnforced: true}, {PidsLimit: 1}, {PersistentRuntime: true}, {WorkspaceDir: "/"}, {WorkspaceAccess: "read_write"}, {WritableRootFS: true}} {
		cfg.Driver = name
		if runner, err := New(cfg); err == nil || runner != nil {
			t.Fatalf("accepted unsupported profile: %+v", cfg)
		}
	}
	d := nativeDriver{name: "missing-launcher", run: func(context.Context, Config, []string, string, func(*exec.Cmd) (Result, error)) (Result, error) {
		return Result{}, os.ErrNotExist
	}}
	if runner, err := d.New(Config{}); err == nil || runner != nil {
		t.Fatal("unavailable launcher fell back")
	}
}

func TestNativeSandboxContainment(t *testing.T) {
	name := testNativeDriver()
	// Require the Darwin gate here; Linux builds can run unit tests on hosts
	// without bubblewrap, but a qualification run must not skip this test.
	if name == "bwrap" {
		if _, err := os.Stat("/usr/bin/bwrap"); os.IsNotExist(err) {
			t.Skip("bubblewrap not installed")
		}
	}
	host := t.TempDir()
	ws := filepath.Join(host, "workspace")
	if err := os.Mkdir(ws, 0700); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(host, "outside")
	if err := os.WriteFile(secret, []byte("host only"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(ws, "alias")); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	src, err := os.Open(exe)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	dst, err := os.OpenFile(filepath.Join(ws, "probe"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0700)
	if err != nil {
		t.Fatal(err)
	}
	_, copyErr := io.Copy(dst, src)
	closeErr := dst.Close()
	if copyErr != nil || closeErr != nil {
		t.Fatal(copyErr, closeErr)
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	t.Setenv("METIQ_SANDBOX_TEST_INHERITED", "not-for-workloads")
	for _, mode := range []string{"read_only", "read_write"} {
		t.Run(mode, func(t *testing.T) {
			r, err := New(Config{Driver: name, WorkspaceDir: ws, WorkspaceAccess: mode, TimeoutSeconds: 10})
			if err != nil {
				t.Fatal(err)
			}
			cmd := []string{"./probe", "-test.run=^TestNativeSandboxProbe$", "--", mode, secret, listener.Addr().String()}
			res, err := r.Run(context.Background(), cmd, nil, "")
			if err != nil || res.ExitCode != 0 || res.TimedOut || res.Stdout != "confined\nPASS\n" {
				t.Fatalf("result=%+v err=%v", res, err)
			}
			if _, err := r.Run(context.Background(), cmd, nil, host); err == nil {
				t.Fatal("outside workdir accepted")
			}
		})
	}
}

func TestNativeSandboxProbe(t *testing.T) {
	if len(os.Args) != 6 || os.Args[2] != "--" {
		return
	}
	mode, outside, endpoint := os.Args[3], os.Args[4], os.Args[5]
	for _, p := range []string{outside, "alias"} {
		if _, err := os.ReadFile(p); err == nil {
			t.Fatal("outside data readable")
		}
		if f, err := os.OpenFile(p, os.O_WRONLY, 0); err == nil {
			f.Close()
			t.Fatal("outside data writable")
		}
	}
	if _, err := os.ReadFile("probe"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("created", nil, 0600); (err == nil) != (mode == "read_write") {
		t.Fatalf("workspace permission: %v", err)
	}
	for _, env := range []string{"HOME", "TMPDIR"} {
		root := os.Getenv(env)
		if !filepath.IsAbs(root) {
			t.Fatalf("missing isolated %s", env)
		}
		if err := os.WriteFile(filepath.Join(root, "probe-"+env), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if os.Getenv("METIQ_SANDBOX_TEST_INHERITED") != "" {
		t.Fatal("inherited environment")
	}
	conn, err := net.DialTimeout("tcp4", endpoint, time.Second)
	if err == nil {
		conn.Close()
		t.Fatal("host TCP reachable")
	}
	if !errors.Is(err, syscall.EPERM) && !errors.Is(err, syscall.EACCES) {
		t.Fatalf("expected a sandbox denial, got %v", err)
	}
	if e, ok := err.(net.Error); ok && e.Timeout() {
		t.Fatal("egress check timed out rather than receiving a denial")
	}
	fmt.Println("confined")
}
