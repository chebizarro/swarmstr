package editoracp

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"sync/atomic"
	"testing"
	"time"
)

func connectTest(t *testing.T, server *Server, handle func(context.Context, *Peer, Frame)) (*Peer, context.Context, func()) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	a, b := net.Pipe()
	done, clientDone := make(chan struct{}), make(chan struct{})
	go func() { defer close(done); _ = server.Serve(ctx, a) }()
	client := NewPeer(ctx, b)
	go func() {
		defer close(clientDone)
		_ = client.Serve(func(ctx context.Context, f Frame) { handle(ctx, client, f) })
	}()
	stop := func() { cancel(); <-clientDone; <-done }
	t.Cleanup(stop)
	if err := client.Call(ctx, "initialize", map[string]int{"protocolVersion": 1}, nil); err != nil {
		t.Fatal(err)
	}
	return client, ctx, stop
}

func TestEditorACPCancelDuringPermission(t *testing.T) {
	var executed atomic.Bool
	server := NewServer(func(ctx context.Context, _ Session, _ string, ask AskPermission) (string, error) {
		if ask(ctx, Permission{ID: "tool-1", Title: "fixture command"}) {
			executed.Store(true)
		}
		return "", ctx.Err()
	}, Settings{})
	request := make(chan Frame, 1)
	client, ctx, _ := connectTest(t, server, func(_ context.Context, _ *Peer, f Frame) {
		if f.Method == "session/request_permission" {
			request <- f
		}
	})
	var session Session
	if err := client.Call(ctx, "session/new", map[string]string{"cwd": absoluteTestCWD(t)}, &session); err != nil {
		t.Fatal(err)
	}
	type result struct{ StopReason string }
	resultCh := make(chan result, 1)
	failure := make(chan error, 1)
	go func() {
		var r result
		err := client.Call(ctx, "session/prompt", map[string]any{"sessionId": session.ID, "prompt": []Text{{"text", "test"}}}, &r)
		if err != nil {
			failure <- err
			return
		}
		resultCh <- r
	}()
	var ask Frame
	select {
	case ask = <-request:
	case <-ctx.Done():
		t.Fatal("permission request not emitted")
	}
	var busyError *RPCError
	if err := client.Call(ctx, "session/prompt", map[string]any{"sessionId": session.ID, "prompt": []Text{{"text", "test"}}}, nil); !errors.As(err, &busyError) || busyError.Message != "session busy" {
		t.Fatalf("expected single-flight rejection: %v", err)
	}
	if err := client.Notify("session/cancel", map[string]string{"sessionId": session.ID}); err != nil {
		t.Fatal(err)
	}
	select {
	case r := <-resultCh:
		if r.StopReason != "cancelled" {
			t.Fatalf("stopReason=%q", r.StopReason)
		}
	case err := <-failure:
		t.Fatal(err)
	case <-ctx.Done():
		t.Fatal("prompt did not finish on cancel")
	}
	if err := client.Reply(ask.ID, map[string]any{"outcome": map[string]string{"outcome": "selected", "optionId": "allow"}}, nil); err != nil {
		t.Fatal(err)
	}
	if executed.Load() {
		t.Fatal("cancelled permission executed")
	}
}

func absoluteTestCWD(t *testing.T) string {
	t.Helper()
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	return cwd
}

func TestEditorACPSessionLifecycle(t *testing.T) {
	server := NewServer(func(_ context.Context, s Session, _ string, _ AskPermission) (string, error) { return s.Thinking, nil }, Settings{ThinkingLevels: []string{"off", "high"}})
	updates := make(chan Frame, 4)
	handler := func(_ context.Context, _ *Peer, f Frame) { updates <- f }
	client, ctx, stop := connectTest(t, server, handler)
	cwd := absoluteTestCWD(t)
	var session Session
	if err := client.Call(ctx, "session/new", map[string]string{"cwd": "relative"}, nil); err == nil {
		t.Fatal("relative cwd accepted")
	}
	if err := client.Call(ctx, "session/new", map[string]string{"cwd": cwd}, &session); err != nil {
		t.Fatal(err)
	}
	if err := client.Call(ctx, "session/set_config_option", map[string]string{"sessionId": session.ID, "configId": "thought_level", "value": "high"}, nil); err != nil {
		t.Fatal(err)
	}
	stop()
	client, ctx, _ = connectTest(t, server, handler)
	var rows struct{ Sessions []Session }
	if err := client.Call(ctx, "session/list", map[string]string{"cwd": cwd}, &rows); err != nil || len(rows.Sessions) != 1 || rows.Sessions[0].ID != session.ID {
		t.Fatalf("list: %+v %v", rows, err)
	}
	params := map[string]string{"sessionId": session.ID, "cwd": cwd}
	if err := client.Call(ctx, "session/resume", params, nil); err != nil {
		t.Fatal(err)
	}
	if len(updates) != 0 {
		t.Fatal("resume replayed history")
	}
	if err := client.Call(ctx, "session/prompt", map[string]any{"sessionId": session.ID, "prompt": []Text{{"text", "check settings"}}}, nil); err != nil {
		t.Fatal(err)
	}
	update := <-updates
	var body struct{ Update struct{ Content Text } }
	if err := json.Unmarshal(update.Params, &body); err != nil || body.Update.Content.Text != "high" {
		t.Fatalf("unexpected update: %s", update.Params)
	}
	if err := client.Call(ctx, "session/close", params, nil); err != nil {
		t.Fatal(err)
	}
	if err := client.Call(ctx, "session/close", params, nil); err == nil {
		t.Fatal("closed attachment still usable")
	}
	for i := 0; i < 8; i++ {
		if err := client.Call(ctx, "session/new", map[string]string{"cwd": cwd}, nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := client.Call(ctx, "session/new", map[string]string{"cwd": cwd}, nil); err == nil {
		t.Fatal("create rate limit not enforced")
	}
}
