package ws

import (
	"context"
	"net"
	"testing"
)

func TestRuntimeShutdownReleasesBoundListener(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runtime, err := Start(ctx, RuntimeOptions{Addr: "127.0.0.1:0"})
	if err != nil {
		t.Fatal(err)
	}
	addr := runtime.Addr()
	if err := runtime.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatalf("address remains bound after shutdown: %v", err)
	}
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
}
