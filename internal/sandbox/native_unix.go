//go:build darwin || (linux && (amd64 || arm64))

package sandbox

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const nativePATH = "/usr/bin:/bin"

type nativeDriver struct {
	name string
	run  func(context.Context, Config, []string, string) (Result, error)
}

func (d nativeDriver) Name() string { return d.name }
func (d nativeDriver) New(cfg Config) (SandboxRunner, error) {
	if err := validateNativeConfig(cfg); err != nil {
		return nil, fmt.Errorf("%s: %w", d.name, err)
	}
	if cfg.WorkspaceDir != "" {
		path, err := nativeWorkspace(cfg.WorkspaceDir)
		if err != nil {
			return nil, err
		}
		cfg.WorkspaceDir = path
	}
	if err := d.probe(context.Background()); err != nil {
		return nil, err
	}
	return nativeRunner{driver: d, cfg: cfg}, nil
}

func (d nativeDriver) probe(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	res, err := d.run(ctx, Config{}, []string{"/usr/bin/true"}, "")
	if err != nil {
		return fmt.Errorf("%s sandbox unavailable: %w", d.name, err)
	}
	if res.ExitCode != 0 || res.TimedOut {
		return fmt.Errorf("%s sandbox probe failed (exit %d): %s", d.name, res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	return nil
}

type nativeRunner struct {
	driver nativeDriver
	cfg    Config
}

func (r nativeRunner) Driver() string { return r.driver.name }
func (r nativeRunner) Run(ctx context.Context, argv, env []string, workdir string) (Result, error) {
	if len(argv) == 0 || argv[0] == "" || strings.HasPrefix(argv[0], "-") {
		return Result{}, fmt.Errorf("invalid sandbox executable")
	}
	// Do not expose a launcher to caller-controlled loader variables.
	if len(env) != 0 {
		return Result{}, fmt.Errorf("%s does not support environment overrides", r.Driver())
	}
	if r.cfg.WorkspaceDir != "" {
		path, err := nativeWorkspace(r.cfg.WorkspaceDir)
		if err != nil || path != r.cfg.WorkspaceDir {
			return Result{}, fmt.Errorf("sandbox workspace no longer resolves to its approved location")
		}
	}
	limit := r.cfg.timeout()
	if limit == 0 {
		limit = 5 * time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	return r.driver.run(ctx, r.cfg, argv, workdir)
}

func validateNativeConfig(c Config) error {
	if c.AllowNetwork || c.EgressEnforced || len(c.AllowedDomains)+len(c.AllowedCIDRs) != 0 {
		return fmt.Errorf("only disabled networking is supported")
	}
	if c.AllowUnsafeNop || c.MemoryLimit != "" || c.CPULimit != "" || c.DockerImage != "" || c.WritableRootFS || c.PidsLimit != 0 || c.User != "" || c.PersistentRuntime || c.ContainerWorkdir != "" || len(c.CapDrop)+len(c.SecurityOpt)+len(c.Tmpfs)+len(c.Ulimits) != 0 {
		return fmt.Errorf("profile requests constraints unsupported by the native sandbox")
	}
	switch c.WorkspaceAccess {
	case "":
	case "read_only", "read_write":
		if c.WorkspaceDir == "" {
			return fmt.Errorf("workspace access requires an approved workspace directory")
		}
	default:
		return fmt.Errorf("invalid workspace access %q", c.WorkspaceAccess)
	}
	return nil
}

func nativeWorkspace(path string) (string, error) {
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("sandbox workspace must be absolute")
	}
	path, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", fmt.Errorf("resolve sandbox workspace: %w", err)
	}
	info, err := os.Stat(path)
	if err != nil || !info.IsDir() || path == "/" {
		return "", fmt.Errorf("sandbox workspace must be a non-root directory")
	}
	return path, nil
}

func nativeContains(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// No extra descriptors are inherited except explicitly passed launcher setup fds.
func runNativeCommand(ctx context.Context, driver string, cfg Config, cmd *exec.Cmd) (Result, error) {
	limit := cfg.maxOutput()
	out, stderr := &limitedBuffer{limit: limit/2 + limit%2}, &limitedBuffer{limit: limit / 2}
	cmd.Stdout, cmd.Stderr = out, stderr
	cmd.WaitDelay = time.Second
	err := cmd.Run()
	res := Result{Driver: driver, Stdout: out.String(), Stderr: stderr.String()}
	if ctx.Err() == context.DeadlineExceeded {
		res.ExitCode, res.TimedOut = -1, true
		return res, nil
	}
	if ctx.Err() != nil {
		return res, ctx.Err()
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		res.ExitCode = exit.ExitCode()
		return res, nil
	}
	return res, err
}
