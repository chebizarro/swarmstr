//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris

package memory

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

func tryAuthorityLock(f *os.File) error {
	err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
	if errors.Is(err, unix.EWOULDBLOCK) {
		return ErrAuthorityLocked
	}
	return err
}

func replaceAuthoritySnapshot(src, dst string) error { return os.Rename(src, dst) }

func singleAuthorityLink(f *os.File) (bool, error) {
	var stat unix.Stat_t
	err := unix.Fstat(int(f.Fd()), &stat)
	return stat.Nlink == 1, err
}

func syncAuthorityDirectory(path string) error {
	d, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}
