package daemonservice

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"strings"
	"time"

	"github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"
)

const stopWorker byte = 1

func (b *userTask) pipeName() string { return `\\.\pipe\` + b.name + "-stop-v1" }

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
	pipe, process windows.Handle
	pid           uint32
}

func (p *userTaskProcess) close() {
	_ = windows.CloseHandle(p.pipe)
	_ = windows.CloseHandle(p.process)
}

func (b *userTask) openWorker(binary string) (*userTaskProcess, error) {
	path, err := windows.UTF16PtrFromString(b.pipeName())
	if err != nil {
		return nil, err
	}
	pipe, err := windows.CreateFile(path, windows.GENERIC_WRITE, 0, nil, windows.OPEN_EXISTING,
		windows.SECURITY_SQOS_PRESENT|windows.SECURITY_IDENTIFICATION, 0)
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
	var path [32768]uint16
	n := uint32(len(path))
	if windows.QueryFullProcessImageName(process, 0, &path[0], &n) != nil || !strings.EqualFold(windows.UTF16ToString(path[:n]), binary) {
		return foreign
	}
	return nil
}

func (p *userTaskProcess) stop(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var written uint32
	if err := windows.WriteFile(p.pipe, []byte{stopWorker}, &written, nil); err != nil || written != 1 {
		return errors.New("could not request graceful user task shutdown")
	}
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
	result, err := windows.WaitForMultipleObjects([]windows.Handle{p.process, event}, false, windows.INFINITE)
	if err != nil {
		return err
	}
	if result == windows.WAIT_OBJECT_0 {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return errors.New("user task exit could not be confirmed")
}
