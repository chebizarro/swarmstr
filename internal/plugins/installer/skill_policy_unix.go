//go:build unix

package installer

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
)

func trustedSkillPolicyExecutable(command string) (string, error) {
	if !filepath.IsAbs(command) || filepath.Clean(command) != command {
		return "", fmt.Errorf("before_install requires a canonical absolute executable path")
	}
	dir, err := filepath.EvalSymlinks(filepath.Dir(command))
	if err != nil {
		return "", fmt.Errorf("cannot resolve before_install executable directory: %w", err)
	}
	executable := filepath.Join(dir, filepath.Base(command))
	for p := executable; ; p = filepath.Dir(p) {
		info, err := os.Lstat(p)
		if err != nil {
			return "", fmt.Errorf("cannot verify before_install executable path: %w", err)
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok || (st.Uid != 0 && int(st.Uid) != os.Geteuid()) {
			return "", fmt.Errorf("untrusted owner on before_install executable path")
		}
		if p == executable {
			if !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 || info.Mode()&(os.ModeSetuid|os.ModeSetgid) != 0 {
				return "", fmt.Errorf("before_install must be a regular, non-setid executable")
			}
		} else if !info.IsDir() {
			return "", fmt.Errorf("invalid before_install executable ancestor")
		}
		// A system sticky directory does not allow other users to replace a
		// verified owned child, so e.g. an owned development fixture under /tmp works.
		if info.Mode().Perm()&0022 != 0 && !(info.IsDir() && info.Mode()&os.ModeSticky != 0 && st.Uid == 0) {
			return "", fmt.Errorf("before_install executable path is writable by other users")
		}
		if p == filepath.Dir(p) {
			break
		}
	}
	return executable, nil
}

func configureSkillPolicyProcess(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if err == syscall.ESRCH {
			return os.ErrProcessDone
		}
		return err
	}
}
