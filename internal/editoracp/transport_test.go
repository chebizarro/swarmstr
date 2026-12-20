package editoracp

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestEditorACPOperatorTunnelEOF(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	finished := make(chan bool, 1)
	server := NewServer(func(ctx context.Context, _ Session, _ string, ask AskPermission) (string, error) {
		finished <- ask(ctx, Permission{ID: "one", Title: "fixture"})
		return "", ctx.Err()
	}, Settings{})
	gateway := httptest.NewServer(server.OperatorHandler(ctx, "test-operator"))
	defer gateway.Close()
	url := "ws" + strings.TrimPrefix(gateway.URL, "http")
	if err := Bridge(ctx, url, "wrong", io.NopCloser(strings.NewReader("")), io.Discard); err == nil {
		t.Fatal("invalid operator accepted")
	}
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	defer inW.Close()
	defer outR.Close()
	done := make(chan error, 1)
	go func() { done <- Bridge(ctx, url, "test-operator", inR, outW); _ = outW.Close() }()
	enc := json.NewEncoder(inW)
	dec := json.NewDecoder(bufio.NewReader(outR))
	request := func(id int, method string, params any) Frame {
		t.Helper()
		if err := enc.Encode(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}); err != nil {
			t.Fatal(err)
		}
		var f Frame
		if err := dec.Decode(&f); err != nil {
			t.Fatal(err)
		}
		return f
	}
	if f := request(1, "initialize", map[string]int{"protocolVersion": 1}); f.Error != nil {
		t.Fatal(f.Error)
	}
	f := request(2, "session/new", map[string]string{"cwd": absoluteTestCWD(t)})
	var session Session
	if err := json.Unmarshal(f.Result, &session); err != nil || session.ID == "" {
		t.Fatalf("invalid session: %v", err)
	}
	if f := request(3, "session/prompt", map[string]any{"sessionId": session.ID, "prompt": []Text{{"text", "check EOF"}}}); f.Method != "session/request_permission" {
		t.Fatalf("expected permission request, got %s", f.Method)
	}
	_ = inW.Close()
	select {
	case allow := <-finished:
		if allow {
			t.Fatal("disconnect allowed permission")
		}
	case <-ctx.Done():
		t.Fatal("disconnect did not finish permission")
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("stdio bridge did not stop at EOF")
	}
}
