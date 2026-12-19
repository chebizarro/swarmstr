package contractfixture

// Native is a test fixture driver, not a gateway implementation. It speaks
// private JSONL over the C runner's stdio; only that process owns the socket.

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

type Native struct {
	t       *testing.T
	ctx     context.Context
	process *exec.Cmd
	stdin   io.WriteCloser
	enc     *json.Encoder
	dec     *json.Decoder
	serial  int
	pending map[int]NativeReply
}

type NativeReply struct {
	Serial int
	Value  json.RawMessage
	Error  string
}

func StartNative(t *testing.T, ctx context.Context, seed string) *Native {
	t.Helper()
	bin := os.Getenv("METIQ_CONFORMANCE_NATIVE")
	if !filepath.IsAbs(bin) {
		t.Fatal("METIQ_CONFORMANCE_NATIVE must be an absolute test runner path")
	}
	cmd := exec.CommandContext(ctx, bin)
	cmd.Env = append(os.Environ(), "METIQ_FIXTURE_SEED="+seed)
	cmd.Stderr = os.Stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	n := &Native{t: t, ctx: ctx, process: cmd, stdin: in,
		enc: json.NewEncoder(in), dec: json.NewDecoder(out), pending: map[int]NativeReply{}}
	t.Cleanup(n.Close)
	return n
}

// Close drains the worker by EOF and requires normal exit on the success path.
func (n *Native) Close() {
	n.t.Helper()
	if n.process == nil {
		return
	}
	n.stdin.Close()
	if err := n.process.Wait(); err != nil && (n.ctx.Err() == nil || !n.t.Failed()) {
		n.t.Errorf("native fixture runner exit: %v", err)
	}
	n.process = nil
}

func (n *Native) Send(op string, args map[string]any) int {
	n.t.Helper()
	n.serial++
	wire := map[string]any{"serial": n.serial, "op": op}
	for key, value := range args {
		wire[key] = value
	}
	if err := n.enc.Encode(wire); err != nil {
		n.t.Fatalf("native %s: %v", op, err)
	}
	return n.serial
}

func (n *Native) Await(serial int) NativeReply {
	n.t.Helper()
	for {
		if r, ok := n.pending[serial]; ok {
			delete(n.pending, serial)
			return r
		}
		var r NativeReply
		if err := n.dec.Decode(&r); err != nil {
			n.t.Fatalf("native response %d: %v", serial, err)
		}
		if r.Serial == serial {
			return r
		}
		n.pending[r.Serial] = r
	}
}

func (n *Native) Do(op string, args map[string]any) NativeReply {
	n.t.Helper()
	return n.Await(n.Send(op, args))
}

func (n *Native) Require(op string, args map[string]any) json.RawMessage {
	n.t.Helper()
	r := n.Do(op, args)
	if r.Error != "" {
		n.t.Fatalf("native %s: %s", op, r.Error)
	}
	return r.Value
}

type NativeFrame struct {
	OK      bool
	Event   string
	Payload json.RawMessage
	Error   struct{ Code string }
}

func (n *Native) Frame(raw json.RawMessage) NativeFrame {
	n.t.Helper()
	var frame NativeFrame
	if err := json.Unmarshal(raw, &frame); err != nil {
		n.t.Fatal(err)
	}
	return frame
}
