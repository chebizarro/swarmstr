// Package editoracp implements Agent Client Protocol v1, not Nostr ACP.
package editoracp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"sync"
	"sync/atomic"
)

const Version = 1
const MaxFrame = 4 << 20

type RPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *RPCError) Error() string { return e.Message }

type Frame struct {
	Version string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

// Peer multiplexes requests and reverse requests over a newline-framed stream.
// The handler runs on the reader and must not block on another protocol call.
type Peer struct {
	stream  io.ReadWriteCloser
	ctx     context.Context
	cancel  context.CancelFunc
	write   sync.Mutex
	mu      sync.Mutex
	pending map[string]chan Frame
	next    atomic.Uint64
}

func NewPeer(ctx context.Context, stream io.ReadWriteCloser) *Peer {
	ctx, cancel := context.WithCancel(ctx)
	return &Peer{stream: stream, ctx: ctx, cancel: cancel, pending: make(map[string]chan Frame)}
}
func (p *Peer) Done() <-chan struct{} { return p.ctx.Done() }
func (p *Peer) Close()                { p.cancel() }

func (p *Peer) Serve(handle func(context.Context, Frame)) error {
	stop := context.AfterFunc(p.ctx, func() { _ = p.stream.Close() })
	defer func() { p.cancel(); stop(); _ = p.stream.Close() }()
	scanner := bufio.NewScanner(p.stream)
	scanner.Buffer(make([]byte, 4096), MaxFrame)
	for scanner.Scan() {
		var f Frame
		if json.Unmarshal(scanner.Bytes(), &f) != nil || f.Version != "2.0" || !validID(f.ID) {
			return errors.New("invalid ACP frame")
		}
		if f.Method != "" {
			if f.Result != nil || f.Error != nil {
				return errors.New("invalid ACP request")
			}
			handle(p.ctx, f)
			continue
		}
		if len(f.ID) == 0 || (f.Result == nil) == (f.Error == nil) {
			return errors.New("invalid ACP response")
		}
		p.mu.Lock()
		if ch := p.pending[string(f.ID)]; ch != nil {
			delete(p.pending, string(f.ID))
			ch <- f
		}
		p.mu.Unlock()
	}
	return scanner.Err()
}

func validID(id json.RawMessage) bool {
	if len(id) == 0 {
		return true
	}
	var str string
	if id[0] == '"' {
		return json.Unmarshal(id, &str) == nil
	}
	_, err := strconv.ParseInt(string(id), 10, 64)
	return err == nil
}

func (p *Peer) send(f Frame) error {
	f.Version = "2.0"
	b, err := json.Marshal(f)
	if err != nil {
		return err
	}
	if len(b)+1 >= MaxFrame {
		return errors.New("ACP frame exceeds size limit")
	}
	p.write.Lock()
	defer p.write.Unlock()
	if err := p.ctx.Err(); err != nil {
		return err
	}
	n, err := p.stream.Write(append(b, '\n'))
	if err == nil && n != len(b)+1 {
		err = io.ErrShortWrite
	}
	if err != nil {
		p.cancel()
	}
	return err
}

func (p *Peer) Reply(id json.RawMessage, result any, rpcErr *RPCError) error {
	if len(id) == 0 {
		return nil
	}
	f := Frame{ID: id, Error: rpcErr}
	if rpcErr == nil {
		b, err := json.Marshal(result)
		if err != nil {
			return err
		}
		f.Result = b
	}
	return p.send(f)
}

func (p *Peer) Notify(method string, params any) error {
	b, err := json.Marshal(params)
	if err != nil {
		return err
	}
	return p.send(Frame{Method: method, Params: b})
}

func (p *Peer) Call(ctx context.Context, method string, params, result any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	id := strconv.FormatUint(p.next.Add(1), 10)
	b, err := json.Marshal(params)
	if err != nil {
		return err
	}
	ch := make(chan Frame, 1)
	p.mu.Lock()
	p.pending[id] = ch
	p.mu.Unlock()
	defer func() { p.mu.Lock(); delete(p.pending, id); p.mu.Unlock() }()
	if err := p.send(Frame{ID: json.RawMessage(id), Method: method, Params: b}); err != nil {
		return err
	}
	var f Frame
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-p.Done():
		// A peer is allowed to send its terminal reply and exit immediately.
		// Prefer a fully decoded reply over the subsequent EOF.
		select {
		case f = <-ch:
		default:
			return io.ErrClosedPipe
		}
	case f = <-ch:
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if f.Error != nil {
		return f.Error
	}
	if result != nil {
		if err := json.Unmarshal(f.Result, result); err != nil {
			return fmt.Errorf("invalid ACP result for %s: %w", method, err)
		}
	}
	return nil
}

type Text struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type PermissionOption struct {
	ID   string `json:"optionId"`
	Name string `json:"name"`
	Kind string `json:"kind"`
}

type PermissionResult struct {
	Outcome struct {
		Kind string `json:"outcome"`
		ID   string `json:"optionId"`
	} `json:"outcome"`
}
