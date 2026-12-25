//go:build !windows

package main

import (
	"os"
	"os/exec"
	"testing"
)

func ownDesktopTestFile(*testing.T, string) {}

func desktopTestPipe(t *testing.T) (*os.File, *os.File) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	return r, w
}
func inheritDesktopTestPipes(_ *testing.T, cmd *exec.Cmd, r, w *os.File) {
	cmd.ExtraFiles = []*os.File{r, w}
	cmd.Args = append(cmd.Args, "--desktop-handoff=3,4")
}
