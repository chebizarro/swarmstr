package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"metiq/internal/gateway/methods"
	"metiq/internal/gateway/worktrees"
	"metiq/internal/workspace"
	"metiq/pkg/metiqclient"
)

func verifyDesktopReview(t *testing.T, ctx context.Context, reader *metiqclient.Client, dialAdmin func() *metiqclient.Client, root string) {
	t.Helper()
	admin := dialAdmin()
	if want := os.Getenv("METIQ_W910_EXPECT_BUILD"); want != "" && admin.Features().ServerVersion != want {
		t.Fatalf("review daemon build = %q, want %q", admin.Features().ServerVersion, want)
	}
	fixture := desktopTerminalFixture{t: t, ctx: ctx}
	repo := filepath.Join(root, "review-repo")
	if err := os.Mkdir(repo, 0700); err != nil {
		t.Fatal(err)
	}
	write := func(dir, name, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	git := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = repo
		cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + filepath.Join(root, "home"), "GIT_CONFIG_NOSYSTEM=1"}
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("fixture git: %s (%v)", output, err)
		}
	}
	write(repo, "review.txt", "before\n")
	git("init", "-b", "main")
	git("add", "review.txt")
	git("config", "user.name", "Fixture")
	git("config", "user.email", "fixture@example.invalid")
	git("commit", "-m", "Review fixture")
	create := map[string]string{"repoRoot": repo, "name": "review", "baseRef": "main"}
	var tree worktrees.Record
	fixture.call(admin, methods.MethodWorktreesCreate, create, &tree)
	if tree.ID == "" || tree.Path == "" {
		t.Fatalf("create receipt: %+v", tree)
	}
	target := map[string]string{"id": tree.ID}
	for method, params := range map[string]any{
		methods.MethodWorktreesCreate: create, methods.MethodWorktreesRemove: target,
		methods.MethodWorktreesRestore: target, methods.MethodWorktreesGc: struct{}{},
	} {
		_, err := reader.Call(ctx, method, setupParams(t, params))
		var denied *metiqclient.GatewayError
		if !errors.As(err, &denied) || !strings.Contains(strings.ToLower(denied.Message), "scope") {
			t.Fatalf("%s did not reject missing admin scope: %v", method, err)
		}
	}
	write(tree.Path, "review.txt", "after\n")
	for i := range 35 {
		write(tree.Path, fmt.Sprintf("page-%02d.txt", i), strings.Repeat("another line of patch text\n", 500))
	}
	git("-C", tree.Path, "add", ".")
	var listing struct{ Worktrees []worktrees.Record }
	fixture.call(reader, methods.MethodWorktreesList, struct{}{}, &listing)
	if len(listing.Worktrees) != 1 || listing.Worktrees[0].ID != tree.ID {
		t.Fatal("managed tree missing from listing")
	}
	var status struct{ Files []struct{ Path string } }
	fixture.call(reader, methods.MethodWorktreesStatus, target, &status)
	if !slices.ContainsFunc(status.Files, func(f struct{ Path string }) bool { return f.Path == "review.txt" }) {
		t.Fatal("changed file missing from status")
	}
	var first, next worktrees.ReviewDiff
	fixture.call(reader, methods.MethodWorktreesDiff, target, &first)
	if first.Cursor == "" || len(first.Files) == 0 {
		t.Fatal("expected bounded first diff page")
	}
	fixture.call(reader, methods.MethodWorktreesDiff, map[string]string{"id": tree.ID, "cursor": first.Cursor}, &next)
	if len(next.Files) == 0 || next.Files[0].Path == first.Files[0].Path {
		t.Fatal("cursor did not advance")
	}
	var patch worktrees.ReviewDiff
	fixture.call(reader, methods.MethodWorktreesDiff, map[string]any{"id": tree.ID, "paths": []string{"review.txt"}}, &patch)
	if len(patch.Files) != 1 || !strings.Contains(patch.Files[0].Patch, "+after") {
		t.Fatal("missing unified patch")
	}
	var removed worktrees.RemoveResult
	fixture.call(admin, methods.MethodWorktreesRemove, map[string]any{"id": tree.ID, "force": true}, &removed)
	if !removed.Removed || removed.SnapshotRef == "" || removed.SnapshotError != "" {
		t.Fatalf("remove receipt: %+v", removed)
	}
	// Restore by ID from a new connection, the same flow as a later desktop visit.
	admin.Close()
	admin = dialAdmin()
	var restored worktrees.Record
	fixture.call(admin, methods.MethodWorktreesRestore, target, &restored)
	if content, err := os.ReadFile(filepath.Join(restored.Path, "review.txt")); err != nil || string(content) != "after\n" {
		t.Fatalf("snapshot not restored: %q (%v)", content, err)
	}
	fixture.call(admin, methods.MethodWorktreesRemove, target, &removed)
	var gc worktrees.GcResult
	fixture.call(admin, methods.MethodWorktreesGc, struct{}{}, &gc)
	if !slices.Contains(gc.Removed, tree.ID) {
		t.Fatalf("gc receipt: %+v", gc)
	}

	write(filepath.Join(root, "workspace"), "session-review.txt", "read-only preview\n")
	var touched methods.SessionsFilesListResult
	fixture.call(reader, methods.MethodSessionsFilesList, methods.SessionsFilesListRequest{SessionKey: "contract-live"}, &touched)
	if touched.SessionKey != "contract-live" || touched.Files == nil || len(touched.Files) != 0 || !slices.ContainsFunc(touched.Browser.Entries, func(e workspace.BrowserEntry) bool { return e.Path == "session-review.txt" }) {
		t.Fatalf("touched list conflated with workspace browser: %+v", touched)
	}
	var file methods.SessionsFilesGetResult
	fixture.call(reader, methods.MethodSessionsFilesGet, methods.SessionsFilesGetRequest{SessionKey: "contract-live", Path: "session-review.txt"}, &file)
	if file.File.Content != "read-only preview\n" {
		t.Fatalf("file preview: %+v", file)
	}
	t.Log("W9.10 live worktree lifecycle, paged diff, scope denials and session files read")
}
