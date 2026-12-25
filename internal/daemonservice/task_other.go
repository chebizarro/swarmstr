//go:build !windows

package daemonservice

import (
	"context"
	"errors"
)

var errUserTaskUnsupported = errors.New("--user-task is only supported on Windows")

func NewUserTask(string) (Backend, error)                      { return nil, errUserTaskUnsupported }
func WatchUserTask(string, context.CancelFunc) (func(), error) { return nil, errUserTaskUnsupported }
