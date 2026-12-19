package main

import (
	"context"
	"log"

	"golang.org/x/sys/windows/svc"
	"metiq/internal/daemonservice"
)

func platformService(ctx context.Context, args []string) bool {
	if len(args) == 0 || args[0] != "--windows-service" {
		return false
	}
	if len(args) < 2 {
		log.Fatal("Windows service entry requires a service home")
	}
	daemonArgs := append([]string{"--service-home", args[1]}, args[2:]...)
	if err := svc.Run(daemonservice.WindowsServiceName, scmHandler{ctx, func(ctx context.Context) { runMetiqDaemon(ctx, daemonArgs) }}); err != nil {
		log.Fatalf("dispatch Windows service (start it through SCM): %v", err)
	}
	return true
}

type scmHandler struct {
	parent context.Context
	run    func(context.Context)
}

func (h scmHandler) Execute(_ []string, requests <-chan svc.ChangeRequest, status chan<- svc.Status) (bool, uint32) {
	ctx, cancel := context.WithCancel(h.parent)
	defer cancel()
	done := make(chan struct{})
	go func() { defer close(done); h.run(ctx) }()
	current := svc.Status{State: svc.Running, Accepts: svc.AcceptStop | svc.AcceptShutdown}
	status <- current
	stop := func() {
		if current.State == svc.StopPending {
			return
		}
		current = svc.Status{State: svc.StopPending, WaitHint: 45000}
		status <- current
		cancel()
	}
	parentDone := h.parent.Done()
	for {
		select {
		case <-done:
			// svc.Run reports Stopped only after the normal daemon return, including
			// draining in-flight work and deferred state cleanup.
			return false, 0
		case <-parentDone:
			stop()
			parentDone = nil
		case req, ok := <-requests:
			if !ok {
				stop()
				requests = nil
				continue
			}
			switch req.Cmd {
			case svc.Stop, svc.Shutdown:
				stop()
			case svc.Interrogate:
				status <- current
			}
		}
	}
}
