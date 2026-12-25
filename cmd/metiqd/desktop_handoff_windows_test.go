package main

import (
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"testing"

	"golang.org/x/sys/windows"
)

func desktopTestPipe(t *testing.T) (*os.File, *os.File) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	return r, w
}
func inheritDesktopTestPipes(t *testing.T, cmd *exec.Cmd, r, w *os.File) {
	t.Helper()
	for _, h := range []windows.Handle{windows.Handle(r.Fd()), windows.Handle(w.Fd())} {
		if err := windows.SetHandleInformation(h, windows.HANDLE_FLAG_INHERIT, windows.HANDLE_FLAG_INHERIT); err != nil {
			t.Fatal(err)
		}
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{AdditionalInheritedHandles: []syscall.Handle{syscall.Handle(r.Fd()), syscall.Handle(w.Fd())}}
	cmd.Args = append(cmd.Args, fmt.Sprintf("--desktop-handoff=%d,%d", r.Fd(), w.Fd()))
}
