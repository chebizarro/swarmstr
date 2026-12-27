package commandanalysis

import (
	"fmt"
	"path/filepath"
	"strings"
)

// An approval pins a native image, not an implicit PATHEXT script handler.
// Script operands must be passed to a separately pinned interpreter.
func windowsExecutableExtension(ext string) bool {
	return strings.EqualFold(ext, ".exe") || strings.EqualFold(ext, ".com")
}

func resolveWindowsExecutable(name string) (string, error) {
	// The approved argv is also the execution argv. Require an absolute
	// native path so neither the caller's directory, process PATH, PATHEXT
	// order nor a pathname alias can select a different file at launch.
	if !filepath.IsAbs(name) || strings.ContainsRune(name[len(filepath.VolumeName(name)):], ':') || !windowsExecutableExtension(filepath.Ext(name)) {
		return "", fmt.Errorf("approval requires an absolute native Windows executable path, got %q", name)
	}
	canonical, err := canonicalFilePath(name)
	if err != nil {
		return "", err
	}
	if !strings.EqualFold(filepath.Clean(name), canonical) {
		return "", fmt.Errorf("approval requires the canonical Windows executable path, got %q", name)
	}
	return canonical, nil
}
