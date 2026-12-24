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
	"reflect"
	"slices"
	"strings"
	"testing"
)

func fixtureSpec(home string) Spec {
	return Spec{Binary: filepath.Join(home, "Program Files", "metiqd"), Bootstrap: filepath.Join(home, "Test Config", "bootstrap.json"), Config: filepath.Join(home, "Test Config", "live & local.json"), Log: filepath.Join(home, "User Logs", "metiqd.log")}
}

func TestServiceInstallIdempotent(t *testing.T) {
	ctx := context.Background()
	t.Run("systemd", func(t *testing.T) {
		home := t.TempDir()
		path := filepath.Join(home, ".config", "systemd", "user", unitName)
		active := "inactive"
		var commands []string
		d := systemd{home, path, func(_ context.Context, name string, args ...string) (string, error) {
			if name != "/usr/bin/systemctl" || args[0] != "--user" {
				t.Fatalf("unexpected systemctl invocation %q %q", name, args)
			}
			commands = append(commands, args[1])
			switch args[1] {
			case "show":
				if _, err := os.Stat(path); os.IsNotExist(err) {
					return "LoadState=not-found\n", errors.New("not found")
				}
				return fmt.Sprintf("LoadState=loaded\nFragmentPath=%s\nActiveState=%s\nMainPID=0\nDropInPaths=\n", path, active), nil
			case "stop":
				active = "inactive"
			case "start":
				active = "active"
			case "daemon-reload":
			default:
				t.Fatalf("unexpected action %q", args[1])
			}
			return "", nil
		}}
		spec := fixtureSpec(home)
		installTwice(t, d, spec, path)
		if slices.Contains(commands, "start") {
			t.Fatalf("registration started daemon: %v", commands)
		}
		release, err := LockState(StateDir(home))
		if err != nil {
			t.Fatal(err)
		}
		if err := d.Start(ctx); !errors.Is(err, ErrStateInUse) {
			t.Fatalf("conflicting start: %v", err)
		}
		release()
		if err := d.Start(ctx); err != nil {
			t.Fatal(err)
		}
		if got, err := d.Status(ctx); err != nil || got.State != Running || got.Readiness != "unknown" {
			t.Fatalf("status=%+v err=%v", got, err)
		}
		if err := d.Restart(ctx); err != nil {
			t.Fatal(err)
		}
		if err := d.Uninstall(ctx); err != nil {
			t.Fatal(err)
		}
		if err := d.Uninstall(ctx); err != nil {
			t.Fatal(err)
		}
		if got, err := d.Status(ctx); err != nil || got.State != NotInstalled {
			t.Fatalf("status=%+v err=%v", got, err)
		}
		var control []string
		for _, command := range commands {
			if command == "start" || command == "stop" {
				control = append(control, command)
			}
		}
		if !reflect.DeepEqual(control, []string{"start", "stop", "start", "stop"}) {
			t.Fatalf("control actions: %v", control)
		}
	})
	t.Run("launchd", func(t *testing.T) {
		home := t.TempDir()
		loaded, running := false, false
		var control []string
		d := launchd{home: home, domain: "gui/123", waitExit: func(_ context.Context, pid int) error {
			if pid != 321 {
				t.Fatalf("waited for pid %d", pid)
			}
			control = append(control, "exit")
			return nil
		}}
		d.run = func(_ context.Context, name string, args ...string) (string, error) {
			if name != "/bin/launchctl" {
				t.Fatalf("unexpected command %q", name)
			}
			switch args[0] {
			case "print":
				if !loaded {
					return "Could not find service \"com.metiq.metiqd\" in domain", errors.New("not found")
				}
				state, pid := "not running", 0
				if running {
					state, pid = "running", 321
				}
				return fmt.Sprintf("%s = {\n\tpath = %s\n\tstate = %s\n\tpid = %d\n}\n", d.target(), d.path(), state, pid), nil
			case "bootstrap":
				if !slices.Equal(args, []string{"bootstrap", d.domain, d.path()}) {
					t.Fatalf("bootstrap args: %v", args)
				}
				loaded = true
			case "kickstart":
				running = true
			case "bootout":
				running, loaded = false, false
			default:
				t.Fatalf("unexpected action %q", args[0])
			}
			control = append(control, args[0])
			return "", nil
		}
		installTwice(t, d, fixtureSpec(home), d.path())
		if len(control) != 0 {
			t.Fatalf("registration called launchd: %v", control)
		}
		if err := d.Start(ctx); err != nil {
			t.Fatal(err)
		}
		if err := d.Restart(ctx); err != nil {
			t.Fatal(err)
		}
		if err := d.Uninstall(ctx); err != nil {
			t.Fatal(err)
		}
		if err := d.Uninstall(ctx); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(control, []string{"bootstrap", "kickstart", "bootout", "exit", "bootstrap", "kickstart", "bootout", "exit"}) {
			t.Fatalf("control actions: %v", control)
		}
	})
}

func installTwice(t *testing.T, d Backend, s Spec, path string) {
	t.Helper()
	ctx := context.Background()
	if err := os.MkdirAll(filepath.Dir(s.Bootstrap), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.Bootstrap, []byte("private bootstrap bytes"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := d.Install(ctx, s); err != nil {
		t.Fatal(err)
	}
	first, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Install(ctx, s); err != nil {
		t.Fatal(err)
	}
	second, err := os.Stat(path)
	if err != nil || !os.SameFile(first, second) {
		t.Fatalf("registration replaced on rerun: %v", err)
	}
	if got, err := d.Status(ctx); err != nil || got.State != Stopped {
		t.Fatalf("status=%+v err=%v", got, err)
	}
	boot, err := os.ReadFile(s.Bootstrap)
	if err != nil || string(boot) != "private bootstrap bytes" {
		t.Fatalf("bootstrap changed: %s, %v", boot, err)
	}
}

func TestServicePathsWithSpaces(t *testing.T) {
	home := filepath.Join(t.TempDir(), "Test Home % spec")
	s := fixtureSpec(home)
	s.Binary = filepath.Join(home, `literal$HOME`, `metiqd`)
	unit := string(systemdUnit(s, home))
	if filepath.Separator == '/' {
		want := `ExecStart=:"` + strings.ReplaceAll(s.Binary, "%", "%%") + `" "--service-home" "` + strings.ReplaceAll(home, "%", "%%") + `" "--service-log" "` + strings.ReplaceAll(s.Log, "%", "%%") + `" "--supervised" "--bootstrap" "` + strings.ReplaceAll(s.Bootstrap, "%", "%%") + `" "--config" "` + strings.ReplaceAll(s.Config, "%", "%%") + `"`
		if !strings.Contains(unit, want) {
			t.Fatalf("missing literal ExecStart\nwant %s\ngot %s", want, unit)
		}
	}
	plist, err := launchdPlist(s, home)
	if err != nil {
		t.Fatal(err)
	}
	dec := xml.NewDecoder(bytes.NewReader(plist))
	var args []string
	inArray := false
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		switch v := tok.(type) {
		case xml.StartElement:
			if v.Name.Local == "array" {
				inArray = true
			}
			if inArray && v.Name.Local == "string" {
				var arg string
				if err := dec.DecodeElement(&arg, &v); err != nil {
					t.Fatal(err)
				}
				args = append(args, arg)
			}
		case xml.EndElement:
			if v.Name.Local == "array" {
				inArray = false
			}
		}
	}
	want := []string{s.Binary, "--service-home", home, "--service-log", s.Log, "--supervised", "--bootstrap", s.Bootstrap, "--config", s.Config}
	if !slices.Equal(args, want) {
		t.Fatalf("plist args=%q, want %q", args, want)
	}
}

func TestLegacyServiceRequiresConsent(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	path := filepath.Join(home, unitName)
	legacy, err := os.ReadFile("../../scripts/systemd/metiqd.service")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, legacy, 0600); err != nil {
		t.Fatal(err)
	}
	active, dropIns := "inactive", ""
	var mutations []string
	d := systemd{home, path, func(_ context.Context, _ string, args ...string) (string, error) {
		if args[1] == "show" {
			return fmt.Sprintf("LoadState=loaded\nFragmentPath=%s\nActiveState=%s\nDropInPaths=%s\n", path, active, dropIns), nil
		}
		mutations = append(mutations, args[1])
		return "", nil
	}}
	spec := fixtureSpec(home)
	if err := d.Install(ctx, spec); err == nil || !strings.Contains(err.Error(), "--reconcile-legacy") {
		t.Fatalf("missing consent error: %v", err)
	}
	if err := d.Uninstall(ctx); err == nil {
		t.Fatal("uninstall adopted legacy unit")
	}
	spec.ReconcileLegacy = true
	dropIns = filepath.Join(home, "override.conf")
	if err := d.Install(ctx, spec); err == nil {
		t.Fatal("reconciled a unit with an override")
	}
	dropIns = ""
	active = "active"
	if err := d.Install(ctx, spec); err == nil {
		t.Fatal("reconciled an active legacy unit")
	}
	active = "inactive"
	if err := os.WriteFile(path, append(slices.Clone(legacy), []byte("ExecStartPre=/some/other/program\n")...), 0600); err != nil {
		t.Fatal(err)
	}
	if err := d.Install(ctx, spec); err == nil {
		t.Fatal("adopted an arbitrary unit")
	}
	if len(mutations) != 0 {
		t.Fatalf("mutations without consent and ownership: %v", mutations)
	}
	if err := os.WriteFile(path, legacy, 0600); err != nil {
		t.Fatal(err)
	}
	if err := d.Install(ctx, spec); err != nil {
		t.Fatal(err)
	}
	backup, err := os.ReadFile(path + ".legacy-backup")
	if err != nil || !bytes.Equal(backup, legacy) {
		t.Fatalf("wrong backup: %v", err)
	}
	if !slices.Equal(mutations, []string{"disable", "daemon-reload"}) {
		t.Fatalf("legacy actions: %v", mutations)
	}
}

func TestStateLockLifetime(t *testing.T) {
	dir := t.TempDir()
	release, err := LockState(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := LockState(dir); !errors.Is(err, ErrStateInUse) {
		t.Errorf("second writer: %v", err)
	}
	release()
	next, err := LockState(dir)
	if err != nil {
		t.Fatal(err)
	}
	next()
}

func TestServiceAutostart(t *testing.T) {
	ctx := context.Background()
	t.Run("systemd", func(t *testing.T) {
		home := t.TempDir()
		path := filepath.Join(home, ".config", "systemd", "user", unitName)
		var commands []string
		enabled := false
		d := systemd{home, path, func(_ context.Context, name string, args ...string) (string, error) {
			commands = append(commands, args[1])
			switch args[1] {
			case "show":
				if _, err := os.Stat(path); os.IsNotExist(err) {
					return "LoadState=not-found\n", errors.New("not found")
				}
				return fmt.Sprintf("LoadState=loaded\nFragmentPath=%s\nActiveState=inactive\nMainPID=0\nDropInPaths=\n", path), nil
			case "enable":
				data, _ := os.ReadFile(path)
				if !autostartUnit(data) {
					t.Fatal("enable called on a unit without [Install]")
				}
				enabled = true
			case "disable":
				data, _ := os.ReadFile(path)
				if !autostartUnit(data) {
					t.Fatal("disable must run while the unit still has [Install]")
				}
				enabled = false
			case "daemon-reload", "stop":
			default:
				t.Fatalf("unexpected action %q", args[1])
			}
			return "", nil
		}}
		spec := fixtureSpec(home)
		spec.Autostart = true
		if err := d.Install(ctx, spec); err != nil {
			t.Fatal(err)
		}
		data, _ := os.ReadFile(path)
		if !strings.Contains(string(data), "[Install]\nWantedBy=default.target\n") || !enabled {
			t.Fatalf("autostart not registered: enabled=%v\n%s", enabled, data)
		}
		if slices.Contains(commands, "start") {
			t.Fatalf("autostart registration started the daemon: %v", commands)
		}
		spec.Autostart = false
		if err := d.Install(ctx, spec); err != nil {
			t.Fatal(err)
		}
		if data, _ := os.ReadFile(path); enabled || autostartUnit(data) {
			t.Fatalf("autostart not removed on reinstall: enabled=%v", enabled)
		}
		spec.Autostart = true
		if err := d.Install(ctx, spec); err != nil {
			t.Fatal(err)
		}
		if err := d.Uninstall(ctx); err != nil {
			t.Fatal(err)
		}
		if enabled {
			t.Fatal("uninstall left the default.target.wants link")
		}
	})
	t.Run("launchd", func(t *testing.T) {
		spec := fixtureSpec(t.TempDir())
		for _, autostart := range []bool{false, true} {
			spec.Autostart = autostart
			plist, err := launchdPlist(spec, "/Users/test")
			if err != nil {
				t.Fatal(err)
			}
			want := fmt.Sprintf("<key>RunAtLoad</key><%t/>", autostart)
			if !strings.Contains(string(plist), want) {
				t.Fatalf("autostart=%v plist missing %s:\n%s", autostart, want, plist)
			}
		}
	})
}
