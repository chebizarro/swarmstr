package agent

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestBootstrapIncludeContainment(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "trusted")
	workdir := filepath.Join(root, "nested", "work")
	if err := os.MkdirAll(workdir, 0o700); err != nil {
		t.Fatal(err)
	}
	put := func(path, text string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	put(filepath.Join(base, "outside.md"), "DO-NOT-IMPORT")
	if err := os.Symlink(filepath.Join(base, "outside.md"), filepath.Join(root, "escape.md")); err != nil {
		t.Logf("symlink probe unavailable: %v", err)
	}
	put(filepath.Join(root, "AGENTS.md"), "outer rules\n@include finite.md\n@include escape.md\n@include ../outside.md\n@include https://example.test/no\n")
	put(filepath.Join(root, "finite.md"), "local include\n@include AGENTS.md\n")
	put(filepath.Join(root, "nested", "CLAUDE.md"), "nested guidance")
	put(filepath.Join(workdir, "AGENTS.md"), "inner rules\n@include ../../finite.md\n")
	files, warnings := LoadProjectBootstrapFiles(root, workdir, nil)
	var names []string
	for _, file := range files {
		names = append(names, file.Name)
		if strings.Contains(file.Content, "DO-NOT-IMPORT") || strings.Contains(file.Content, "@include") {
			t.Fatalf("unsafe contents in %+v", file)
		}
	}
	want := []string{"AGENTS.md", "finite.md", "nested/CLAUDE.md", "nested/work/AGENTS.md"}
	if !slices.Equal(names, want) {
		t.Fatalf("got file order %v, want %v", names, want)
	}
	warn := strings.Join(warnings, "; ")
	for _, expected := range []string{"include cycle", "outside workspace boundary", "only local relative"} {
		if !strings.Contains(warn, expected) {
			t.Fatalf("missing %q in warnings: %s", expected, warn)
		}
	}
	outside, _ := LoadProjectBootstrapFiles(root, base, nil)
	if len(outside) != 0 {
		t.Fatalf("accepted outside working directory: %+v", outside)
	}
}
