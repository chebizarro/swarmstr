package installer

import (
	"context"
	"os"
	"testing"
	"time"

	"metiq/internal/daemonservice"
)

type readyService struct {
	Service
	pid int
}

func (s readyService) Status(context.Context) (daemonservice.Status, error) {
	return daemonservice.Status{State: daemonservice.Running, PID: s.pid}, nil
}

func TestServiceReadinessBindsProcessAndVersion(t *testing.T) {
	home := t.TempDir()
	if err := os.MkdirAll(daemonservice.StateDir(home), 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	written := make(chan error, 1)
	go func() { written <- MarkServiceReady(home, "1.0.1") }()
	if err := WaitServiceReady(ctx, home, "v1.0.1", readyService{pid: os.Getpid()}); err != nil {
		t.Fatal(err)
	}
	if err := <-written; err != nil {
		t.Fatal(err)
	}
	if err := WaitServiceReady(ctx, home, "v1.0.2", readyService{pid: os.Getpid()}); err == nil {
		t.Fatal("accepted old version")
	}
	if err := WaitServiceReady(ctx, home, "v1.0.1", readyService{pid: os.Getpid() + 1}); err == nil {
		t.Fatal("accepted foreign process")
	}
}
