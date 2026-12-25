package workspace

import (
	"context"
	"os/exec"
)

// GitCommand is the shared argument-vector and working-directory plumbing for
// repository tools. Callers choose output limits, options and time budgets.
func GitCommand(ctx context.Context, dir string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	return cmd
}

// GitStatusArgs selects porcelain v2 with branch and individual untracked files.
func GitStatusArgs() []string {
	return []string{"status", "--porcelain=v2", "--branch", "-uall"}
}
