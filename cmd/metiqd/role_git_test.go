package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"fiatjaf.com/nostr"
	"git.sharegap.net/cascadia/cascadia-go/board"
	"metiq/internal/agent"
	"metiq/internal/config"
	"metiq/internal/tasks"
)

func isolateRoleGit(t *testing.T) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
}

func fixtureGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=Fixture", "-c", "user.email=fixture@example.test", "-c", "core.hooksPath=/dev/null"}, args...)...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("fixture Git %s: %v (%s)", args[0], err, out)
	}
	return strings.TrimSpace(string(out))
}

func newRoleGitRemote(t *testing.T) string {
	t.Helper()
	bare, seed := t.TempDir(), t.TempDir()
	fixtureGit(t, bare, "init", "--bare", "-b", "main")
	fixtureGit(t, seed, "init", "-b", "main")
	fixtureGit(t, seed, "commit", "--allow-empty", "-m", "base")
	fixtureGit(t, seed, "push", bare, "refs/heads/main:refs/heads/main")
	return bare
}

func cloneRoleGit(t *testing.T, remote string) config.RoleAgentConfig {
	t.Helper()
	dir := t.TempDir()
	fixtureGit(t, dir, "clone", "--", remote, ".")
	return config.RoleAgentConfig{Workspace: dir, Role: "worker", GitAuthorName: "Role Worker", GitAuthorEmail: "worker@example.test"}
}

func TestRoleGitLanding(t *testing.T) {
	isolateRoleGit(t)
	remote := newRoleGitRemote(t)
	cfg := cloneRoleGit(t, remote)
	task, _ := board.NewTask(nostr.Now(), "example", "example", nil, nil)
	task.PubKey = nostr.Generate().Public()
	grant := nostr.Event{Kind: board.StateKind, Tags: nostr.Tags{{"domain", "manifest"}, {"schema", board.GrantSchema}, {"a", board.Reference(task)}, {"expiration", "2147483647"}}}
	state := &roleGitTurn{enabled: true, turn: tasks.BoardTurn{Role: "worker", Task: task, Grant: grant}}
	ctx := context.WithValue(t.Context(), roleGitContextKey{}, state)
	tools, _, close, err := roleTools(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer close()
	call := func(t *testing.T, name string, args map[string]any, want string) {
		t.Helper()
		_, err := tools.Execute(ctx, agent.ToolCall{Name: name, Args: args})
		if (want == "" && err != nil) || (want != "" && (err == nil || !strings.Contains(err.Error(), want))) {
			t.Fatalf("%s: want error containing %q, got %v", name, want, err)
		}
	}
	message := map[string]any{"message": "worker change"}
	t.Run("default branch push", func(t *testing.T) { call(t, "git_push_task_branch", nil, "non-default task branch") })
	fixtureGit(t, cfg.Workspace, "switch", "-c", "task/other")
	t.Run("wrong branch", func(t *testing.T) { call(t, "git_commit", message, "non-default task branch") })
	fixtureGit(t, cfg.Workspace, "switch", "main")
	for _, arg := range []string{"force", "refspec", "remote"} {
		t.Run(arg, func(t *testing.T) {
			call(t, "git_push_task_branch", map[string]any{arg: "not allowed"}, "unexpected additional properties")
		})
	}
	for _, path := range []string{".git/config", ".git/hooks/pre-commit", "alias/config"} {
		if path == "alias/config" {
			if err := os.Symlink(".git", filepath.Join(cfg.Workspace, "alias")); err != nil {
				t.Fatal(err)
			}
		}
		t.Run(path, func(t *testing.T) {
			want := "Git metadata"
			if path == "alias/config" {
				want = "symlinks"
			}
			call(t, "write_file", map[string]any{"path": path, "content": "blocked"}, want)
		})
	}
	if err := os.Remove(filepath.Join(cfg.Workspace, "alias")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg.Workspace, "result.txt"), []byte("first"), 0600); err != nil {
		t.Fatal(err)
	}
	call(t, "git_commit", message, "")
	first := fixtureGit(t, cfg.Workspace, "rev-parse", "HEAD")
	if fixtureGit(t, cfg.Workspace, "log", "-1", "--format=%an <%ae>") != "Role Worker <worker@example.test>" {
		t.Fatal("author not from profile")
	}
	t.Run("unpushed", func(t *testing.T) { call(t, "request_merge", nil, "not pushed") })
	call(t, "git_push_task_branch", nil, "")
	call(t, "request_merge", nil, "")
	if state.commit != first || state.branch != "task/example" {
		t.Fatal("missing verified landing record")
	}
	t.Run("foreign amend", func(t *testing.T) {
		state.created = ""
		call(t, "git_commit", map[string]any{"message": "amend", "amend": true}, "not created")
		state.created = first
	})
	if err := os.WriteFile(filepath.Join(cfg.Workspace, "result.txt"), []byte("second"), 0600); err != nil {
		t.Fatal(err)
	}
	call(t, "git_commit", message, "")
	t.Run("mismatched", func(t *testing.T) { call(t, "request_merge", nil, "remote commit differs") })
	call(t, "git_push_task_branch", nil, "")
	call(t, "request_merge", nil, "")
	if state.commit != fixtureGit(t, remote, "rev-parse", "refs/heads/task/example") {
		t.Fatal("remote commit not recorded")
	}
}
