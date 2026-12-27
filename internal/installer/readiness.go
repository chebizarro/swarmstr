package installer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/fsnotify/fsnotify"
	"metiq/internal/daemonservice"
)

const (
	readinessFile   = "service-ready.json"
	readinessSignal = "service-ready"
)

type readiness struct {
	PID int    `json:"pid"`
	Tag string `json:"tag"`
}

// MarkServiceReady runs inside the supervised daemon, after initialization.
// It is independent of optional admin HTTP listeners or credentials.
func MarkServiceReady(home, version string) error {
	value, err := json.Marshal(readiness{PID: os.Getpid(), Tag: "v" + strings.TrimPrefix(version, "v")})
	if err != nil {
		return err
	}
	dir := daemonservice.StateDir(home)
	if err := clearServiceReady(home); err != nil {
		return err
	}
	if err := atomicWrite(dir, readinessFile, value); err != nil {
		return err
	}
	// ReadDirectoryChangesW can report the pointer rename before the
	// kernel closes its rename handle. Publish the wakeup only after that
	// syscall has returned; readers never open a still-committing receipt.
	return os.Mkdir(filepath.Join(dir, readinessSignal), 0700)
}

func clearServiceReady(home string) error {
	for _, name := range []string{readinessSignal, readinessFile} {
		err := os.Remove(filepath.Join(daemonservice.StateDir(home), name))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

func WaitServiceReady(ctx context.Context, home, tag string, svc Service) error {
	dir := daemonservice.StateDir(home)
	w, err := fsnotify.NewWatcher()
	if err != nil {
		return err
	}
	defer w.Close()
	if err := w.Add(dir); err != nil {
		return err
	}
	path := filepath.Join(dir, readinessSignal)
	for {
		st, err := os.Lstat(path)
		if err == nil {
			if !st.IsDir() {
				return errors.New("invalid service readiness signal")
			}
			raw, err := os.ReadFile(filepath.Join(dir, readinessFile))
			if err != nil {
				return err
			}
			var got readiness
			if err := json.Unmarshal(raw, &got); err != nil {
				return err
			}
			if got.Tag != tag || got.PID <= 0 {
				return errors.New("wrong generation reported service readiness")
			}
			status, err := svc.Status(ctx)
			if err != nil {
				return err
			}
			if status.State != daemonservice.Running || got.PID != status.PID {
				return errors.New("ready daemon does not match the running service process")
			}
			return nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		for loaded := false; !loaded; {
			select {
			case <-ctx.Done():
				return fmt.Errorf("waiting for service readiness: %w", ctx.Err())
			case err, ok := <-w.Errors:
				if !ok {
					return errors.New("service readiness watch closed")
				}
				return err
			case e, ok := <-w.Events:
				if !ok {
					return errors.New("service readiness watch closed")
				}
				loaded = filepath.Clean(e.Name) == path
			}
		}
	}
}
