package main

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"

	"fiatjaf.com/nostr"
	"git.sharegap.net/cascadia/cascadia-go/board"
	"metiq/internal/agent"
	"metiq/internal/config"
	"metiq/internal/tasks"
)

type roleGitContextKey struct{}

type roleGitTurn struct {
	mu                      sync.Mutex
	turn                    tasks.BoardTurn
	created, branch, commit string
	enabled                 bool
}

var roleGitName = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*$`)

func registerRoleGit(cfg config.RoleAgentConfig, add func(agent.ToolDefinition, agent.ToolFunc)) {
	for name, description := range map[string]string{
		"git_commit":           "Stage workspace changes and commit on this grant's task branch.",
		"git_push_task_branch": "Push only this grant's task branch to the configured remote.",
		"request_merge":        "Verify the pushed task branch and report its commit. Does not merge or close the task.",
	} {
		def := agent.ToolDefinition{Name: name, Description: description, Parameters: agent.ToolParameters{
			Type: "object", Properties: map[string]agent.ToolParamProp{},
		}}
		if name == "git_commit" {
			def.Parameters.Properties["message"] = agent.ToolParamProp{Type: "string", Description: "Commit message"}
			def.Parameters.Properties["amend"] = agent.ToolParamProp{Type: "boolean", Description: "Amend only the current turn's own HEAD"}
			def.Parameters.Required = []string{"message"}
		}
		add(def, func(ctx context.Context, args map[string]any) (string, error) {
			return runRoleGit(ctx, cfg, name, args)
		})
	}
}

// roleGit runs fixed Git commands, without hooks or diagnostic output (which
// can contain deployment credentials). The checkout and credential setup are
// operator-owned infrastructure, not tool arguments.
func roleGit(ctx context.Context, cfg config.RoleAgentConfig, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{
		"-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false",
		"-c", "commit.gpgSign=false", "-c", "push.gpgSign=false", "-c", "push.followTags=false",
		"-c", "push.recurseSubmodules=no",
	}, args...)...)
	cmd.Dir = cfg.Workspace
	cmd.Env = append(cmd.Environ(), "GIT_TERMINAL_PROMPT=0",
		"GIT_AUTHOR_NAME="+cfg.GitAuthorName, "GIT_AUTHOR_EMAIL="+cfg.GitAuthorEmail,
		"GIT_COMMITTER_NAME="+cfg.GitAuthorName, "GIT_COMMITTER_EMAIL="+cfg.GitAuthorEmail)
	data, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("Git %s failed", args[0])
	}
	return strings.TrimSpace(string(data)), nil
}

func runRoleGit(ctx context.Context, cfg config.RoleAgentConfig, name string, args map[string]any) (string, error) {
	state, _ := ctx.Value(roleGitContextKey{}).(*roleGitTurn)
	if state == nil {
		return "", errors.New("a worker task grant is required")
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	turn := state.turn
	grant := turn.Grant
	if !state.enabled || turn.Role != "worker" || !board.IsGrant(grant) ||
		board.TagValue(grant, "a") != board.Reference(turn.Task) || board.Expiration(grant) <= nostr.Now() {
		return "", errors.New("a live worker task grant is required")
	}
	ctx, cancel := context.WithDeadline(ctx, time.Unix(int64(board.Expiration(grant)), 0))
	defer cancel()
	for k := range args {
		if name != "git_commit" || (k != "message" && k != "amend") {
			return "", errors.New("unsupported Git tool argument")
		}
	}
	git := func(args ...string) (string, error) { return roleGit(ctx, cfg, args...) }
	id := board.TagValue(turn.Task, "d")
	remote := cfg.GitRemote
	if remote == "" {
		remote = "origin"
	}
	if !roleGitName.MatchString(id) || !roleGitName.MatchString(remote) {
		return "", errors.New("invalid task ID or configured Git remote")
	}
	branch := "task/" + id
	ref := "refs/heads/" + branch
	if _, err := git("check-ref-format", ref); err != nil {
		return "", err
	}
	root, err := git("rev-parse", "--show-prefix")
	if err != nil || root != "" {
		return "", errors.New("workspace must be the Git repository root")
	}
	current, err := git("symbolic-ref", "--quiet", "HEAD")
	if err != nil {
		return "", errors.New("detached HEAD is not allowed")
	}
	fetchURL, err := git("remote", "get-url", "--all", remote)
	pushURL, pushErr := git("remote", "get-url", "--push", "--all", remote)
	if err != nil || pushErr != nil || fetchURL == "" || fetchURL != pushURL || strings.ContainsAny(fetchURL, "\r\n") {
		return "", errors.New("configured remote must have one matching fetch and push endpoint")
	}
	tracking := "refs/remotes/" + remote + "/"
	defaultTracking, err := git("symbolic-ref", "--quiet", tracking+"HEAD")
	if err != nil || !strings.HasPrefix(defaultTracking, tracking) {
		return "", errors.New("configured remote's default branch must be recorded locally")
	}
	defaultRef := "refs/heads/" + strings.TrimPrefix(defaultTracking, tracking)
	if ref == defaultRef || (current != ref && (name != "git_commit" || current != defaultRef)) {
		return "", errors.New("Git operation is restricted to this grant's non-default task branch")
	}

	switch name {
	case "git_commit":
		message, ok := args["message"].(string)
		if !ok || strings.TrimSpace(message) == "" || strings.ContainsRune(message, 0) || len(message) > 8192 ||
			strings.TrimSpace(cfg.GitAuthorName) == "" || strings.TrimSpace(cfg.GitAuthorEmail) == "" {
			return "", errors.New("a commit message and configured Git author name and email are required")
		}
		amend, boolArg := args["amend"].(bool)
		if _, exists := args["amend"]; exists && !boolArg {
			return "", errors.New("amend must be a boolean")
		}
		head, err := git("rev-parse", "--verify", "HEAD")
		if err != nil {
			return "", err
		}
		if amend && (current != ref || state.created != head) {
			return "", errors.New("cannot amend a commit not created in this turn")
		}
		for _, marker := range []string{"MERGE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD"} {
			if head, _ := git("rev-parse", "--verify", marker); head != "" {
				return "", errors.New("cannot commit during another Git operation")
			}
		}
		if current != ref {
			if _, err := git("show-ref", "--verify", ref); err == nil {
				_, err = git("switch", "--no-guess", branch)
				if err != nil {
					return "", err
				}
			} else if _, err := git("switch", "--no-track", "-c", branch); err != nil {
				return "", err
			}
		}
		if current, err := git("symbolic-ref", "--quiet", "HEAD"); err != nil || current != ref {
			return "", errors.New("task branch is not checked out")
		}
		if _, err := git("add", "-A", "--", "."); err != nil {
			return "", err
		}
		commitArgs := []string{"commit", "-m", message}
		if amend {
			commitArgs = append(commitArgs, "--amend")
		}
		if _, err := git(commitArgs...); err != nil {
			return "", err
		}
		state.branch, state.commit = "", ""
		state.created, err = git("rev-parse", "--verify", ref)
		return state.created, err
	case "git_push_task_branch", "request_merge":
		// Check the live remote HEAD as well as the local default mapping.
		listing, err := git("ls-remote", "--symref", "--", remote, "HEAD", ref)
		if err != nil {
			return "", err
		}
		var remoteDefault, remoteCommit string
		for _, line := range strings.Split(listing, "\n") {
			value, key, _ := strings.Cut(line, "\t")
			if key == "HEAD" && strings.HasPrefix(value, "ref: refs/heads/") {
				remoteDefault = strings.TrimPrefix(value, "ref: ")
			}
			if key == ref {
				remoteCommit = value
			}
		}
		if remoteDefault == "" || remoteDefault == ref {
			return "", errors.New("cannot use the remote default branch or an unknown remote HEAD")
		}
		if name == "git_push_task_branch" {
			if _, err := git("-c", "remote."+remote+".mirror=false", "push", "--no-force", "--no-follow-tags", "--recurse-submodules=no", "--", remote, ref+":"+ref); err != nil {
				return "", errors.New("task branch push failed")
			}
			return "task branch pushed", nil
		}
		head, err := git("rev-parse", "--verify", ref)
		if err != nil || remoteCommit == "" || head != remoteCommit {
			return "", errors.New("task branch is not pushed or the remote commit differs")
		}
		state.branch, state.commit = branch, head
		return "pushed task branch verified; the task remains open", nil
	default:
		return "", errors.New("unknown Git operation")
	}
}
