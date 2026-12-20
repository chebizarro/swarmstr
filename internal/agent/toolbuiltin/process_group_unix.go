//go:build unix

package toolbuiltin

import (
	"os/exec"
	"syscall"
)

func setToolProcessGroup(cmd *exec.Cmd) error {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	return nil
}

func killToolProcessGroup(pid int) error {
	return syscall.Kill(-pid, syscall.SIGKILL)
}
