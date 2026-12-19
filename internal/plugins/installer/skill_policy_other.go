//go:build !unix

package installer

import (
	"fmt"
	"os/exec"
)

func trustedSkillPolicyExecutable(string) (string, error) {
	return "", fmt.Errorf("before_install executable ownership verification is unavailable on this platform")
}

func configureSkillPolicyProcess(*exec.Cmd) {}
