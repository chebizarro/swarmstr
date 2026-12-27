package daemonservice

import (
	"context"
	_ "embed"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
)

//go:embed task_scheduler.ps1
var schedulerScript string

const taskMarker = "Metiq desktop user task v1"

var errForeignTask = errors.New("refusing foreign Metiq user task registration")

type userTask struct {
	name, sid, home string
	scheduler       func(context.Context, taskRequest) (taskRecord, error)
	checkLaunch     func() error
	awaitWorker     func(context.Context, string, func() error) error
}

type taskRequest struct {
	Op, Name, Marker, XML, Binary, Arguments, Directory string
	Autostart, Enabled                                  bool
}

type taskRecord struct {
	XML, Binary, Arguments, Directory string
	Shape, Autostart                  bool
	State                             int
	LastResult                        int64
}

func NewUserTask(home string) (Backend, error) {
	token := windows.GetCurrentProcessToken()
	user, err := token.GetTokenUser()
	if err != nil {
		return nil, err
	}
	profile, err := token.GetUserProfileDirectory()
	if err != nil {
		return nil, err
	}
	if !taskPath(home) || !strings.EqualFold(profile, home) {
		return nil, ErrUserTaskHome
	}
	sid := user.User.Sid.String()
	return &userTask{name: "Metiqd-" + sid, sid: sid, home: home, scheduler: runTaskScheduler, checkLaunch: checkUserTaskLaunchToken}, nil
}

const tokenElevationTypeDefault = 1 // TOKEN_ELEVATION_TYPE::TokenElevationTypeDefault (no linked token)

func userTaskLaunchTokenAllowed(elevated bool, elevationType uint32) bool {
	return !elevated || elevationType != tokenElevationTypeDefault
}

func checkUserTaskLaunchToken() error {
	// Use the interactive shell's effective logon token, not a registry
	// setting awaiting reboot or the token of an SSH/RunAs CLI. If this
	// session has no matching shell, let Scheduler and the worker enforce it.
	user32 := windows.NewLazySystemDLL("user32.dll")
	shell, _, _ := user32.NewProc("GetShellWindow").Call()
	if shell == 0 {
		return nil
	}
	var pid uint32
	_, _, _ = user32.NewProc("GetWindowThreadProcessId").Call(shell, uintptr(unsafe.Pointer(&pid)))
	process, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return nil
	}
	defer windows.CloseHandle(process)
	var token windows.Token
	if windows.OpenProcessToken(process, windows.TOKEN_QUERY, &token) != nil {
		return nil
	}
	defer token.Close()
	shellUser, err := token.GetTokenUser()
	currentUser, currentErr := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil || currentErr != nil || !shellUser.User.Sid.Equals(currentUser.User.Sid) {
		return nil
	}
	var elevationType, size uint32
	if windows.GetTokenInformation(token, windows.TokenElevationType, (*byte)(unsafe.Pointer(&elevationType)), uint32(unsafe.Sizeof(elevationType)), &size) == nil &&
		!userTaskLaunchTokenAllowed(token.IsElevated(), elevationType) {
		return ErrUserTaskNeedsLimitedToken
	}
	return nil
}

func runTaskScheduler(ctx context.Context, req taskRequest) (taskRecord, error) {
	var result taskRecord
	dir, err := windows.GetSystemDirectory()
	if err != nil {
		return result, err
	}
	input, err := json.Marshal(req)
	if err != nil {
		return result, err
	}
	ps := make([]byte, 0, len(schedulerScript)*2)
	for _, u := range utf16.Encode([]rune(schedulerScript)) {
		ps = binary.LittleEndian.AppendUint16(ps, u)
	}
	cmd := exec.CommandContext(ctx, filepath.Join(dir, "WindowsPowerShell", "v1.0", "powershell.exe"), "-NoProfile", "-NonInteractive", "-EncodedCommand", base64.StdEncoding.EncodeToString(ps))
	cmd.SysProcAttr = &windows.SysProcAttr{HideWindow: true}
	cmd.Stdin = strings.NewReader(base64.StdEncoding.EncodeToString(input))
	out, err := cmd.Output()
	if ctx.Err() != nil {
		return result, ctx.Err()
	}
	if err != nil {
		return result, errors.New("Windows Task Scheduler " + req.Op + " failed")
	}
	if json.Unmarshal(out, &result) != nil {
		return result, errors.New("invalid Windows Task Scheduler result")
	}
	return result, nil
}

func taskPath(p string) bool {
	// Task Scheduler expands environment references in Exec properties. Require
	// literal, canonical paths on a local drive (not UNC/device paths or ADS).
	return validPath(p) && len(p) >= 3 && filepath.VolumeName(p) == p[:2] && p[1] == ':' &&
		p[2] == '\\' && !strings.ContainsAny(p[2:], `:%"<>|?*`) && filepath.Clean(p) == p
}

func (b *userTask) arguments(spec Spec) string {
	args := []string{"--user-task-worker"}
	args = append(args, spec.args()...)
	args = append(args, "--service-home", b.home, "--service-log", spec.Log)
	return windows.ComposeCommandLine(args)
}

func (b *userTask) request(ctx context.Context, req taskRequest) (taskRecord, error) {
	req.Name, req.Marker = b.name, taskMarker
	return b.scheduler(ctx, req)
}

func (b *userTask) inspect(ctx context.Context) (taskRecord, error) {
	t, err := b.request(ctx, taskRequest{Op: "inspect"})
	if err != nil || t.XML == "" {
		return t, err
	}
	args, err := windows.DecomposeCommandLine(t.Arguments)
	if err != nil || !t.Shape || !taskPath(t.Binary) || !strings.EqualFold(filepath.Base(t.Binary), "metiqd.exe") ||
		!strings.EqualFold(t.Directory, filepath.Dir(t.Binary)) || len(args) != 10 ||
		!taskPath(args[3]) || !taskPath(args[5]) || !taskPath(args[9]) ||
		t.Arguments != b.arguments(Spec{Bootstrap: args[3], Config: args[5], Log: args[9]}) {
		return t, errForeignTask
	}
	return t, nil
}

func (b *userTask) Install(ctx context.Context, spec Spec) error {
	if spec.StateHome != "" || spec.Identity != "" || spec.ReconcileLegacy || !taskPath(spec.Binary) ||
		!strings.EqualFold(filepath.Base(spec.Binary), "metiqd.exe") || !taskPath(spec.Bootstrap) || !taskPath(spec.Config) || !taskPath(spec.Log) {
		return errors.New("user task requires literal absolute metiqd.exe, bootstrap, config and log paths in the current profile mode")
	}
	t, err := b.inspect(ctx)
	if err != nil {
		return err
	}
	args := b.arguments(spec)
	if t.XML != "" {
		if strings.EqualFold(t.Binary, spec.Binary) && t.Arguments == args && t.Autostart == spec.Autostart {
			return nil
		}
		return errors.New("uninstall the existing user task before changing its registration")
	}
	if f, err := os.Stat(spec.Binary); err != nil || !f.Mode().IsRegular() {
		return errors.New("user task executable is not a regular file")
	}
	if err := checkState(b.home); err != nil {
		return err
	}
	_, err = b.request(ctx, taskRequest{Op: "create", Binary: spec.Binary, Arguments: args, Directory: filepath.Dir(spec.Binary), Autostart: spec.Autostart})
	return err
}

func (b *userTask) Start(ctx context.Context) error {
	return b.start(ctx, false)
}

func (b *userTask) start(ctx context.Context, afterStop bool) error {
	t, err := b.inspect(ctx)
	if err != nil {
		return err
	}
	if t.XML == "" {
		return errors.New("user task is not installed")
	}
	if t.State == 1 { // disabled
		return errors.New("user task is disabled in Task Scheduler")
	}
	active := t.State == 2 || t.State == 4 // queued or running
	if active && afterStop {
		return errors.New("user task is still active in Task Scheduler; query status before retrying")
	}
	if !active {
		if !afterStop && b.checkLaunch != nil {
			if err := b.checkLaunch(); err != nil {
				return err
			}
		}
		if err := checkState(b.home); err != nil {
			return err
		}
	}
	await := b.awaitWorker
	if await == nil {
		await = b.awaitWorkerReady
	}
	var launchErr error
	readyErr := await(ctx, t.Binary, func() error {
		if !active {
			_, launchErr = b.request(ctx, taskRequest{Op: "start", XML: t.XML})
		}
		return launchErr
	})
	// Inspect once after the worker readiness signal (or failure). Run merely
	// accepts a request; queued and running alone do not prove a usable worker.
	confirmed, err := b.inspect(ctx)
	if err != nil {
		return err
	}
	if confirmed.XML != t.XML {
		return errors.New("user task registration changed during start")
	}
	if launchErr == nil && readyErr == nil && confirmed.State == 4 {
		return nil
	}
	if confirmed.State != 4 && confirmed.LastResult == 0x41303 {
		return errors.New("user task did not launch: Task Scheduler reports the task has not run; an interactive session for the task user is required")
	}
	if launchErr != nil {
		readyErr = launchErr
	}
	if readyErr == nil {
		readyErr = errors.New("worker is not running in Task Scheduler")
	}
	return fmt.Errorf("user task launch was not confirmed (Task Scheduler state %d, last result %#x): %w", confirmed.State, uint32(confirmed.LastResult), readyErr)
}

func (b *userTask) Stop(ctx context.Context) error {
	t, err := b.inspect(ctx)
	if err != nil || t.XML == "" {
		return err
	}
	return b.stop(ctx, t)
}

func (b *userTask) stop(ctx context.Context, t taskRecord) error {
	p, err := b.openWorker(ctx, t.Binary)
	if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
		if t.State == 2 || t.State == 4 {
			return errors.New("user task has no ready stop channel; query status before retrying")
		}
		// A worker releases its pipe only as it exits. Never report success based
		// on scheduler state alone when another process still holds daemon state.
		return checkState(b.home)
	}
	if err != nil {
		return err
	}
	defer p.close()
	return p.stop(ctx)
}

func (b *userTask) Restart(ctx context.Context) error {
	t, err := b.inspect(ctx)
	if err != nil {
		return err
	}
	if t.XML == "" {
		return errors.New("user task is not installed")
	}
	if t.State == 1 {
		return errors.New("user task is disabled in Task Scheduler")
	}
	if b.checkLaunch != nil {
		if err := b.checkLaunch(); err != nil {
			return err
		}
	}
	if err := b.stop(ctx, t); err != nil {
		return err
	}
	return b.start(ctx, true)
}

func (b *userTask) Uninstall(ctx context.Context) error {
	t, err := b.inspect(ctx)
	if err != nil || t.XML == "" {
		return err
	}
	if err := b.stop(ctx, t); err != nil {
		return err
	}
	_, err = b.request(ctx, taskRequest{Op: "remove", XML: t.XML, Enabled: t.State != 1})
	return err
}

func (b *userTask) Status(ctx context.Context) (Status, error) {
	t, err := b.inspect(ctx)
	if err != nil {
		return Status{}, err
	}
	if t.XML == "" {
		return status(NotInstalled, 0), nil
	}
	if t.State == 4 {
		p, err := b.openWorker(ctx, t.Binary)
		if err == nil {
			defer p.close()
			return status(Running, int(p.pid)), nil
		}
		if !errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
			return Status{}, err
		}
	}
	switch t.State {
	case 2, 4:
		return status(Starting, 0), nil
	case 1, 3:
		if t.LastResult != 0 && t.LastResult != 0x41303 {
			return status(Failed, 0), nil
		} // never run is not a failure
		return status(Stopped, 0), nil
	default:
		return Status{}, errors.New("unknown Windows user task state")
	}
}

func (b *userTask) ownsLauncher(ctx context.Context, binary string) (bool, error) {
	t, err := b.inspect(ctx)
	return err == nil && t.XML != "" && strings.EqualFold(t.Binary, binary), err
}
