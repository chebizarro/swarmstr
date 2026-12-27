//go:build windows

package commandanalysis

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestWindowsBindingPinsNativeImageWithoutPOSIXExecuteBits(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "approved.exe")
	// Use a real Windows image. Only the unchanged copy runs the test probe.
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	image, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, image, 0600); err != nil {
		t.Fatal(err)
	}
	req := ExecutionRequest{CWD: dir, Argv: []string{path, "-test.run=^TestWindowsBindingNativeProbe$", "-test.v"}, Env: map[string]string{
		"METIQ_BINDING_TEST_PROBE": "1",
	}}
	binding, err := CaptureExecutionBinding(req)
	if err != nil {
		t.Fatal(err)
	}
	canonical, err := canonicalFilePath(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.EqualFold(binding.Executable.CanonicalPath, canonical) || binding.Executable.Mode&0111 != 0 || binding.Executable.SHA256 == "" {
		t.Fatalf("did not pin the native image without Unix execute bits: %+v", binding.Executable)
	}
	if err := RevalidateExecutionBinding(binding, req); err != nil {
		t.Fatalf("unchanged image: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binding.Argv[0], binding.Argv[1:]...)
	cmd.Dir = req.CWD
	cmd.Env = append(os.Environ(), "METIQ_BINDING_TEST_PROBE=1")
	output, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(strings.ToLower(string(output)), strings.ToLower("BOUND_IMAGE="+canonical)) {
		t.Fatalf("test probe did not launch the pinned Windows image: %v\n%s", err, output)
	}
	if err := os.WriteFile(path, append(image, 0), 0600); err != nil {
		t.Fatal(err)
	}
	if err := RevalidateExecutionBinding(binding, req); err == nil {
		t.Fatal("replacement matched the prior approval")
	}
}

func TestWindowsBindingNativeProbe(t *testing.T) {
	if os.Getenv("METIQ_BINDING_TEST_PROBE") != "1" {
		return
	}
	path, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	fmt.Println("BOUND_IMAGE=" + path)
}

func TestWindowsBindingRejectsImplicitScriptAndAmbiguousPaths(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "other.cmd"), []byte("rem fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"other", `other.exe`, `./other.exe`, `./other.cmd`, `C:other.exe`, `\other.exe`, `other:alternate.exe`, filepath.Join(dir, "other.cmd")} {
		req := ExecutionRequest{Argv: []string{name}, CWD: dir, Env: map[string]string{"Path": dir, "Pathext": ".CMD;.EXE"}}
		if _, err := CaptureExecutionBinding(req); err == nil {
			t.Errorf("bound unsupported executable %q", name)
		}
	}
	if err := os.Mkdir(filepath.Join(dir, "directory.exe"), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := CaptureExecutionBinding(ExecutionRequest{CWD: dir, Argv: []string{"./directory.exe"}}); err == nil {
		t.Fatal("bound a directory")
	}
}
