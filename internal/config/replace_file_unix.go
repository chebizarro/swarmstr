//go:build !windows

package config

import (
	"fmt"
	"os"
	"path/filepath"
)

// ReplaceSyncedFile publishes a flushed, closed temporary file from the target
// directory, then synchronizes the directory entry.
func ReplaceSyncedFile(tmpPath, path string) error {
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return fmt.Errorf("open destination directory: %w", err)
	}
	defer dir.Close()
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("rename temp file: %w", err)
	}
	if err := dir.Sync(); err != nil {
		return &DirectorySyncError{Err: err}
	}
	return nil
}
