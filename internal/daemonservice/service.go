// Package daemonservice owns platform service registration and lifecycle. It
// never provisions identities, onboards a daemon, or removes user data.
package daemonservice

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

// ExitConfig identifies a startup rejected before a daemon could run. A
// supervisor should not retry it until an operator fixes the configuration.
const ExitConfig = 78

const (
	Stopped      = "stopped"
	Starting     = "starting"
	Running      = "running"
	Failed       = "failed"
	NotInstalled = "not-installed"
	marker       = "Metiq daemon service owner v1"
)

// Status reports supervisor state, not gateway health. A running process has
// unknown readiness until the client authenticates to its gateway.
type Status struct {
	State     string `json:"state"`
	Readiness string `json:"readiness"`
	PID       int    `json:"pid,omitempty"`
}

func status(state string, pid int) Status {
	ready := "not-applicable"
	if state == Running || state == Starting {
		ready = "unknown"
	}
	return Status{state, ready, pid}
}

type Spec struct {
	Binary, Bootstrap, Config, Log string
	StateHome, Identity            string // explicit Windows service home and identity
	ReconcileLegacy                bool
	// Autostart starts the daemon at user login (systemd user default.target,
	// launchd RunAtLoad). Off by default: registration alone never activates.
	Autostart bool
}

func (s Spec) args() []string {
	return []string{"--supervised", "--bootstrap", s.Bootstrap, "--config", s.Config}
}

func validPath(p string) bool {
	return filepath.IsAbs(p) && utf8.ValidString(p) && !strings.ContainsAny(p, "\x00\r\n")
}

func (s Spec) validate() error {
	for _, p := range []struct{ name, value string }{{"binary", s.Binary}, {"bootstrap", s.Bootstrap}, {"config", s.Config}, {"log", s.Log}} {
		if !validPath(p.value) {
			return fmt.Errorf("service %s must be an absolute path without line breaks", p.name)
		}
	}
	return nil
}

type Backend interface {
	Install(context.Context, Spec) error
	Uninstall(context.Context) error
	Start(context.Context) error
	Stop(context.Context) error
	Restart(context.Context) error
	Status(context.Context) (Status, error)
}

type Runner func(context.Context, string, ...string) (string, error)

func run(ctx context.Context, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	// The parsers use stable English diagnostics to distinguish absent jobs
	// from inaccessible supervisors. Do not expose raw command output (it may
	// include environment variables in launchctl print).
	cmd.Env = append(os.Environ(), "LC_ALL=C", "SYSTEMD_COLORS=0")
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// readDescriptor rejects links and special files rather than adopting them.
func readDescriptor(path string) ([]byte, error) {
	st, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, fmt.Errorf("refusing non-regular service descriptor %s", path)
	}
	data, err := os.ReadFile(path)
	if data == nil && err == nil {
		data = []byte{}
	}
	return data, err
}

// publishDescriptor uses a same-directory temporary file. First installation
// and migration backups never overwrite an existing destination.
func publishDescriptor(path string, data, previous []byte) error {
	if previous != nil && bytes.Equal(data, previous) {
		return nil
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".metiq-service-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, writeErr := f.Write(data)
	if err := errors.Join(writeErr, f.Close()); err != nil {
		return err
	}
	if previous == nil {
		return os.Link(f.Name(), path)
	}
	current, err := readDescriptor(path)
	if err != nil {
		return err
	}
	if !bytes.Equal(current, previous) {
		return fmt.Errorf("service descriptor changed: %s", path)
	}
	return os.Rename(f.Name(), path)
}

func removeDescriptor(path string, previous []byte) error {
	current, err := readDescriptor(path)
	if err != nil {
		return err
	}
	if current == nil {
		return nil
	}
	if !bytes.Equal(current, previous) {
		return fmt.Errorf("service descriptor changed: %s", path)
	}
	return os.Remove(path)
}

// StateDir is the shared home-relative storage used by manual and supervised
// metiqd (including the default session store).
func StateDir(home string) string { return filepath.Join(home, ".metiq") }

var ErrUserTaskHome = errors.New("user task requires the current Windows profile home")

// ErrUserTaskNeedsLimitedToken reports a pre-dispatch refusal, not an unknown launch outcome.
var ErrUserTaskNeedsLimitedToken = errors.New("the Windows account has no non-elevated token for an interactive user task; sign in with a standard account or enable UAC")

var ErrStateInUse = errors.New("metiq daemon state is already in use")

// LockState holds an OS-managed lock for the lifetime of a daemon. Leave the
// file in place: unlinking a lock file would let a second inode be locked.
func LockState(dir string) (func(), error) { return lock(dir, "daemon.lock") }

// LockInstall serializes mutations to one install prefix.
func LockInstall(dir string) (func(), error) { return lock(dir, "install.lock") }

// LockUpdatePolicy serializes hold changes with install activation.
func LockUpdatePolicy(dir string) (func(), error) { return lock(dir, "update.lock") }

func lock(dir, name string) (func(), error) {
	if !filepath.IsAbs(dir) {
		return nil, errors.New("metiq state directory must be absolute")
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := tryLock(f); err != nil {
		f.Close()
		return nil, err
	}
	return func() { _ = f.Close() }, nil
}

func checkState(home string) error {
	release, err := LockState(StateDir(home))
	if err == nil {
		release()
	}
	return err
}

func fields(out, sep string) map[string]string {
	m := make(map[string]string)
	for _, line := range strings.Split(out, "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(line), sep); ok {
			m[k] = v
		}
	}
	return m
}
