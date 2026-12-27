package main

import (
	"context"
	"errors"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

var refName = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_./-]*$`)
var remoteName = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*$`)

func (s gitSettings) valid() bool {
	return refName.MatchString(s.Branch) && remoteName.MatchString(s.Remote) &&
		strings.TrimSpace(s.AuthorName) != "" && strings.TrimSpace(s.AuthorEmail) != "" &&
		!strings.ContainsAny(s.AuthorName+s.AuthorEmail, "\x00\r\n")
}

type workspaceGit struct {
	dir      string
	settings gitSettings
}

// Git metadata is driver-owned. Do not consult the operator's Git config,
// inherit Git overrides, invoke hooks, or allow model-controlled options.
func (g workspaceGit) run(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"--no-pager", "-c", "core.hooksPath=" + os.DevNull,
		"-c", "core.fsmonitor=false", "-c", "commit.gpgSign=false", "-c", "push.gpgSign=false",
		"-c", "protocol.allow=never", "-c", "protocol.file.allow=always", "-c", "push.followTags=false",
		"-c", "core.attributesFile=" + os.DevNull, "-c", "maintenance.auto=false", "-c", "gc.auto=0"}, args...)...)
	cmd.Dir = g.dir
	cmd.Env = append(childEnv(g.dir), "GIT_ATTR_NOSYSTEM=1", "GIT_CEILING_DIRECTORIES="+filepath.Dir(g.dir), "GIT_AUTHOR_NAME="+g.settings.AuthorName,
		"GIT_AUTHOR_EMAIL="+g.settings.AuthorEmail, "GIT_COMMITTER_NAME="+g.settings.AuthorName,
		"GIT_COMMITTER_EMAIL="+g.settings.AuthorEmail)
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
			key == "core.worktree" {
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
	tracking := "refs/remotes/" + s.Remote + "/"
	defaultTracking, err := git("symbolic-ref", "--quiet", tracking+"HEAD")
	if err != nil || !strings.HasPrefix(defaultTracking, tracking) || defaultTracking == tracking+s.Branch {
		return "", errors.New("default or unknown default branch")
	}
	fetchURL, err := git("remote", "get-url", "--all", s.Remote)
	pushURL, pushErr := git("remote", "get-url", "--push", "--all", s.Remote)
	if err != nil || pushErr != nil || fetchURL != pushURL || !filepath.IsAbs(fetchURL) || strings.ContainsAny(fetchURL, "\r\n") {
		return "", errors.New("remote must have one matching absolute local fetch and push path")
	}
	remote, err := filepath.EvalSymlinks(fetchURL)
	if err != nil || remote == g.dir {
		return "", errors.New("invalid local remote")
	}
	target := workspaceGit{dir: remote}
	if err := target.checkConfig(ctx); err != nil {
		return "", err
	}
	bare, err := target.run(ctx, "rev-parse", "--is-bare-repository")
	if err != nil || bare != "true" {
		return "", errors.New("remote must be bare")
	}
	remoteHead, err := target.run(ctx, "symbolic-ref", "--quiet", "HEAD")
	if err != nil || remoteHead != "refs/heads/"+strings.TrimPrefix(defaultTracking, tracking) || remoteHead == ref {
		return "", errors.New("remote default branch disagrees with local tracking")
	}
	if push {
		endpoint := (&url.URL{Scheme: "file", Path: remote}).String()
		_, err := git("-c", "remote."+s.Remote+".mirror=false", "push", "--no-force", "--no-follow-tags", "--recurse-submodules=no", "--receive-pack=git -c core.hooksPath=/dev/null -c core.fsmonitor=false -c maintenance.auto=false -c gc.auto=0 receive-pack", "--", endpoint, ref+":"+ref)
		return "authorized branch pushed", err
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
