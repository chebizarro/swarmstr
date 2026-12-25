//go:build !windows

package main

import (
	"errors"
	"golang.org/x/sys/unix"
	"os"
)

func desktopPipe(fd uintptr, write bool) (*os.File, error) {
	var st unix.Stat_t
	flags, err := unix.FcntlInt(fd, unix.F_GETFL, 0)
	want := unix.O_RDONLY
	if write {
		want = unix.O_WRONLY
	}
	if err != nil || flags&unix.O_ACCMODE != want || unix.Fstat(int(fd), &st) != nil || st.Mode&unix.S_IFMT != unix.S_IFIFO {
		return nil, errors.New("desktop handoff requires inherited pipe ends")
	}
	// Avoid leaking the lease or frames into any subprocess.
	unix.CloseOnExec(int(fd))
	return os.NewFile(fd, "desktop-handoff"), nil
}

func useDesktopFileOwner() error { return nil }

func prepareDesktopPaths(_ ...string) error { return nil }
