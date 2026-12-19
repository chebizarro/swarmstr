package workspace

import (
	"context"
	"io"
	"io/fs"
	"os"
)

// SessionFileName checks workspace containment and returns the get/stat path.
func SessionFileName(root, value string) (string, error) { return normalizeTouchedPath(root, value) }

// SessionFileStat never follows a leaf symlink or opens nonregular objects.
func SessionFileStat(root *os.Root, name string) (fs.FileInfo, error) {
	info, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, ErrNotRegular
	}
	return info, nil
}

func ReadSessionFileBytes(ctx context.Context, root *os.Root, name string, limit int64) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	before, err := SessionFileStat(root, name)
	if err != nil {
		return nil, err
	}
	if before.Size() > limit {
		return nil, ErrTooLarge
	}
	file, err := root.OpenFile(name, os.O_RDONLY|sessionFileNonblock, 0)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || !os.SameFile(before, info) {
		return nil, ErrNotRegular
	}
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, ErrTooLarge
	}
	return data, ctx.Err()
}
