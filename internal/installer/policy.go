package installer

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"metiq/internal/daemonservice"
)

var ErrHeld = errors.New("Metiq updates are held (clear with update.hold)")

func Hold(home string) (bool, error) {
	data, err := os.ReadFile(filepath.Join(daemonservice.StateDir(home), "update.hold"))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	switch {
	case bytes.Equal(data, []byte("true\n")):
		return true, nil
	case bytes.Equal(data, []byte("false\n")):
		return false, nil
	default:
		return false, errors.New("invalid Metiq update hold policy")
	}
}

func SetHold(home string, held bool) error {
	dir := daemonservice.StateDir(home)
	unlock, err := daemonservice.LockUpdatePolicy(dir)
	if err != nil {
		return err
	}
	defer unlock()
	return atomicWrite(dir, "update.hold", []byte(fmt.Sprintf("%t\n", held)))
}

func atomicWrite(dir, name string, data []byte) error {
	f, err := os.CreateTemp(dir, ".write-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	return replace(f.Name(), filepath.Join(dir, name))
}
