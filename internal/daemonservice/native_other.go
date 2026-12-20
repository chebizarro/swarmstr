//go:build !linux && !darwin && !windows

package daemonservice

import (
	"fmt"
	"runtime"
)

func New(string) (Backend, error) {
	return nil, fmt.Errorf("daemon service management is not supported on %s", runtime.GOOS)
}
