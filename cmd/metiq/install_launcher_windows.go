package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"metiq/internal/installlayout"
)

func runInstallLauncher() {
	self, err := os.Executable()
	if err != nil {
		return
	}
	name := filepath.Base(self)
	if !strings.EqualFold(name, "metiq.exe") && !strings.EqualFold(name, "metiqd.exe") {
		return
	}
	target, err := installlayout.ResolveLauncher(self)
	if err == nil && target == self {
		return
	}
	if err == nil {
		cmd := exec.Command(target, os.Args[1:]...)
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
		err = cmd.Run()
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			os.Exit(exit.ExitCode())
		}
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "metiq launcher:", err)
		os.Exit(1)
	}
	os.Exit(0)
}
