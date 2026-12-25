package main

import (
	"errors"
	"metiq/internal/desktoplocal"
	"os"

	"golang.org/x/sys/windows"
)

func desktopPipe(fd uintptr, _ bool) (*os.File, error) {
	h := windows.Handle(fd)
	kind, err := windows.GetFileType(h)
	if err != nil || kind != windows.FILE_TYPE_PIPE {
		return nil, errors.New("desktop handoff requires inherited pipe handles")
	}
	if err := windows.SetHandleInformation(h, windows.HANDLE_FLAG_INHERIT, 0); err != nil {
		return nil, err
	}
	return os.NewFile(fd, "desktop-handoff"), nil
}

func useDesktopFileOwner() error { return desktoplocal.UseFileOwner() }
func prepareDesktopPaths(dir string, files ...string) error {
	return desktoplocal.PreparePaths(dir, files...)
}
