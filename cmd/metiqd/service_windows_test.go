package main

import (
	"context"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/windows/svc"
)

func TestSCMStopWaitsForDaemon(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	canceled := make(chan struct{})
	cleanup := make(chan struct{})
	h := scmHandler{ctx, func(ctx context.Context) {
		<-ctx.Done()
		close(canceled)
		<-cleanup
	}}
	requests := make(chan svc.ChangeRequest, 1)
	status := make(chan svc.Status, 3)
	returned := make(chan struct{})
	go func() { h.Execute(nil, requests, status); close(returned) }()
	release := sync.OnceFunc(func() { close(cleanup) })
	defer release()
	receive := func() svc.Status {
		t.Helper()
		select {
		case got := <-status:
			return got
		case <-ctx.Done():
			t.Fatal("timed out waiting for SCM status")
			return svc.Status{}
		}
	}
	if got := receive(); got.State != svc.Running {
		t.Fatalf("initial status: %+v", got)
	}
	requests <- svc.ChangeRequest{Cmd: svc.Stop}
	if got := receive(); got.State != svc.StopPending {
		t.Fatalf("stop status: %+v", got)
	}
	select {
	case <-canceled:
	case <-ctx.Done():
		t.Fatal("SCM stop never canceled daemon")
	}
	// The continuing response proves the handler hasn't returned while the
	// daemon's shutdown barrier is held.
	requests <- svc.ChangeRequest{Cmd: svc.Interrogate}
	if got := receive(); got.State != svc.StopPending {
		t.Fatalf("shutdown status: %+v", got)
	}
	select {
	case <-returned:
		t.Fatal("handler returned before daemon cleanup")
	default:
	}
	release()
	select {
	case <-returned:
	case <-ctx.Done():
		t.Fatal("SCM handler did not return after cleanup")
	}
}
