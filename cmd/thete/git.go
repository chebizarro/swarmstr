package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

var refName = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_./-]*$`)
var remoteName = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*$`)

var remoteScheme = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]*://.+$`)

func validRemoteURL(endpoint string) bool {
	return !strings.ContainsAny(endpoint, "\r\n\x00") && (filepath.IsAbs(endpoint) || remoteScheme.MatchString(endpoint))
}

func validBranch(branch string) bool {
	if !refName.MatchString(branch) || strings.Contains(branch, "..") || strings.HasSuffix(branch, ".") {
		return false
	}
	for part := range strings.SplitSeq(branch, "/") {
		if part == "" || strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock") {
			return false
		}
	}
	return true
}

func validBranchPolicy(branch string) bool {
	if prefix, pattern := strings.CutSuffix(branch, "*"); pattern {
		return validBranch(prefix + "x")
	}
	return validBranch(branch)
}

func matchesBranch(branch, ceiling string) bool {
	if !validBranch(branch) || !validBranchPolicy(ceiling) {
		return false
	}
	if prefix, pattern := strings.CutSuffix(ceiling, "*"); pattern {
		return strings.HasPrefix(branch, prefix)
	}
	return branch == ceiling
}

func (s gitSettings) valid() bool {
	return remoteName.MatchString(s.Remote) && validBranch(s.Branch) && s.validAuthor()
}

func (s gitSettings) validAuthor() bool {
	return strings.TrimSpace(s.AuthorName) != "" && strings.TrimSpace(s.AuthorEmail) != "" &&
		!strings.ContainsAny(s.AuthorName+s.AuthorEmail, "\x00\r\n")
}

type workspaceGit struct {
	dir       string
	settings  gitSettings
	remoteURL string
}

// Preserve deployment credential helpers, agents and transport executables.
// Never invoke client hooks or include raw transport diagnostics in errors.
func (g workspaceGit) run(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"--no-pager", "-c", "core.hooksPath=" + os.DevNull,
		"-c", "core.fsmonitor=false", "-c", "commit.gpgSign=false", "-c", "push.gpgSign=false",
		"-c", "push.followTags=false",
		"-c", "http.followRedirects=false", "-c", "core.attributesFile=" + os.DevNull, "-c", "maintenance.auto=false", "-c", "gc.auto=0"}, args...)...)
	cmd.Dir = g.dir
	cmd.Env = append(cmd.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_ATTR_NOSYSTEM=1", "GIT_CEILING_DIRECTORIES="+filepath.Dir(g.dir))
	if g.settings.AuthorName != "" {
		cmd.Env = append(cmd.Env, "GIT_AUTHOR_NAME="+g.settings.AuthorName, "GIT_AUTHOR_EMAIL="+g.settings.AuthorEmail,
			"GIT_COMMITTER_NAME="+g.settings.AuthorName, "GIT_COMMITTER_EMAIL="+g.settings.AuthorEmail)
	}
	return commandOutput(cmd)
}

func (g workspaceGit) checkConfig(ctx context.Context) error {
	keys, err := g.run(ctx, "config", "--null", "--name-only", "--list")
	if err != nil {
		return err
	}
	for _, key := range strings.Split(strings.ToLower(keys), "\x00") {
		if strings.HasPrefix(key, "filter.") || strings.HasPrefix(key, "url.") ||
			strings.HasPrefix(key, "include.") || strings.HasPrefix(key, "includeif.") ||
			key == "core.worktree" || key == "push.pushoption" ||
			(strings.HasPrefix(key, "remote.") && (strings.HasSuffix(key, ".vcs") ||
				strings.HasSuffix(key, ".receivepack") || strings.HasSuffix(key, ".uploadpack"))) {
			return errors.New("unsupported Git configuration")
		}
	}
	return nil
}

func (g workspaceGit) mutate(ctx context.Context, push bool, message string) (string, error) {
	if err := g.checkConfig(ctx); err != nil {
		return "", err
	}
	git := func(args ...string) (string, error) { return g.run(ctx, args...) }
	s := g.settings
	ref := "refs/heads/" + s.Branch
	if !s.valid() {
		return "", errors.New("invalid Git settings")
	}
	if _, err := git("check-ref-format", ref); err != nil {
		return "", errors.New("invalid Git branch")
	}
	root, err := git("rev-parse", "--show-toplevel")
	if err != nil || root != g.dir {
		return "", errors.New("workspace must be the repository root")
	}
	current, err := git("symbolic-ref", "--quiet", "HEAD")
	if err != nil || current != ref {
		return "", errors.New("authorized branch must already be checked out")
	}
	if !validRemoteURL(g.remoteURL) {
		return "", errors.New("remote is not authorized by host policy")
	}
	fetchURL, err := git("remote", "get-url", "--all", s.Remote)
	pushURL, pushErr := git("remote", "get-url", "--push", "--all", s.Remote)
	if err != nil || pushErr != nil || fetchURL != g.remoteURL || pushURL != g.remoteURL {
		return "", errors.New("configured fetch and push URLs must match host policy")
	}
	listing, err := git("ls-remote", "--symref", "--exit-code", "--", s.Remote, "HEAD")
	if err != nil {
		return "", errors.New("cannot resolve remote HEAD: transport or authentication failed")
	}
	var defaultRef string
	for _, line := range strings.Split(listing, "\n") {
		value, key, ok := strings.Cut(line, "\t")
		if !ok || key != "HEAD" || !strings.HasPrefix(value, "ref: ") {
			continue
		}
		if defaultRef != "" {
			return "", errors.New("ambiguous remote default branch")
		}
		defaultRef = strings.TrimPrefix(value, "ref: ")
	}
	if !strings.HasPrefix(defaultRef, "refs/heads/") || defaultRef == ref {
		return "", errors.New("default or unknown remote branch")
	}
	if _, err := git("check-ref-format", defaultRef); err != nil {
		return "", errors.New("invalid remote default branch")
	}
	if push {
		args := []string{"-c", "remote." + s.Remote + ".mirror=false", "push",
			"--no-force", "--no-follow-tags", "--recurse-submodules=no"}
		// A local filesystem receiver is part of this deployment; suppress its
		// hooks too. Server-side forge hooks remain under the forge's control.
		if filepath.IsAbs(g.remoteURL) || strings.HasPrefix(g.remoteURL, "file://") {
			args = append(args, "--receive-pack=git -c core.hooksPath=/dev/null -c core.fsmonitor=false -c maintenance.auto=false -c gc.auto=0 receive-pack")
		}
		args = append(args, "--", s.Remote, ref+":"+ref)
		if _, err := git(args...); err != nil {
			return "", errors.New("push failed: remote rejected the update, or transport or authentication failed")
		}
		return "authorized branch pushed", nil
	}
	if strings.TrimSpace(message) == "" || strings.ContainsRune(message, 0) || len(message) > 8192 {
		return "", errors.New("a nonempty commit message is required")
	}
	for _, marker := range []string{"MERGE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD", "rebase-merge", "rebase-apply", "sequencer"} {
		path, err := git("rev-parse", "--path-format=absolute", "--git-path", marker)
		if err != nil {
			return "", err
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			return "", errors.New("another Git operation is active")
		}
	}
	if _, err := git("add", "-A", "--", "."); err != nil {
		return "", err
	}
	if _, err := git("commit", "--no-verify", "-m", message); err != nil {
		return "", err
	}
	return git("rev-parse", "--verify", ref)
}
