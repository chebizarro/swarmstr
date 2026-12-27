package installer

import (
	"bufio"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestWindowsUninstallRejectsRunningLauncher(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	prefix := t.TempDir()
	dir := filepath.Join(prefix, "bin")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(dir, "metiq.exe")
	if err := copyFile(dst, self, 0755); err != nil {
		t.Fatal(err)
	}
	child := exec.CommandContext(t.Context(), dst, "installer-fixture-hold")
	in, err := child.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := child.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { in.Close(); child.Wait() }()
	line, err := bufio.NewReader(out).ReadString('\n')
	if err != nil || line != "ready\n" {
		t.Fatalf("launcher did not start: %q %v", line, err)
	}
	if err := checkUninstallOrigin(prefix, dst); err == nil {
		t.Fatal("uninstall did not reject a running installed CLI")
	}
	if _, err := os.Stat(dst); err != nil {
		t.Fatal(err)
	}
	if err := checkUninstallOrigin(prefix, self); err != nil {
		t.Fatal(err)
	}
}
