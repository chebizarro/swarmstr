package daemonservice

// The renderer and controller are portable so tests can exercise Linux
// semantics with a fake systemctl on any host.
import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
)

const unitName = "metiqd.service"

type systemd struct {
	home, path string
	run        Runner
}

func (d systemd) ctl(ctx context.Context, args ...string) (string, error) {
	return d.run(ctx, "/usr/bin/systemctl", append([]string{"--user"}, args...)...)
}

func (d systemd) command(ctx context.Context, args ...string) error {
	_, err := d.ctl(ctx, args...)
	if err != nil {
		return fmt.Errorf("systemctl --user %s: %w", args[0], err)
	}
	return nil
}

// systemd ExecStart uses its own quoting, specifiers and environment
// expansion. The ':' prefix disables dollar expansion (not %-specifiers).
func systemdArg(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, "%", "%%", "\t", `\t`).Replace(s) + `"`
}

func systemdUnit(s Spec, home string) []byte {
	args := append([]string{s.Binary, "--service-home", home, "--service-log", s.Log}, s.args()...)
	for i := range args {
		args[i] = systemdArg(args[i])
	}
	unit := fmt.Sprintf(`# %s
[Unit]
Description=metiq daemon — Nostr-native AI agent
After=network-online.target
Wants=network-online.target

[Service]
Type=exec
EnvironmentFile=-%%h/.metiq/.env
ExecStart=:%s
Restart=on-failure
RestartPreventExitStatus=%d
RestartSec=5
TimeoutStopSec=45
`, marker, strings.Join(args, " "), ExitConfig)
	if s.Autostart {
		unit += "\n[Install]\nWantedBy=default.target\n"
	}
	return []byte(unit)
}

// autostartUnit reports whether a managed unit carries login activation, so
// install and uninstall know whether a default.target.wants link exists.
func autostartUnit(data []byte) bool { return bytes.Contains(data, []byte("\n[Install]\n")) }

// Compare known legacy templates by their effective lines (ignore comments
// and blank lines, not directives). A matching name or ExecStart alone is not
// evidence of ownership. Customized and unknown migration sources are left alone.
func legacyUnit(data []byte, home string) bool {
	var lines []string
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line != "" && !strings.HasPrefix(line, "#") {
			lines = append(lines, line)
		}
	}
	actual := strings.Join(lines, "\n")
	if actual == `[Unit]
Description=metiq daemon — Nostr-native AI agent
Documentation=https://github.com/metiq/metiq
After=network-online.target
Wants=network-online.target
[Service]
Type=simple
EnvironmentFile=-%h/.metiq/.env
ExecStart=%h/.local/bin/metiqd
Restart=on-failure
RestartSec=5
TimeoutStopSec=30
PrivateTmp=yes
ProtectSystem=strict
ReadWritePaths=%h/.metiq %h/.local/share/metiq /tmp
[Install]
WantedBy=default.target` {
		return true
	}
	const inline = `[Unit]
Description=metiq daemon
After=network-online.target
Wants=network-online.target
[Service]
Type=simple
EnvironmentFile=%%h/.metiq/.env
ExecStart=%s
Restart=on-failure
RestartSec=5
[Install]
WantedBy=default.target`
	// install.sh uses /usr/local when writable, otherwise ~/.local.
	return actual == fmt.Sprintf(inline, "/usr/local/bin/metiqd") ||
		actual == fmt.Sprintf(inline, filepath.Join(home, ".local", "bin", "metiqd"))
}

// inspect checks both disk ownership and systemd's effective source. A
// packaged unit, mask, symlink or drop-in is not ours to control.
func (d systemd) inspect(ctx context.Context) ([]byte, Status, error) {
	data, err := readDescriptor(d.path)
	if err != nil {
		return nil, Status{}, err
	}
	out, err := d.ctl(ctx, "show", "--property=LoadState,FragmentPath,DropInPaths,ActiveState,MainPID", unitName)
	f := fields(out, "=")
	if f["LoadState"] == "not-found" && f["FragmentPath"] == "" && f["DropInPaths"] == "" {
		if data == nil {
			return nil, status(NotInstalled, 0), nil
		}
		return data, status(Stopped, 0), nil
	}
	if err != nil {
		return nil, Status{}, fmt.Errorf("query systemd user manager: %w", err)
	}
	if f["LoadState"] != "loaded" || f["FragmentPath"] != d.path || f["DropInPaths"] != "" || data == nil {
		return nil, Status{}, fmt.Errorf("conflicting systemd user unit %s (source, mask, or overrides)", unitName)
	}
	pid, _ := strconv.Atoi(f["MainPID"])
	switch f["ActiveState"] {
	case "inactive":
		return data, status(Stopped, 0), nil
	case "active", "reloading":
		return data, status(Running, pid), nil
	case "activating":
		return data, status(Starting, pid), nil
	case "failed":
		return data, status(Failed, pid), nil
	case "deactivating":
		return data, status("stopping", pid), nil
	default:
		return nil, Status{}, fmt.Errorf("unrecognized systemd state for %s", unitName)
	}
}

func managedUnit(data []byte) bool { return bytes.HasPrefix(data, []byte("# "+marker+"\n")) }

func (d systemd) owned(ctx context.Context) ([]byte, Status, error) {
	data, st, err := d.inspect(ctx)
	if err == nil && data != nil && !managedUnit(data) {
		if legacyUnit(data, d.home) {
			return nil, Status{}, fmt.Errorf("legacy metiqd user unit at %s; use daemon install --reconcile-legacy after stopping it", d.path)
		}
		return nil, Status{}, fmt.Errorf("unowned systemd descriptor at %s", d.path)
	}
	return data, st, err
}

func (d systemd) Install(ctx context.Context, s Spec) error {
	if err := s.validate(); err != nil {
		return err
	}
	data, st, err := d.inspect(ctx)
	if err != nil {
		return err
	}
	desired := systemdUnit(s, d.home)
	if data != nil && !managedUnit(data) {
		if !legacyUnit(data, d.home) {
			return fmt.Errorf("unowned systemd descriptor at %s", d.path)
		}
		if !s.ReconcileLegacy {
			return fmt.Errorf("legacy metiqd user unit at %s; explicit --reconcile-legacy required", d.path)
		}
		if st.State != Stopped && st.State != Failed {
			return fmt.Errorf("stop the legacy metiqd service before reconciliation")
		}
		backup := d.path + ".legacy-backup"
		prior, err := readDescriptor(backup)
		if err != nil {
			return err
		}
		if prior != nil && !bytes.Equal(prior, data) {
			return fmt.Errorf("legacy backup already exists at %s", backup)
		}
		if err := publishDescriptor(backup, data, prior); err != nil {
			return err
		}
		if err := d.command(ctx, "disable", unitName); err != nil {
			return err
		}
	} else if data != nil && !bytes.Equal(data, desired) && st.State != Stopped && st.State != Failed {
		return fmt.Errorf("stop metiqd before changing its service registration")
	}
	// Drop a previous login activation before the unit loses its [Install]
	// section; systemd cannot disable a unit it no longer knows how to enable.
	if !s.Autostart && managedUnit(data) && autostartUnit(data) {
		if err := d.command(ctx, "disable", unitName); err != nil {
			return err
		}
	}
	if err := publishDescriptor(d.path, desired, data); err != nil {
		return err
	}
	// Reload even on rerun, so an interrupted registration can be repaired.
	if err := d.command(ctx, "daemon-reload"); err != nil {
		return err
	}
	if s.Autostart {
		// enable only links the unit into default.target.wants; it does not
		// start the daemon now.
		return d.command(ctx, "enable", unitName)
	}
	return nil
}

func (d systemd) Status(ctx context.Context) (Status, error) {
	_, st, err := d.owned(ctx)
	return st, err
}

func (d systemd) Start(ctx context.Context) error {
	st, err := d.Status(ctx)
	if err != nil {
		return err
	}
	switch st.State {
	case NotInstalled:
		return fmt.Errorf("metiqd service is not installed")
	case Running, Starting:
		return nil
	}
	if err := checkState(d.home); err != nil {
		return err
	}
	return d.command(ctx, "start", unitName)
}

func (d systemd) Stop(ctx context.Context) error {
	st, err := d.Status(ctx)
	if err != nil || st.State == NotInstalled || st.State == Stopped {
		return err
	}
	return d.command(ctx, "stop", unitName)
}

func (d systemd) Restart(ctx context.Context) error {
	if err := d.Stop(ctx); err != nil {
		return err
	}
	return d.Start(ctx)
}

func (d systemd) Uninstall(ctx context.Context) error {
	data, _, err := d.owned(ctx)
	if err != nil {
		return err
	}
	if data != nil {
		if err := d.Stop(ctx); err != nil {
			return err
		}
		if autostartUnit(data) {
			if err := d.command(ctx, "disable", unitName); err != nil {
				return err
			}
		}
		if err := removeDescriptor(d.path, data); err != nil {
			return err
		}
	}
	// Also retry reload when the descriptor was already removed.
	return d.command(ctx, "daemon-reload")
}
