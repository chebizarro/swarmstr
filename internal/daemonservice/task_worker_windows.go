package daemonservice

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"time"
	"unsafe"

	"metiq/internal/installlayout"

	"github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"
)

const (
	stopWorker       byte = 1
	workerReadyLimit      = 10 * time.Second
)

var waitNamedPipe = windows.NewLazySystemDLL("kernel32.dll").NewProc("WaitNamedPipeW")

func (b *userTask) pipeName() string { return `\\.\pipe\` + b.name + "-stop-v1" }

func (b *userTask) readinessEventName() (*uint16, error) {
	return windows.UTF16PtrFromString(`Global\` + b.name + "-worker-ready-v1")
}

// Register before asking Scheduler to run, so a fast worker cannot signal
// before the controller is listening. The event is only a wakeup: ownership
// and liveness are verified through the existing named pipe afterwards.
func (b *userTask) awaitWorkerReady(ctx context.Context, binary string, launch func() error) error {
	name, err := b.readinessEventName()
	if err != nil {
		return err
	}
	acl, err := windows.SecurityDescriptorFromString("D:P(A;;GA;;;" + b.sid + ")")
	if err != nil {
		return err
	}
	attrs := windows.SecurityAttributes{Length: uint32(unsafe.Sizeof(windows.SecurityAttributes{})), SecurityDescriptor: acl}
	ready, err := windows.CreateEvent(&attrs, 1, 0, name)
	if err != nil && !errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
		return err
	}
	defer windows.CloseHandle(ready)
	if err := launch(); err != nil {
		return err
	}
	wait, cancel := context.WithTimeout(ctx, workerReadyLimit)
	defer cancel()
	check := func() error {
		p, err := b.openWorker(wait, binary)
		if err != nil {
			return err
		}
		defer p.close()
		state, err := windows.WaitForSingleObject(p.process, 0)
		if err != nil {
			return err
		}
		if state != uint32(windows.WAIT_TIMEOUT) {
			return errors.New("user task worker already exited")
		}
		return nil
	}
	if err := check(); !errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
		return err
	}
	if err := waitForTaskHandle(wait, ready); err != nil {
		return fmt.Errorf("waiting for user task readiness: %w", err)
	}
	return check()
}

// WatchUserTask installs the task's cancellation channel after the shared
// state lock has been acquired. No manual or SCM process serves this pipe.
func WatchUserTask(home string, cancel context.CancelFunc) (func(), error) {
	backend, err := NewUserTask(home)
	if err != nil {
		return nil, err
	}
	var session uint32
	if err := windows.ProcessIdToSessionId(uint32(os.Getpid()), &session); err != nil || session == 0 || windows.GetCurrentProcessToken().IsElevated() {
		return nil, errors.New("user task must run without elevation in an interactive session")
	}
	return backend.(*userTask).watchWorker(cancel)
}

func (b *userTask) watchWorker(cancel context.CancelFunc) (func(), error) {
	listener, err := winio.ListenPipe(b.pipeName(), &winio.PipeConfig{
		SecurityDescriptor: "D:P(A;;GA;;;" + b.sid + ")", InputBufferSize: 1, OutputBufferSize: 1,
	})
	if err != nil {
		return nil, errors.New("open user task stop pipe")
	}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			if readStop(conn) {
				cancel()
			}
		}
	}()
	if name, err := b.readinessEventName(); err == nil {
		if ready, err := windows.OpenEvent(windows.EVENT_MODIFY_STATE, false, name); err == nil {
			_ = windows.SetEvent(ready)
			_ = windows.CloseHandle(ready)
		}
	}
	return func() { _ = listener.Close() }, nil
}

func readStop(conn net.Conn) bool {
	defer conn.Close()
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	var command [1]byte
	_, err := io.ReadFull(conn, command[:])
	return err == nil && command[0] == stopWorker
}

type userTaskProcess struct {
	pipe, process, launcher windows.Handle
	pid                     uint32
}

func (p *userTaskProcess) close() {
	_ = windows.CloseHandle(p.pipe)
	_ = windows.CloseHandle(p.process)
	if p.launcher != 0 {
		_ = windows.CloseHandle(p.launcher)
	}
}

func dialWorkerPipe(ctx context.Context, name string) (windows.Handle, error) {
	path, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return 0, err
	}
	ctx, cancel := context.WithTimeout(ctx, workerReadyLimit)
	defer cancel()
	deadline, _ := ctx.Deadline()
	for {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		pipe, err := windows.CreateFile(path, windows.GENERIC_WRITE, 0, nil, windows.OPEN_EXISTING,
			windows.SECURITY_SQOS_PRESENT|windows.SECURITY_IDENTIFICATION, 0)
		if !errors.Is(err, windows.ERROR_PIPE_BUSY) {
			return pipe, err
		}
		// ListenPipe reserves the name before Accept posts an instance, and
		// another client can occupy the only instance between requests. Wait
		// for the kernel to report an available instance, not just the name.
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return 0, context.DeadlineExceeded
		}
		if err := waitForWorkerPipe(ctx, path, remaining); err != nil {
			return 0, err
		}
	}
}

func waitForWorkerPipe(ctx context.Context, path *uint16, remaining time.Duration) error {
	// WaitNamedPipeW has no cancellation handle. Only the bounded kernel wait
	// may outlive the caller; it does not open a pipe or own any caller handles.
	result := make(chan error, 1)
	go func() {
		ms := (remaining + time.Millisecond - 1) / time.Millisecond
		r, _, err := waitNamedPipe.Call(uintptr(unsafe.Pointer(path)), uintptr(ms))
		switch {
		case r != 0:
			result <- nil
		case errors.Is(err, windows.ERROR_SEM_TIMEOUT):
			result <- context.DeadlineExceeded
		default:
			result <- err
		}
	}()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-result:
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
}

func (b *userTask) openWorker(ctx context.Context, binary string) (*userTaskProcess, error) {
	pipe, err := dialWorkerPipe(ctx, b.pipeName())
	if err != nil {
		return nil, err
	}
	p := &userTaskProcess{pipe: pipe}
	if err := p.verify(binary, b.sid); err != nil {
		p.close()
		return nil, err
	}
	return p, nil
}

func (p *userTaskProcess) verify(binary, sid string) error {
	foreign := errors.New("refusing unverified user task process")
	if err := windows.GetNamedPipeServerProcessId(p.pipe, &p.pid); err != nil {
		return foreign
	}
	process, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, p.pid)
	if err != nil {
		return foreign
	}
	p.process = process
	var session uint32
	if err := windows.ProcessIdToSessionId(p.pid, &session); err != nil || session == 0 {
		return foreign
	}
	var token windows.Token
	if windows.OpenProcessToken(process, windows.TOKEN_QUERY, &token) != nil {
		return foreign
	}
	defer token.Close()
	user, err := token.GetTokenUser()
	if err != nil || user.User.Sid.String() != sid || token.IsElevated() {
		return foreign
	}
	expected, err := installlayout.ResolveLauncher(binary)
	if err != nil {
		return foreign
	}
	if !matchesTaskImage(process, expected) {
		return foreign
	}
	if !strings.EqualFold(binary, expected) {
		// Scheduler owns the stable launcher. Wait for its exit as well as
		// the worker before changing the active generation.
		var info windows.PROCESS_BASIC_INFORMATION
		if windows.NtQueryInformationProcess(process, windows.ProcessBasicInformation, unsafe.Pointer(&info), uint32(unsafe.Sizeof(info)), nil) != nil ||
			info.InheritedFromUniqueProcessId == 0 || info.InheritedFromUniqueProcessId > uintptr(^uint32(0)) {
			return foreign
		}
		launcher, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(info.InheritedFromUniqueProcessId))
		if err != nil {
			return foreign
		}
		p.launcher = launcher
		if !matchesTaskImage(launcher, binary) {
			return foreign
		}
		var parent windows.Token
		if windows.OpenProcessToken(launcher, windows.TOKEN_QUERY, &parent) != nil {
			return foreign
		}
		defer parent.Close()
		owner, err := parent.GetTokenUser()
		if err != nil || owner.User.Sid.String() != sid || parent.IsElevated() {
			return foreign
		}
	}
	return nil
}

func matchesTaskImage(process windows.Handle, expected string) bool {
	var path [32768]uint16
	n := uint32(len(path))
	return windows.QueryFullProcessImageName(process, 0, &path[0], &n) == nil &&
		strings.EqualFold(windows.UTF16ToString(path[:n]), expected)
}

func (p *userTaskProcess) stop(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var written uint32
	if err := windows.WriteFile(p.pipe, []byte{stopWorker}, &written, nil); err != nil || written != 1 {
		return errors.New("could not request graceful user task shutdown")
	}
	if err := waitForTaskHandle(ctx, p.process); err != nil {
		return err
	}
	if p.launcher != 0 {
		return waitForTaskHandle(ctx, p.launcher)
	}
	return nil
}

func waitForTaskHandle(ctx context.Context, target windows.Handle) error {
	event, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return err
	}
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() { _ = windows.SetEvent(event); close(done) })
	defer func() {
		if !stop() {
			<-done
		}
		_ = windows.CloseHandle(event)
	}()
	result, err := windows.WaitForMultipleObjects([]windows.Handle{target, event}, false, windows.INFINITE)
	if err != nil {
		return err
	}
	if result == windows.WAIT_OBJECT_0 {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return errors.New("user task wait could not be confirmed")
}
