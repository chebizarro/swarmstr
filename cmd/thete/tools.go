package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
	"metiq/internal/agent"
	policy "metiq/internal/policy/toolpolicy"
)

const finishTurn = "finish_turn"

var toolNames = []string{"read_file", "write_file", "git_status", "git_diff", "test_run", "git_commit", "git_push"}

func (h hostPolicy) valid() bool {
	for _, name := range h.Tools {
		if !slices.Contains(toolNames, name) {
			return false
		}
	}
	if slices.Contains(h.Tools, "test_run") && (len(h.Settings.TestCommand) == 0 || !filepath.IsAbs(h.Settings.TestCommand[0])) {
		return false
	}
	for name, endpoint := range h.Remotes {
		if !remoteName.MatchString(name) || !validRemoteURL(endpoint) {
			return false
		}
	}
	if slices.Contains(h.Tools, "git_commit") || slices.Contains(h.Tools, "git_push") {
		fixed := h.Settings.Git
		return len(h.Remotes) > 0 && fixed.Remote == "" && validBranchPolicy(fixed.Branch) && fixed.validAuthor()
	}
	return true
}

type workspace struct {
	root *os.Root
	dir  string
	mu   sync.Mutex
}

func openWorkspace(dir string) (*workspace, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	abs, err = filepath.EvalSymlinks(abs)
	if err != nil {
		return nil, err
	}
	for _, part := range strings.Split(abs, string(filepath.Separator)) {
		if strings.EqualFold(part, ".git") {
			return nil, errors.New("Git metadata is not a workspace")
		}
	}
	root, err := os.OpenRoot(abs)
	if err != nil {
		return nil, err
	}
	return &workspace{root: root, dir: abs}, nil
}

// Walk under the open root with no-follow directory descriptors. In addition
// to traversal and symlinks, reject hard links, special files and Git metadata.
func (w *workspace) file(args map[string]any, write bool) (string, error) {
	path := agent.ArgString(args, "path")
	if !filepath.IsLocal(path) {
		return "", errors.New("expected a workspace-relative path")
	}
	parts := strings.Split(path, string(filepath.Separator))
	for _, part := range parts {
		if part == "" || part == "." || part == ".." || strings.EqualFold(part, ".git") {
			return "", errors.New("invalid workspace path")
		}
	}
	base, err := w.root.Open(".")
	if err != nil {
		return "", err
	}
	defer base.Close()
	fd := int(base.Fd())
	for _, part := range parts[:len(parts)-1] {
		next, err := unix.Openat(fd, part, unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_RDONLY, 0)
		if errors.Is(err, unix.ENOENT) {
			// Say so plainly: a model told only "could not open" keeps guessing names.
			return "", errors.New("no such directory in workspace")
		}
		if err != nil {
			return "", errors.New("could not open workspace directory")
		}
		defer unix.Close(next)
		fd = next
	}
	flags := unix.O_RDONLY
	if write {
		flags = unix.O_WRONLY | unix.O_CREAT
	}
	target, err := unix.Openat(fd, parts[len(parts)-1], flags|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK, 0600)
	if errors.Is(err, unix.ENOENT) {
		return "", errors.New("no such file in workspace")
	}
	if err != nil {
		return "", errors.New("could not open workspace file")
	}
	f := os.NewFile(uintptr(target), "workspace file")
	defer f.Close()
	var stat unix.Stat_t
	if unix.Fstat(target, &stat) != nil || stat.Mode&unix.S_IFMT != unix.S_IFREG || stat.Nlink != 1 {
		return "", errors.New("expected a regular workspace file with one link")
	}
	if write {
		if err := f.Truncate(0); err != nil {
			return "", err
		}
		_, err := io.WriteString(f, agent.ArgString(args, "content"))
		return "workspace file written", err
	}
	data, err := io.ReadAll(io.LimitReader(f, 256<<10))
	return string(data), err
}

type reportingExecutor struct {
	*agent.ToolRegistry
	policy          *policy.ToolPolicy
	mu              sync.Mutex
	calls           []callReport
	declaredOutcome string
}

// Central policy can reject an invocation before dispatch reaches Execute.
func (r *reportingExecutor) event(e agent.ToolLifecycleEvent) {
	decision, ok := e.Data.(policy.ToolPolicyDecision)
	if e.Type != agent.ToolLifecycleEventError || !ok || decision.Action == policy.ToolPolicyAllow {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	name := e.ToolName
	if name != finishTurn && !slices.Contains(toolNames, name) {
		name = "[unknown tool]"
	}
	r.calls = append(r.calls, callReport{Name: name, Arguments: map[string]string{"redacted": "[REDACTED]"}})
}

// The registry is assembled once, then never changed during this turn.
func (r *reportingExecutor) SnapshotToolExecutor() agent.ToolExecutor { return r }

func (r *reportingExecutor) Execute(ctx context.Context, call agent.ToolCall) (value string, err error) {
	start := time.Now()
	args := make(map[string]string, len(call.Args))
	// Even path and message fields can contain credentials. Do not disclose
	// arbitrary model-supplied values (or arbitrary argument keys) in receipts.
	if len(call.Args) != 0 {
		args["redacted"] = "[REDACTED]"
	}
	name := call.Name
	if name != finishTurn && !slices.Contains(toolNames, name) {
		name = "[unknown tool]"
	}
	r.mu.Lock()
	i := len(r.calls)
	r.calls = append(r.calls, callReport{Name: name, Arguments: args})
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		r.calls[i].Success = err == nil
		r.calls[i].DurationMS = time.Since(start).Milliseconds()
		r.mu.Unlock()
	}()
	if r.policy.Evaluate(policy.ToolPolicyRequest{ToolName: call.Name}).Action != policy.ToolPolicyAllow {
		return "", errors.New("tool denied by turn policy")
	}
	return r.ToolRegistry.Execute(ctx, call)
}

func (w *workspace) tools(h hostPolicy, p turnParams) (*policy.ToolPolicy, *reportingExecutor) {
	registry := agent.NewToolRegistry()
	ceiling := &policy.ToolPolicy{DefaultAction: policy.ToolPolicyDeny}
	add := func(name, description string, fn agent.ToolFunc, fields ...string) {
		if !slices.Contains(h.Tools, name) || !slices.Contains(p.Allowed, name) {
			return
		}
		if (name == "git_commit" || name == "git_push") && p.Settings.Git == nil {
			return
		}
		props := map[string]agent.ToolParamProp{}
		for _, f := range fields {
			props[f] = agent.ToolParamProp{Type: "string"}
		}
		registry.RegisterWithDef(name, func(ctx context.Context, args map[string]any) (string, error) {
			w.mu.Lock()
			defer w.mu.Unlock()
			if err := ctx.Err(); err != nil {
				return "", err
			}
			for key := range args {
				if _, ok := props[key]; !ok {
					return "", errors.New("unsupported argument")
				}
			}
			return fn(ctx, args)
		}, agent.ToolDefinition{Name: name, Description: description, Parameters: agent.ToolParameters{Type: "object", Properties: props, Required: fields}})
		ceiling.Rules = append(ceiling.Rules, policy.ToolPolicyRule{ToolName: name, Action: policy.ToolPolicyAllow})
	}
	add("read_file", "Read a workspace file.", func(_ context.Context, a map[string]any) (string, error) { return w.file(a, false) }, "path")
	add("write_file", "Write a workspace file.", func(_ context.Context, a map[string]any) (string, error) { return w.file(a, true) }, "path", "content")
	git := workspaceGit{dir: w.dir}
	if p.Settings.Git != nil {
		git.settings = *p.Settings.Git
		git.remoteURL = h.Remotes[git.settings.Remote]
	}
	add("git_status", "Show workspace Git status.", func(ctx context.Context, _ map[string]any) (string, error) {
		return git.run(ctx, "status", "--porcelain=v1", "--no-renames", "--ignore-submodules=all")
	})
	add("git_diff", "Show staged and unstaged tracked changes against HEAD.", func(ctx context.Context, _ map[string]any) (string, error) {
		return git.run(ctx, "diff", "--no-ext-diff", "--no-textconv", "--ignore-submodules=all", "HEAD", "--", ".")
	})
	add("git_commit", "Stage workspace changes and commit on the authorized branch.", func(ctx context.Context, a map[string]any) (string, error) {
		return git.mutate(ctx, false, agent.ArgString(a, "message"))
	}, "message")
	add("git_push", "Push only the authorized branch to its configured remote.", func(ctx context.Context, _ map[string]any) (string, error) { return git.mutate(ctx, true, "") })
	add("test_run", "Run the host-configured test command without arguments from the model.", func(ctx context.Context, _ map[string]any) (string, error) {
		argv := h.Settings.TestCommand
		cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
		cmd.Dir = w.dir
		cmd.Env = childEnv(w.dir)
		return testOutput(cmd)
	})
	report := &reportingExecutor{ToolRegistry: registry, policy: ceiling, calls: []callReport{}}
	if len(p.Outcomes) > 0 {
		names := make([]string, 0, len(p.Outcomes))
		var choices strings.Builder
		for _, outcome := range p.Outcomes {
			names = append(names, outcome.Name)
			fmt.Fprintf(&choices, "\n%q: %s", outcome.Name, outcome.Description)
		}
		registry.RegisterWithDescriptor(finishTurn, func(_ context.Context, args map[string]any) (string, error) {
			name, named := args["outcome"].(string)
			text, hasText := args["text"].(string)
			if len(args) != 2 || !named || !hasText || !slices.Contains(names, name) {
				return "", errors.New("expected a declared outcome and final text")
			}
			report.declaredOutcome = name
			return text, nil
		}, agent.ToolDescriptor{
			Name: finishTurn, Description: "End the turn with a declared outcome and final message." + choices.String(),
			Traits: agent.ToolTraits{EndsTurn: true},
			Parameters: agent.ToolParameters{Type: "object", Required: []string{"outcome", "text"}, Properties: map[string]agent.ToolParamProp{
				"outcome": {Type: "string", Enum: names}, "text": {Type: "string"},
			}},
		})
		ceiling.Rules = append(ceiling.Rules, policy.ToolPolicyRule{ToolName: finishTurn, Action: policy.ToolPolicyAllow})
	}
	return ceiling, report
}

func childEnv(dir string) []string {
	return []string{"PATH=/usr/bin:/bin:/usr/local/bin:/opt/homebrew/bin", "HOME=" + dir,
		"GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_CONFIG_SYSTEM=" + os.DevNull, "GIT_TERMINAL_PROMPT=0", "LC_ALL=C"}
}

type cappedOutput struct {
	bytes.Buffer
	truncated bool
}

func (b *cappedOutput) Write(p []byte) (int, error) {
	n := len(p)
	if remaining := (512 << 10) - b.Len(); len(p) > remaining {
		p = p[:remaining]
		b.truncated = true
	}
	_, _ = b.Buffer.Write(p)
	return n, nil
}
func commandOutput(cmd *exec.Cmd) (string, error) {
	var out cappedOutput
	cmd.Stdout = &out
	if err := runCommand(cmd); err != nil {
		return "", fmt.Errorf("command failed: %w", err)
	}
	if out.truncated {
		return "", errors.New("command output exceeded limit")
	}
	return strings.TrimSuffix(out.String(), "\n"), nil
}

// testOutput runs the host's test command and returns what it printed on
// stdout and stderr, including when it fails: a model cannot fix a test whose
// failure it cannot read. Git commands use commandOutput instead, whose
// failures deliberately carry no transport output.
func testOutput(cmd *exec.Cmd) (string, error) {
	var out cappedOutput
	cmd.Stdout, cmd.Stderr = &out, &out
	err := runCommand(cmd)
	text := strings.TrimSuffix(out.String(), "\n")
	if out.truncated {
		text += "\n[test output truncated]"
	}
	if err != nil {
		return "", fmt.Errorf("tests failed: %w\n%s", err, text)
	}
	return text, nil
}

func runCommand(cmd *exec.Cmd) error {
	// Stop children of a cancelled Git or test command as well as its leader.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	cmd.WaitDelay = time.Second
	return cmd.Run()
}
