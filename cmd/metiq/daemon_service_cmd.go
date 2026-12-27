package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"metiq/internal/daemonservice"
)

type daemonResult struct {
	SchemaVersion int                   `json:"schema_version"`
	Operation     string                `json:"operation"`
	Mode          string                `json:"mode"`
	OK            bool                  `json:"ok"`
	Status        *daemonservice.Status `json:"status,omitempty"`
	Error         string                `json:"error,omitempty"`
	ErrorCode     string                `json:"error_code,omitempty"`
}

func runDaemon(args []string) error {
	return runDaemonCommand(args, os.Stdout, os.Stderr, daemonservice.New, daemonservice.NewUserTask)
}

func runDaemonCommand(args []string, out, diagnostics io.Writer, newBackend, newUserTask func(string) (daemonservice.Backend, error)) (err error) {
	fs := flag.NewFlagSet("daemon", flag.ContinueOnError)
	fs.SetOutput(diagnostics)
	var pidFile, adminAddr, adminToken string
	var spec daemonservice.Spec
	var useService, useTask, asJSON bool
	fs.BoolVar(&useTask, "user-task", false, "use the Windows per-user scheduled task")
	fs.BoolVar(&useService, "service", false, "use the OS service instead of the manual daemon")
	fs.BoolVar(&asJSON, "json", jsonFlagDefault(), "emit one structured JSON result")
	fs.BoolVar(&spec.ReconcileLegacy, "reconcile-legacy", false, "back up and replace a recognized stopped legacy systemd unit")
	fs.BoolVar(&spec.Autostart, "autostart", false, "start the daemon service at login (install only)")
	fs.StringVar(&spec.Identity, "service-identity", "", `Windows virtual account (NT SERVICE\Metiqd)`)
	fs.StringVar(&spec.StateHome, "state-home", "", "explicit Windows service home (state lives in its .metiq subdirectory)")
	fs.StringVar(&pidFile, "pid-file", "", "manual daemon PID file (default: ~/.metiq/metiqd.pid)")
	fs.StringVar(&spec.Log, "log-file", "", "daemon log path (default: ~/.metiq/metiqd.log)")
	fs.StringVar(&spec.Binary, "bin", "", "path to metiqd binary (default: sibling or PATH)")
	fs.StringVar(&spec.Bootstrap, "bootstrap", "", "path to bootstrap config JSON")
	fs.StringVar(&spec.Config, "config", "", "path to live config file")
	fs.StringVar(&adminAddr, "admin-addr", "", "manual status admin API address")
	fs.StringVar(&adminToken, "admin-token", "", "manual status admin API token")
	result := daemonResult{SchemaVersion: 1, Mode: "manual"}
	defer func() {
		if !asJSON {
			return
		}
		result.OK = err == nil
		if err != nil {
			result.Error = err.Error()
			if errors.Is(err, daemonservice.ErrUserTaskNeedsLimitedToken) {
				result.ErrorCode = "user-task-needs-limited-token"
			}
		}
		if encodeErr := json.NewEncoder(out).Encode(result); err == nil {
			err = encodeErr
		}
	}()
	if err := fs.Parse(args); err != nil {
		return err
	}
	sub := fs.Args()
	if len(sub) == 0 {
		return fmt.Errorf("subcommand required: start|stop|restart|status|status-repair|install|uninstall")
	}
	op := sub[0]
	switch op {
	case "register-service":
		op = "install"
	case "unregister-service":
		op = "uninstall"
	case "repair-status":
		op = "status-repair"
	}
	result.Operation = op
	if useService {
		result.Mode = "service"
	}
	// Parse known CLI flags following the verb too. Manual start/restart still
	// forward metiqd options; -- explicitly ends CLI option parsing.
	rest := sub[1:]
	if (op == "start" || op == "restart") && !useService && !useTask {
		n := 0
		for n < len(rest) && rest[n] != "--" {
			key, _, hasValue := strings.Cut(strings.TrimLeft(rest[n], "-"), "=")
			f := fs.Lookup(key)
			if !strings.HasPrefix(rest[n], "-") || f == nil {
				break
			}
			n++
			b, isBool := f.Value.(interface{ IsBoolFlag() bool })
			if !hasValue && !(isBool && b.IsBoolFlag()) && n < len(rest) {
				n++
			}
		}
		if err := fs.Parse(rest[:n]); err != nil {
			return err
		}
		rest = rest[n:]
		if len(rest) > 0 && rest[0] == "--" {
			rest = rest[1:]
		}
	} else {
		if err := fs.Parse(rest); err != nil {
			return err
		}
		rest = fs.Args()
	}
	if useTask {
		result.Mode = "user-task"
		if useService {
			return errors.New("--service and --user-task are mutually exclusive")
		}
		if spec.Identity != "" || spec.StateHome != "" || spec.ReconcileLegacy {
			return errors.New("SCM and systemd registration options do not apply to --user-task")
		}
		newBackend = newUserTask
	} else if useService || op == "install" || op == "uninstall" {
		useService = true
		result.Mode = "service"
	}
	if useService || useTask {
		if len(rest) != 0 || pidFile != "" || adminAddr != "" || adminToken != "" {
			return fmt.Errorf("service commands do not accept manual PID/admin options or forwarded daemon arguments")
		}
		if op != "install" && spec != (daemonservice.Spec{}) {
			return fmt.Errorf("service registration options are only accepted by daemon install")
		}
		if spec.ReconcileLegacy && runtime.GOOS != "linux" {
			return fmt.Errorf("--reconcile-legacy applies only to systemd user units")
		}
		if runtime.GOOS != "windows" && (spec.StateHome != "" || spec.Identity != "") {
			return fmt.Errorf("--state-home and --service-identity apply only to Windows SCM")
		}
		home, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		backend, err := newBackend(home)
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		switch op {
		case "install":
			if err := prepareRegistrationSpec(&spec, home, useTask); err != nil {
				return err
			}
			err = backend.Install(ctx, spec)
		case "uninstall":
			err = backend.Uninstall(ctx)
		case "start":
			err = backend.Start(ctx)
		case "stop":
			err = backend.Stop(ctx)
		case "restart":
			err = backend.Restart(ctx)
		case "status":
		default:
			return fmt.Errorf("unknown service operation %q", op)
		}
		if err != nil {
			return err
		}
		st, err := backend.Status(ctx)
		if err != nil {
			return err
		}
		result.Status = &st
		if !asJSON {
			fmt.Fprintf(out, "metiqd service %s: %s (readiness: %s)\n", op, st.State, st.Readiness)
		}
		return nil
	}
	if spec.ReconcileLegacy || spec.Identity != "" || spec.StateHome != "" {
		return fmt.Errorf("service registration options require daemon install")
	}
	human := out
	if asJSON {
		human = io.Discard
	}
	if pidFile == "" {
		pidFile = defaultPIDFile()
	}
	if spec.Log == "" {
		spec.Log = defaultDaemonLog()
	}
	switch op {
	case "start", "restart":
		if op == "restart" {
			if err := daemonStop(human, pidFile); err != nil && !errors.Is(err, errDaemonNotRunning) {
				return err
			}
		}
		if spec.Config != "" {
			rest = append([]string{"--config", spec.Config}, rest...)
		}
		if err := daemonStart(human, spec.Binary, pidFile, spec.Log, spec.Bootstrap, rest); err != nil {
			return err
		}
		result.Status = &daemonservice.Status{State: daemonservice.Starting, Readiness: "unknown"}
	case "stop":
		if err := daemonStop(human, pidFile); err != nil {
			return err
		}
		result.Status = &daemonservice.Status{State: daemonservice.Stopped, Readiness: "not-applicable"}
	case "status", "status-repair":
		var st daemonservice.Status
		if op == "status" {
			st, err = daemonStatus(human, pidFile, adminAddr, adminToken, spec.Bootstrap)
		} else {
			st, err = daemonStatusRepair(human, pidFile, adminAddr, adminToken, spec.Bootstrap)
		}
		if err == nil {
			result.Status = &st
		}
		return err
	default:
		return fmt.Errorf("unknown daemon subcommand %q", op)
	}
	return nil
}

func prepareRegistrationSpec(s *daemonservice.Spec, home string, userTask bool) error {
	if runtime.GOOS == "windows" && !userTask {
		if !filepath.IsAbs(s.StateHome) || !filepath.IsAbs(s.Bootstrap) {
			return fmt.Errorf("Windows service registration requires an absolute --state-home and --bootstrap")
		}
		home = filepath.Clean(s.StateHome)
	}
	state := daemonservice.StateDir(home)
	if s.Bootstrap == "" {
		s.Bootstrap = filepath.Join(state, "bootstrap.json")
	}
	if s.Config == "" {
		s.Config = filepath.Join(state, "config.json")
	}
	if s.Log == "" {
		s.Log = filepath.Join(state, "metiqd.log")
	}
	bin, err := resolveDaemonBin(s.Binary)
	if err != nil {
		return fmt.Errorf("cannot find metiqd binary: %w", err)
	}
	s.Binary = bin
	for _, p := range []*string{&s.Binary, &s.Bootstrap, &s.Config, &s.Log} {
		*p, err = filepath.Abs(*p)
		if err != nil {
			return err
		}
	}
	if st, err := os.Stat(s.Binary); err != nil || !st.Mode().IsRegular() {
		return fmt.Errorf("metiqd binary is not a regular file at %s", s.Binary)
	}
	return nil
}
