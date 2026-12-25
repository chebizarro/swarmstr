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
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("rename temp file: %w", err)
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return fmt.Errorf("open destination directory: %w", err)
	}
	defer dir.Close()
	if err := dir.Sync(); err != nil {
		return fmt.Errorf("sync destination directory: %w", err)
	}
	return nil
}
