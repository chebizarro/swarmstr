//go:build windows

package memory

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

func tryAuthorityLock(f *os.File) error {
	var region windows.Overlapped
	err := windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &region)
	if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
		return ErrAuthorityLocked
	}
	return err
}

func replaceAuthoritySnapshot(src, dst string) error {
	from, err := windows.UTF16PtrFromString(src)
	if err != nil {
		return err
	}
	to, err := windows.UTF16PtrFromString(dst)
	if err != nil {
		return err
	}
	return windows.MoveFileEx(from, to, windows.MOVEFILE_REPLACE_EXISTING|windows.MOVEFILE_WRITE_THROUGH)
}

func singleAuthorityLink(f *os.File) (bool, error) {
	var info windows.ByHandleFileInformation
	err := windows.GetFileInformationByHandle(windows.Handle(f.Fd()), &info)
	return info.NumberOfLinks == 1, err
}

// MoveFileEx above requests write-through replacement on Windows.
func syncAuthorityDirectory(string) error { return nil }
