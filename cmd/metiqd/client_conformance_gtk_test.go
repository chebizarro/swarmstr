package main

import (
	"bufio"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func runGTKSmoke(t *testing.T, ctx context.Context, binary, endpoint, bootstrap string, isolated []string, releaseSSE func()) {
	t.Helper()
	if !filepath.IsAbs(binary) {
		t.Fatal("GTK smoke executable must be absolute")
	}
	// The temporary-directory path can contain OS aliases such as /var on Darwin.
	// Production bootstrap opening rejects all symlink components.
	bootstrap, err := filepath.EvalSymlinks(bootstrap)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, binary)
	cmd.Env = append(append([]string(nil), isolated...),
		"METIQ_SMOKE_ENDPOINT="+endpoint,
		"METIQ_SMOKE_BOOTSTRAP="+bootstrap,
		"GTK_A11Y=none", "GSETTINGS_BACKEND=memory", "G_DEBUG=fatal-criticals",
		"GSK_RENDERER=cairo",
	)
	if os.Getenv("METIQ_SMOKE_G7") == "1" {
		cmd.Env = append(cmd.Env, "METIQ_SMOKE_G7=1")
	}
	for _, k := range []string{"DISPLAY", "XAUTHORITY", "DBUS_SESSION_BUS_ADDRESS", "XDG_RUNTIME_DIR"} {
		if v, ok := os.LookupEnv(k); ok {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	want := []string{"paired and subscribed", "provisional reply rendered", "terminal reply rendered"}
	if os.Getenv("METIQ_SMOKE_G7") == "1" {
		want = append(want, "G7 management pages read (loopback fixtures)")
	}
	i := 0
	lines := bufio.NewScanner(stdout)
	for lines.Scan() {
		line := lines.Text()
		t.Logf("GTK: %s", line)
		if i < len(want) && line == want[i] {
			i++
			if i == 2 {
				releaseSSE()
			}
		}
	}
	scanErr := lines.Err()
	if err := cmd.Wait(); err != nil {
		t.Fatalf("GTK smoke: %v; completed %d/%d states\n%s", err, i, len(want), stderr.String())
	}
	if scanErr != nil || i != len(want) {
		t.Fatalf("GTK smoke incomplete: %v; completed %d/%d states\n%s", scanErr, i, len(want), stderr.String())
	}
}
