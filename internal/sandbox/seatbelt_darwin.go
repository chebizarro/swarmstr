package sandbox

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
)

const seatbeltProfile = `(version 1)
(deny default)
; No child processes: Seatbelt does not provide a process namespace or a way
; for the caller to reap detached descendants on completion.
(allow process-exec)
; dyld opens the root directory itself during startup.
(allow file-read* (literal "/"))
(allow file-read* file-map-executable (subpath "/System/Library") (subpath "/usr/lib")
                  (subpath "/usr/bin") (subpath "/bin") (literal "/dev/null")
                  (literal "/dev/urandom") (literal "/dev/random"))
(allow file-write-data (literal "/dev/null"))
(allow file-read* file-write* (subpath (param "SCRATCH")))
(allow file-read* file-map-executable (subpath (param "WORKSPACE")))
(allow sysctl-read (sysctl-name-prefix "hw.") (sysctl-name "kern.osrelease")
                   (sysctl-name "kern.osproductversion") (sysctl-name "kern.osvariant_status"))
`

func init() { mustRegisterBackend(nativeDriver{name: "seatbelt", run: runSeatbelt}) }

func runSeatbelt(ctx context.Context, cfg Config, argv []string, workdir string, run func(*exec.Cmd) (Result, error)) (Result, error) {
	scratch, err := os.MkdirTemp("/private/tmp", "metiq-seatbelt-")
	if err != nil {
		return Result{}, err
	}
	defer os.RemoveAll(scratch)
	home := filepath.Join(scratch, "home")
	tmp := filepath.Join(scratch, "tmp")
	for _, dir := range []string{home, tmp} {
		if err := os.Mkdir(dir, 0700); err != nil {
			return Result{}, err
		}
	}
	workspace := cfg.WorkspaceDir
	if workspace == "" {
		workspace = scratch
	} else {
		hostHome, err := os.UserHomeDir()
		if err != nil {
			return Result{}, err
		}
		hostHome, err = filepath.EvalSymlinks(hostHome)
		if err != nil {
			return Result{}, err
		}
		if nativeContains(workspace, hostHome) {
			return Result{}, fmt.Errorf("sandbox workspace cannot expose the host home")
		}
		for _, system := range []string{"/System", "/usr", "/bin", "/sbin", "/dev"} {
			if nativeContains(workspace, system) || nativeContains(system, workspace) {
				return Result{}, fmt.Errorf("sandbox workspace overlaps a system path")
			}
		}
	}
	dir := workspace
	if workdir != "" {
		if cfg.WorkspaceDir == "" {
			return Result{}, fmt.Errorf("workdir requires an approved workspace")
		}
		if !filepath.IsAbs(workdir) {
			workdir = filepath.Join(workspace, workdir)
		}
		dir, err = filepath.EvalSymlinks(workdir)
		if err != nil || !nativeContains(workspace, dir) {
			return Result{}, fmt.Errorf("workdir must resolve inside the workspace")
		}
	}
	profile := seatbeltProfile
	if cfg.WorkspaceDir != "" && cfg.WorkspaceAccess == "read_write" {
		profile += `(allow file-write* (subpath (param "WORKSPACE")))
(deny file-write-unlink (literal (param "WORKSPACE")))
`
	}
	cmd := exec.CommandContext(ctx, "/usr/bin/sandbox-exec", append([]string{"-p", profile, "-D", "SCRATCH=" + scratch, "-D", "WORKSPACE=" + workspace, "--"}, argv...)...)
	cmd.Dir = dir
	cmd.Env = []string{"PATH=" + nativePATH, "HOME=" + home, "TMPDIR=" + tmp, "LANG=C"}
	return run(cmd)
}
