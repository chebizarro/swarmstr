package worktrees

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestWorktreeDiffBoundedAndPathConfined(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	svc := NewService(filepath.Join(root, "managed"))
	dir := filepath.Join(svc.container, "fixture")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = dir
		if raw, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, raw)
		}
	}
	write := func(name string, data string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	git("init", "-b", "fixture")
	git("config", "user.name", "Test")
	git("config", "user.email", "test@example.invalid")
	for i := 0; i < 40; i++ {
		write(fmt.Sprintf("file %02d.txt", i), "old\n")
	}
	write("aaa.bin", "\x00private-old")
	git("add", "--", ".")
	git("commit", "-m", "fixture base")
	git("branch", "upstream")
	git("branch", "--set-upstream-to=upstream")
	for i := 0; i < 40; i++ {
		write(fmt.Sprintf("file %02d.txt", i), "new\n")
	}
	write("file 00.txt", strings.Repeat("x", maxReviewPatch*2)+"\n")
	write("aaa.bin", "\x00private-new")
	if err := os.WriteFile(filepath.Join(root, "outside.txt"), []byte("outside sentinel"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(root, filepath.Join(dir, "redirect")); err != nil {
		t.Fatal(err)
	}
	if err := svc.saveLocked([]Record{{ID: "fixture", Path: dir}, {ID: "outside", Path: root}, {ID: "removed", Path: dir, RemovedAt: 1}, {ID: "redirect", Path: filepath.Join(dir, "redirect")}}); err != nil {
		t.Fatal(err)
	}
	status, err := svc.Status(ctx, "fixture", "")
	if err != nil || status.Branch != "fixture" || status.Upstream != "upstream" || len(status.Files) != maxReviewPageFiles || !status.Truncated || status.Cursor == "" {
		t.Fatalf("status=%+v err=%v", status, err)
	}
	statusTail, err := svc.Status(ctx, "fixture", status.Cursor)
	if err != nil || len(statusTail.Files) != 42-maxReviewPageFiles || statusTail.Truncated || statusTail.Cursor != "" || statusTail.Files[0].Path <= status.Files[len(status.Files)-1].Path {
		t.Fatalf("last status page=%+v err=%v", statusTail, err)
	}
	if _, err := svc.Status(ctx, "fixture", "!"); err == nil {
		t.Fatal("invalid status cursor accepted")
	}
	first, err := svc.Diff(ctx, "fixture", "", nil, "")
	if err != nil || len(first.Files) != 32 || first.Cursor == "" || !first.Truncated {
		t.Fatalf("first: files=%d cursor=%q truncated=%t err=%v", len(first.Files), first.Cursor, first.Truncated, err)
	}
	if b := first.Files[0]; b.Path != "aaa.bin" || !b.Binary || b.Patch != "" {
		t.Fatalf("binary row=%+v", b)
	}
	if f := first.Files[1]; !f.Truncated || len(f.Patch) > maxReviewPatch || !strings.HasPrefix(f.Patch, "diff --git") {
		t.Fatalf("large patch length=%d truncated=%t", len(f.Patch), f.Truncated)
	}
	raw, err := json.Marshal(first)
	if err != nil || len(raw) > maxReviewReply || strings.Contains(string(raw), "private-new") {
		t.Fatalf("encoded reply len=%d err=%v", len(raw), err)
	}
	second, err := svc.Diff(ctx, "fixture", first.Base, nil, first.Cursor)
	if err != nil || len(second.Files) != 9 || second.Cursor != "" || second.Truncated || second.Files[0].Path <= first.Files[31].Path {
		t.Fatalf("second page count=%d err=%v", len(second.Files), err)
	}
	one, err := svc.Diff(ctx, "fixture", "HEAD", []string{"file 39.txt"}, "")
	if err != nil || len(one.Files) != 1 || !strings.Contains(one.Files[0].Patch, "+new") {
		t.Fatalf("filtered=%+v err=%v", one, err)
	}
	for _, test := range []struct {
		id, base string
		paths    []string
	}{
		{"outside", "", nil}, {"removed", "", nil}, {"redirect", "", nil}, {dir, "", nil},
		{"fixture", "--output=/outside", nil}, {"fixture", "", []string{"../outside.txt"}},
		{"fixture", "", []string{filepath.Join(root, "outside.txt")}},
	} {
		if _, err := svc.Diff(ctx, test.id, test.base, test.paths, ""); err == nil {
			t.Fatalf("invalid selector accepted: %+v", test)
		}
	}
	literal, err := svc.Diff(ctx, "fixture", "", []string{":(glob)*"}, "")
	if err != nil || len(literal.Files) != 0 {
		t.Fatalf("pathspec was not literal: %+v %v", literal, err)
	}
	// Exceed the former whole-inventory limit; each request still retains
	// only a page of the sorted status rows.
	for i := 0; i < 2300; i++ {
		write(fmt.Sprintf("untracked-%04d-%s", i, strings.Repeat("x", 230)), "")
	}
	large, err := svc.Status(ctx, "fixture", status.Cursor)
	wire, wireErr := json.Marshal(large)
	if err != nil || wireErr != nil || len(wire) > maxReviewReply || len(large.Files) != maxReviewPageFiles || !large.Truncated || large.Files[10].Path[:10] != "untracked-" {
		t.Fatalf("large inventory page rows=%d wire=%d err=%v marshal=%v", len(large.Files), len(wire), err, wireErr)
	}
	link, err := svc.Diff(ctx, "fixture", "", []string{"redirect/outside.txt"}, "")
	if err == nil && len(link.Files) != 0 {
		t.Fatal("diff followed an untracked symlink")
	}
}
