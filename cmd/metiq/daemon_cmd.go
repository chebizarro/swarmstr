package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"metiq/internal/daemonservice"
	"metiq/internal/installlayout"
)

// ─── daemon ───────────────────────────────────────────────────────────────────

// errDaemonNotRunning marks stop failures that restart may safely ignore.
var errDaemonNotRunning = errors.New("daemon not running")

// defaultPIDFile returns ~/.metiq/metiqd.pid.
func defaultPIDFile() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".metiq", "metiqd.pid")
}

// defaultDaemonLog returns ~/.metiq/metiqd.log.
func defaultDaemonLog() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".metiq", "metiqd.log")
}

// resolveDaemonBin returns the path to the metiqd binary.
func resolveDaemonBin(override string) (string, error) {
	if override != "" {
		return override, nil
	}
	self, err := os.Executable()
	if err == nil {
		candidate := filepath.Join(filepath.Dir(self), "metiqd")
		if runtime.GOOS == "windows" {
			candidate += ".exe"
		}
		if _, err := os.Stat(candidate); err == nil {
			return candidate, nil
		}
	}
	return exec.LookPath("metiqd")
}

// readPID reads and parses the PID from a pid file.  Returns 0 and no error if
// the file does not exist.
func readPID(pidFile string) (int, error) {
	raw, err := os.ReadFile(pidFile)
	if os.IsNotExist(err) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		return 0, fmt.Errorf("invalid pid file %s: %w", pidFile, err)
	}
	return pid, nil
}

// pidAlive returns true if the process with pid is running and reachable.
func pidAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	proc, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	// On Unix, FindProcess always succeeds; we need to send signal 0.
	err = proc.Signal(syscall.Signal(0))
	return err == nil
}

// processCommandLine returns the process command line for pid via `ps`.
func processCommandLine(pid int) (string, error) {
	out, err := exec.Command("ps", "-p", strconv.Itoa(pid), "-o", "command=").Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func looksLikeMetiqdCommand(cmdline string) bool {
	cmdline = strings.TrimSpace(cmdline)
	if cmdline == "" {
		return false
	}
	fields := strings.Fields(cmdline)
	if len(fields) == 0 {
		return false
	}
	procPath := strings.ReplaceAll(fields[0], "\\", "/")
	exe := strings.ToLower(filepath.Base(procPath))
	return exe == "metiqd" || exe == "metiqd.exe"
}

// processLooksLikeMetiqd performs strict identity validation for daemon PID
// files to avoid signaling unrelated recycled PIDs.
func processLooksLikeMetiqd(pid int) (bool, string, error) {
	cmdline, err := processCommandLine(pid)
	if err != nil {
		return false, "", err
	}
	if cmdline == "" {
		return false, "", nil
	}
	if looksLikeMetiqdCommand(cmdline) {
		return true, cmdline, nil
	}
	return false, cmdline, nil
}

func daemonStart(out io.Writer, bin, pidFile, logFile, bootstrapPath string, extraArgs []string) error {
	// Check if already running.
	pid, err := readPID(pidFile)
	if err != nil {
		return err
	}
	if pid > 0 && pidAlive(pid) {
		isDaemon, cmdline, idErr := processLooksLikeMetiqd(pid)
		if idErr != nil {
			return fmt.Errorf("daemon pid %d is alive but identity check failed: %w", pid, idErr)
		}
		if isDaemon {
			return fmt.Errorf("daemon already running (pid=%d, pid-file=%s)", pid, pidFile)
		}
		return fmt.Errorf("pid file %s points to non-metiqd process pid=%d (%q); remove stale pid file manually", pidFile, pid, cmdline)
	}

	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	releaseState, err := daemonservice.LockState(daemonservice.StateDir(home))
	if err != nil {
		return fmt.Errorf("cannot start manual daemon: %w", err)
	}
	// This is an early diagnostic only. metiqd itself acquires the lock
	// before opening state, so concurrent launches cannot both proceed.
	releaseState()

	metiqd, err := resolveDaemonBin(bin)
	if err != nil {
		return fmt.Errorf("cannot find metiqd binary: %w\nSet --bin or ensure metiqd is on PATH", err)
	}

	if runtime.GOOS == "windows" {
		// Track the real daemon PID, not the stable dispatch process.
		metiqd, err = installlayout.ResolveLauncher(metiqd)
		if err != nil {
			return err
		}
	}

	// Ensure log dir exists.
	if err := os.MkdirAll(filepath.Dir(logFile), 0o755); err != nil {
		return fmt.Errorf("create log dir: %w", err)
	}
	lf, err := os.OpenFile(logFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return fmt.Errorf("open log file %s: %w", logFile, err)
	}
	defer lf.Close()

	// Build args for metiqd.
	cmdArgs := []string{"--pid-file", pidFile}
	if bootstrapPath != "" {
		cmdArgs = append(cmdArgs, "--bootstrap", bootstrapPath)
	}
	cmdArgs = append(cmdArgs, extraArgs...)

	cmd := exec.Command(metiqd, cmdArgs...)
	cmd.Stdout = lf
	cmd.Stderr = lf
	// Detach from this process group so the child survives our exit.
	detachDaemonProcess(cmd)

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start metiqd: %w", err)
	}

	fmt.Fprintf(out, "daemon started  pid=%d  log=%s\n", cmd.Process.Pid, logFile)
	return nil
}

func daemonStop(out io.Writer, pidFile string) error {
	pid, err := readPID(pidFile)
	if err != nil {
		return err
	}
	if pid == 0 {
		return fmt.Errorf("%w: no pid file found at %s", errDaemonNotRunning, pidFile)
	}
	if !pidAlive(pid) {
		fmt.Fprintf(out, "daemon not running (stale pid=%d); removing pid file\n", pid)
		_ = os.Remove(pidFile)
		return nil
	}
	isDaemon, cmdline, err := processLooksLikeMetiqd(pid)
	if err != nil {
		return fmt.Errorf("cannot validate process identity for pid %d: %w", pid, err)
	}
	if !isDaemon {
		return fmt.Errorf("refusing to signal pid %d from %s: process is not metiqd (%q)", pid, pidFile, cmdline)
	}
	proc, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	if err := proc.Signal(syscall.SIGTERM); err != nil {
		return fmt.Errorf("send SIGTERM to pid %d: %w", pid, err)
	}
	// Wait up to 10 s for the process to exit.
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		time.Sleep(200 * time.Millisecond)
		if !pidAlive(pid) {
			fmt.Fprintf(out, "daemon stopped  pid=%d\n", pid)
			return nil
		}
	}
	// Force kill if still alive.
	_ = proc.Signal(syscall.SIGKILL)
	fmt.Fprintf(out, "daemon killed   pid=%d (did not stop within 10s)\n", pid)
	return nil
}

func daemonStatusRepair(out io.Writer, pidFile, adminAddr, adminToken, bootstrapPath string) (daemonservice.Status, error) {
	pid, err := readPID(pidFile)
	if err != nil {
		return daemonservice.Status{}, err
	}
	if pid > 0 && !pidAlive(pid) {
		if err := os.Remove(pidFile); err != nil && !os.IsNotExist(err) {
			return daemonservice.Status{}, fmt.Errorf("remove stale pid file: %w", err)
		}
		fmt.Fprintf(out, "removed stale pid file %s (pid=%d)\n", pidFile, pid)
	}
	return daemonStatus(out, pidFile, adminAddr, adminToken, bootstrapPath)
}

func daemonStatus(out io.Writer, pidFile, adminAddr, adminToken, bootstrapPath string) (daemonservice.Status, error) {
	pid, err := readPID(pidFile)
	if err != nil {
		return daemonservice.Status{}, err
	}

	if pid == 0 {
		fmt.Fprintf(out, "● metiqd  status=stopped  (no pid file at %s)\n", pidFile)
		return daemonservice.Status{State: "stopped", Readiness: "not-applicable"}, nil
	}
	if !pidAlive(pid) {
		fmt.Fprintf(out, "● metiqd  status=stopped  (stale pid=%d, pid-file=%s)\n", pid, pidFile)
		return daemonservice.Status{State: "stopped", Readiness: "not-applicable"}, nil
	}
	isDaemon, cmdline, idErr := processLooksLikeMetiqd(pid)
	if idErr != nil {
		fmt.Fprintf(out, "● metiqd  status=unknown  pid=%d  (identity check failed: %v)\n", pid, idErr)
		return daemonservice.Status{State: "unknown", Readiness: "unknown", PID: pid}, nil
	}
	if !isDaemon {
		fmt.Fprintf(out, "● metiqd  status=unknown  pid=%d  (pid file points to non-metiqd process: %q)\n", pid, cmdline)
		return daemonservice.Status{State: "unknown", Readiness: "unknown", PID: pid}, nil
	}
	fmt.Fprintf(out, "● metiqd  status=running  pid=%d\n", pid)

	// Optionally query the admin API for richer info.
	st := daemonservice.Status{State: "running", Readiness: "unknown", PID: pid}
	if out != io.Discard && (adminAddr != "" || bootstrapPath != "") {
		cl, err := resolveAdminClient(adminAddr, adminToken, bootstrapPath)
		if err != nil {
			fmt.Fprintf(out, "  (could not reach admin API: %v)\n", err)
			return st, nil
		}
		result, err := cl.get("/status")
		if err != nil {
			fmt.Fprintf(out, "  (admin API unreachable: %v)\n", err)
			return st, nil
		}
		uptime := floatField(result, "uptime_seconds")
		ver := stringField(result, "version")
		pubkey := stringField(result, "pubkey")
		if len(pubkey) > 16 {
			pubkey = pubkey[:16] + "..."
		}
		fmt.Fprintf(out, "  version=%s  uptime=%.0fs  pubkey=%s\n", ver, uptime, pubkey)
	}
	return st, nil
}
