package daemonservice

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// InstallService finds only the registration bound to this exact stable
// launcher. Do not restart or remove a service from another prefix.
func InstallService(ctx context.Context, b Backend, binary string, reconcile bool) (Backend, error) {
	if d, ok := b.(systemd); ok && reconcile {
		data, err := readDescriptor(d.path)
		if err != nil {
			return nil, err
		}
		if legacyUnit(data, d.home) {
			_, st, err := d.inspect(ctx)
			if err != nil {
				return nil, err
			}
			if st.State != Stopped && st.State != Failed {
				return nil, errors.New("stop the recognized legacy systemd unit before reconciliation")
			}
			return nil, nil
		}
	}
	owner, ok := b.(interface {
		ownsLauncher(context.Context, string) (bool, error)
	})
	if !ok {
		return nil, errors.New("unsupported installer service backend")
	}
	owned, err := owner.ownsLauncher(ctx, binary)
	if err != nil || !owned {
		return nil, err
	}
	return b, nil
}

func (d systemd) ownsLauncher(ctx context.Context, binary string) (bool, error) {
	data, err := readDescriptor(d.path)
	if err != nil || data == nil {
		return false, err
	}
	if !managedUnit(data) {
		if legacyUnit(data, d.home) {
			return false, fmt.Errorf("legacy systemd service: stop and reconcile with metiq daemon install --reconcile-legacy")
		}
		return false, nil
	}
	if !bytes.Contains(data, []byte("\nExecStart=:"+systemdArg(binary)+" ")) {
		return false, nil
	}
	_, _, err = d.owned(ctx)
	return err == nil, err
}

func (d launchd) ownsLauncher(ctx context.Context, binary string) (bool, error) {
	data, err := readDescriptor(d.path())
	if err != nil || data == nil {
		return false, err
	}
	var escaped bytes.Buffer
	if err := xml.EscapeText(&escaped, []byte(binary)); err != nil {
		return false, err
	}
	if !bytes.Contains(data, []byte("<key>ProgramArguments</key><array>\n<string>"+escaped.String()+"</string>\n")) {
		return false, nil
	}
	_, _, _, err = d.inspect(ctx)
	return err == nil, err
}

// CreateInstallDefaults creates only the empty per-user env template. A
// bootstrap requires onboarding and must never be synthesized by installation.
func CreateInstallDefaults(home string) error {
	dir := StateDir(home)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	if _, err := os.Lstat(filepath.Join(dir, "bootstrap.json")); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	f, err := os.OpenFile(filepath.Join(dir, ".env"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if errors.Is(err, os.ErrExist) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = io.WriteString(f, "# Optional Metiq environment settings. Run metiq onboard to configure the daemon.\n")
	return errors.Join(err, f.Close())
}
