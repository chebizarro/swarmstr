//go:build unix

package workspace

import "syscall"

const sessionFileNonblock = syscall.O_NONBLOCK
