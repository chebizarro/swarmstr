package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/windows"
	"metiq/internal/desktoplocal"
)

func inheritDesktopPipes(cmd *exec.Cmd, r, w *os.File) error {
	for _, h := range []windows.Handle{windows.Handle(r.Fd()), windows.Handle(w.Fd())} {
		if err := windows.SetHandleInformation(h, windows.HANDLE_FLAG_INHERIT, windows.HANDLE_FLAG_INHERIT); err != nil {
			return err
		}
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{AdditionalInheritedHandles: []syscall.Handle{syscall.Handle(r.Fd()), syscall.Handle(w.Fd())}, HideWindow: true}
	cmd.Args = append(cmd.Args, fmt.Sprintf("--desktop-handoff=%d,%d", r.Fd(), w.Fd()))
	return nil
}

func openDesktopPrivate(path string) (*os.File, error) {
	if err := desktoplocal.CheckLocation(path); err != nil {
		return nil, err
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, err
	}
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	handle, err := windows.CreateFile(name, windows.GENERIC_READ, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return nil, err
	}
	var info windows.ByHandleFileInformation
	err = windows.GetFileInformationByHandle(handle, &info)
	if err == nil && info.FileAttributes&(windows.FILE_ATTRIBUTE_REPARSE_POINT|windows.FILE_ATTRIBUTE_DIRECTORY) != 0 {
		err = windows.ERROR_ACCESS_DENIED
	}
	if err == nil {
		err = desktoplocal.OwnerOnly(path, user.User.Sid, false)
	}
	if err != nil {
		windows.CloseHandle(handle)
		return nil, err
	}
	return os.NewFile(uintptr(handle), path), nil
}

func prepareDesktopMarker(path string) error {
	if err := desktoplocal.UseFileOwner(); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(filepath.Dir(path)), 0700); err != nil {
		return err
	}
	return desktoplocal.PreparePaths(filepath.Dir(path), path)
}
