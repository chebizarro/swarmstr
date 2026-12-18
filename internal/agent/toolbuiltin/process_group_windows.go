package toolbuiltin

import (
	"errors"
	"os/exec"
)

var errToolProcessGroupUnsupported = errors.New("shell tools requiring Unix process-group cleanup are unsupported on Windows")

func setToolProcessGroup(*exec.Cmd) error {
	return errToolProcessGroupUnsupported
}

func killToolProcessGroup(int) error {
	return errToolProcessGroupUnsupported
}
