//go:build darwin || linux

package main

import "golang.org/x/sys/unix"

func chatNoEcho(fd int) (func() error, error) {
	old, err := unix.IoctlGetTermios(fd, chatGetTermios)
	if err != nil {
		return nil, err
	}
	next := *old
	next.Lflag &^= unix.ECHO | unix.ECHONL
	next.Lflag |= unix.ICANON | unix.ISIG
	next.Iflag |= unix.ICRNL
	if err := unix.IoctlSetTermios(fd, chatSetTermios, &next); err != nil {
		return nil, err
	}
	return func() error { return unix.IoctlSetTermios(fd, chatSetTermios, old) }, nil
}
