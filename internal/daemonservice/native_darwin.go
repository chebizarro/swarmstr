package daemonservice

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

func New(home string) (Backend, error) {
	uid := os.Geteuid()
	if uid == 0 || !validPath(home) {
		return nil, fmt.Errorf("launchd registration requires a GUI user with an absolute home directory")
	}
	return launchd{home, fmt.Sprintf("gui/%d", uid), run, waitLaunchExit}, nil
}

func waitLaunchExit(ctx context.Context, pid int) error {
	fd, err := unix.Kqueue()
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	change := unix.Kevent_t{Ident: uint64(pid), Filter: unix.EVFILT_PROC, Flags: unix.EV_ADD | unix.EV_ONESHOT, Fflags: unix.NOTE_EXIT}
	if _, err = unix.Kevent(fd, []unix.Kevent_t{change}, nil, nil); errors.Is(err, unix.ESRCH) {
		return nil
	}
	if err != nil {
		return err
	}
	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = time.Now().Add(45 * time.Second)
	}
	events := make([]unix.Kevent_t, 1)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return context.DeadlineExceeded
		}
		timeout := unix.NsecToTimespec(int64(remaining))
		n, err := unix.Kevent(fd, nil, events, &timeout)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return err
		}
		if n == 0 {
			return context.DeadlineExceeded
		}
		return nil
	}
}
