package memory

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

var ErrAuthorityLocked = errors.New("memory authority already open for writing")

// Never unlink the lock: another opener may already hold the same inode open.
func lockMemoryAuthority(path string) (*os.File, error) {
	f, err := os.OpenFile(path+".lock", os.O_RDWR|os.O_CREATE, 0600)
	if err != nil {
		return nil, err
	}
	if err := tryAuthorityLock(f); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("lock %s: %w", path, err)
	}
	if err := requireSingleAuthorityLink(path); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil // Closing the OS handle releases the lock, including on death.
}

func canonicalAuthorityPath(path string) (string, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return "", err
	}
	canonical, err := filepath.EvalSymlinks(path)
	if err == nil {
		return canonical, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	// A dangling store symlink must not be treated as a new store path.
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("unresolved authority path %s", path)
	}
	dir, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, filepath.Base(path)), nil
}

// Hard-linked database names would have independent locks and WAL sidecars.
func requireSingleAuthorityLink(path string) error {
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("memory authority is not a regular file: %s", path)
	}
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	if ok, err := singleAuthorityLink(f); err != nil {
		return err
	} else if !ok {
		return fmt.Errorf("memory authority must not be hard-linked: %s", path)
	}
	return nil
}
