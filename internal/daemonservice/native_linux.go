package daemonservice

import (
	"fmt"
	"os"
	"path/filepath"
)

func New(home string) (Backend, error) {
	if os.Geteuid() == 0 || !validPath(home) {
		return nil, fmt.Errorf("systemd registration requires an unprivileged user with an absolute home directory")
	}
	root := os.Getenv("XDG_CONFIG_HOME")
	if root == "" {
		root = filepath.Join(home, ".config")
	}
	if !validPath(root) {
		return nil, fmt.Errorf("XDG_CONFIG_HOME must be absolute")
	}
	path := filepath.Join(root, "systemd", "user", unitName)
	legacyPath := filepath.Join(home, ".config", "systemd", "user", unitName)
	if path != legacyPath {
		if _, err := os.Lstat(legacyPath); !os.IsNotExist(err) {
			if err != nil {
				return nil, err
			}
			return nil, fmt.Errorf("conflicting service descriptor at %s outside XDG_CONFIG_HOME; resolve it before using the service owner", legacyPath)
		}
	}
	return systemd{home, path, run}, nil
}
