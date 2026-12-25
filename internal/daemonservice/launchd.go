package daemonservice

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
)

const agentLabel = "com.metiq.metiqd"

type launchd struct {
	home, domain string
	run          Runner
	waitExit     func(context.Context, int) error
}

func (d launchd) path() string {
	return filepath.Join(d.home, "Library", "LaunchAgents", agentLabel+".plist")
}
func (d launchd) target() string { return d.domain + "/" + agentLabel }
func (d launchd) ctl(ctx context.Context, args ...string) (string, error) {
	return d.run(ctx, "/bin/launchctl", args...)
}
func (d launchd) command(ctx context.Context, args ...string) error {
	_, err := d.ctl(ctx, args...)
	if err != nil {
		return fmt.Errorf("launchctl %s: %w", args[0], err)
	}
	return nil
}

func launchdPlist(s Spec, home string) ([]byte, error) {
	var b bytes.Buffer
	fmt.Fprintf(&b, `%s<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<!-- %s -->
<plist version="1.0"><dict>
<key>Label</key><string>%s</string>
<key>RunAtLoad</key><%t/>
<key>ExitTimeOut</key><integer>45</integer>
<key>ProgramArguments</key><array>
`, xml.Header, marker, agentLabel, s.Autostart)
	for _, arg := range append([]string{s.Binary, "--service-home", home, "--service-log", s.Log}, s.args()...) {
		// encoding/xml replaces invalid XML characters; reject rather than silently
		// writing a different path.
		for _, r := range arg {
			if r < 0x20 && r != '\t' || r == 0xfffe || r == 0xffff {
				return nil, fmt.Errorf("path contains an invalid plist character")
			}
		}
		b.WriteString("<string>")
		if err := xml.EscapeText(&b, []byte(arg)); err != nil {
			return nil, err
		}
		b.WriteString("</string>\n")
	}
	b.WriteString("</array>\n</dict></plist>\n")
	return b.Bytes(), nil
}

func (d launchd) inspect(ctx context.Context) ([]byte, Status, bool, error) {
	data, err := readDescriptor(d.path())
	if err != nil {
		return nil, Status{}, false, err
	}
	if data != nil && !bytes.Contains(data, []byte("<!-- "+marker+" -->\n")) {
		return nil, Status{}, false, fmt.Errorf("unowned LaunchAgent descriptor at %s", d.path())
	}
	out, err := d.ctl(ctx, "print", d.target())
	if err != nil {
		if strings.Contains(out, "Could not find service ") {
			if data == nil {
				return nil, status(NotInstalled, 0), false, nil
			}
			return data, status(Stopped, 0), false, nil
		}
		return nil, Status{}, false, fmt.Errorf("query launchd GUI domain %s: %w", d.domain, err)
	}
	// Only read direct job fields; nested environment and endpoint data are
	// not job status and must never be emitted in CLI diagnostics.
	var top []string
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "\t") && !strings.HasPrefix(line, "\t\t") {
			top = append(top, line)
		}
	}
	f := fields(strings.Join(top, "\n"), " = ")
	if data == nil || f["path"] != d.path() {
		return nil, Status{}, false, fmt.Errorf("conflicting LaunchAgent %s", d.target())
	}
	pid, _ := strconv.Atoi(f["pid"])
	state := Stopped
	switch f["state"] {
	case "running":
		state = Running
	case "spawn scheduled", "spawning", "starting", "xpcproxy":
		// launchd can report the launcher before it execs the daemon.
		state = Starting
	case "exiting":
		state = "stopping"
	case "not running", "waiting":
		if exit := f["last exit code"]; exit != "" && exit != "0" && exit != "(never exited)" {
			state = Failed
		}
	default:
		return nil, Status{}, false, fmt.Errorf("unrecognized launchd state for %s", d.target())
	}
	return data, status(state, pid), true, nil
}

func (d launchd) Install(ctx context.Context, s Spec) error {
	if err := s.validate(); err != nil {
		return err
	}
	data, _, loaded, err := d.inspect(ctx)
	if err != nil {
		return err
	}
	desired, err := launchdPlist(s, d.home)
	if err != nil {
		return err
	}
	if loaded && !bytes.Equal(data, desired) {
		return fmt.Errorf("stop metiqd before changing its LaunchAgent registration")
	}
	return publishDescriptor(d.path(), desired, data)
}

func (d launchd) Status(ctx context.Context) (Status, error) {
	_, st, _, err := d.inspect(ctx)
	return st, err
}

func (d launchd) Start(ctx context.Context) error {
	data, st, loaded, err := d.inspect(ctx)
	if err != nil {
		return err
	}
	if data == nil {
		return fmt.Errorf("metiqd service is not installed")
	}
	if st.State == Running || st.State == Starting {
		return nil
	}
	if err := checkState(d.home); err != nil {
		return err
	}
	if !loaded {
		if err := d.command(ctx, "bootstrap", d.domain, d.path()); err != nil {
			return err
		}
	}
	return d.command(ctx, "kickstart", d.target())
}

func (d launchd) Stop(ctx context.Context) error {
	_, st, loaded, err := d.inspect(ctx)
	if err != nil || !loaded {
		return err
	}
	if err := d.command(ctx, "bootout", d.target()); err != nil {
		return err
	}
	if st.PID > 0 {
		return d.waitExit(ctx, st.PID)
	}
	return nil
}

func (d launchd) Restart(ctx context.Context) error {
	if err := d.Stop(ctx); err != nil {
		return err
	}
	return d.Start(ctx)
}

func (d launchd) Uninstall(ctx context.Context) error {
	data, _, _, err := d.inspect(ctx)
	if err != nil || data == nil {
		return err
	}
	if err := d.Stop(ctx); err != nil {
		return err
	}
	return removeDescriptor(d.path(), data)
}
