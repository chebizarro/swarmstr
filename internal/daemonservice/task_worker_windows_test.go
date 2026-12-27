package daemonservice

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"
)

type observedPipeWait struct {
	context.Context
	waiting chan struct{}
}

func (c observedPipeWait) Done() <-chan struct{} {
	close(c.waiting)
	return c.Context.Done()
}

func TestWaitForWorkerPipeHonorsCancellation(t *testing.T) {
	name := fmt.Sprintf(`\\.\pipe\metiq-worker-cancel-test-%d`, os.Getpid())
	listener, err := winio.ListenPipe(name, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	path, err := windows.UTF16PtrFromString(name)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	observed := observedPipeWait{ctx, make(chan struct{})}
	result := make(chan error, 1)
	go func() { result <- waitForWorkerPipe(observed, path, workerReadyLimit) }()
	<-observed.waiting
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("busy pipe wait returned %v, want cancellation", err)
		}
	case <-time.After(workerReadyLimit / 2):
		t.Fatal("cancelled caller waited for the pipe")
	}
}

func TestDialWorkerPipeWaitsForAccept(t *testing.T) {
	name := fmt.Sprintf(`\\.\pipe\metiq-worker-test-%d`, os.Getpid())
	listener, err := winio.ListenPipe(name, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	// Reserve the name without accepting yet; CreateFile sees a busy pipe.
	path, err := windows.UTF16PtrFromString(name)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(path, windows.GENERIC_WRITE, 0, nil, windows.OPEN_EXISTING, 0, 0)
	if err == nil {
		windows.CloseHandle(h)
	}
	if !errors.Is(err, windows.ERROR_PIPE_BUSY) {
		t.Fatalf("reserved pipe should be busy: %v", err)
	}

	accepted := make(chan error, 1)
	go func() {
		conn, err := listener.Accept()
		if err == nil {
			err = conn.Close()
		}
		accepted <- err
	}()
	h, err = dialWorkerPipe(context.Background(), name)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(h)
	if err := <-accepted; err != nil {
		t.Fatal(err)
	}
}
