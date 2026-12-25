//go:build darwin

package main

import (
	"bufio"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestMacOSOutboxAmbiguousNeverReplaysAfterProcessDeath(t *testing.T) {
	app := os.Getenv("METIQ_MACOS_OUTBOX_PROCESS_APP")
	if app == "" {
		t.Skip("set METIQ_MACOS_OUTBOX_PROCESS_APP to the debug MetiqApp executable")
	}
	if !filepath.IsAbs(app) {
		t.Fatal("fixture app path must be absolute")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	root := t.TempDir()
	child := func(phase string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, app, "--isolated-smoke", "outbox-process-child", root, phase)
		cmd.Dir = root
		cmd.Env = []string{"HOME=" + root, "TMPDIR=" + root, "PATH=/usr/bin:/bin"}
		return cmd
	}
	sender := child("send")
	sender.Stderr = os.Stderr
	stdin, err := sender.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()
	stdout, err := sender.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := sender.Start(); err != nil {
		t.Fatal(err)
	}
	line, readErr := bufio.NewReader(stdout).ReadString('\n')
	killErr := sender.Process.Kill()
	exitErr := sender.Wait()
	if readErr != nil || killErr != nil {
		t.Fatalf("sender did not reach crash barrier: read %v, kill %v, exit %v", readErr, killErr, exitErr)
	}
	var killed *exec.ExitError
	if !errors.As(exitErr, &killed) || killed.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
		t.Fatalf("expected SIGKILL: %v", exitErr)
	}
	recovery := child(strings.TrimSpace(line))
	if out, err := recovery.CombinedOutput(); err != nil || string(out) != "status\nstatus\n" {
		t.Fatalf("outbox recovery: %v\n%s", err, out)
	}
}
