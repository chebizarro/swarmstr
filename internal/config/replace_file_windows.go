package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

// ReplaceSyncedFile publishes a flushed, closed temporary file from the target
// directory. A POSIX-style fsync of a read-only directory handle is not
// supported here; request write-through from the same-volume move instead.
func ReplaceSyncedFile(tmpPath, path string) error {
	from, err := replacementPath(tmpPath)
	if err != nil {
		return err
	}
	to, err := replacementPath(path)
	if err != nil {
		return err
	}
	if err := windows.MoveFileEx(from, to, windows.MOVEFILE_REPLACE_EXISTING|windows.MOVEFILE_WRITE_THROUGH); err != nil {
		return &os.LinkError{Op: "rename", Old: tmpPath, New: path, Err: err}
	}
	return nil
}

func replacementPath(path string) (*uint16, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("resolve replacement path: %w", err)
	}
	// Use the Windows extended path spelling for paths beyond MAX_PATH.
	if len(abs) >= 248 && !strings.HasPrefix(abs, `\\?\`) && !strings.HasPrefix(abs, `\\.\`) {
		if strings.HasPrefix(abs, `\\`) {
			abs = `\\?\UNC\` + abs[2:]
		} else {
			abs = `\\?\` + abs
		}
	}
	return windows.UTF16PtrFromString(abs)
}
