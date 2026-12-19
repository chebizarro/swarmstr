// Package metiqclient implements the Metiq gateway WebSocket client for Go.
// A Client represents one generation; callers redial and resubscribe explicitly.
package metiqclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"metiq/internal/gateway/protocol"
)

const maxPending = 64

var (
	ErrClosed        = errors.New("gateway client closed")
	ErrIndeterminate = errors.New("gateway request outcome is indeterminate")
	ErrResync        = errors.New("gateway connection requires resync")
	ErrProtocol      = errors.New("invalid gateway protocol state")
	ErrOverflow      = errors.New("gateway event buffer overflow")
	ErrBusy          = errors.New("gateway client capacity reached")
	generationID     atomic.Uint64
)

// GatewayError is an explicit rejection, not a transport failure.
type GatewayError struct {
	Method, Code, Message string
	Details               json.RawMessage
	Retryable             bool
	RetryAfterMS          int64
}

func (e *GatewayError) Error() string { return e.Method + ": " + e.Message }

type wireFrame struct {
	Type, ID, Event string
	OK              *bool
	Payload         json.RawMessage
	Error           *struct {
		Code, Message string
		Details       json.RawMessage
		Retryable     bool
		RetryAfterMS  int64
	}
	Seq          *int64
	StateVersion *StateVersion
}

func (f wireFrame) gatewayError(method string) error {
	e := f.Error
	return &GatewayError{method, e.Code, e.Message, e.Details, e.Retryable, e.RetryAfterMS}
}

func readFrame(ctx context.Context, conn *websocket.Conn) (wireFrame, error) {
	var f wireFrame
	_, raw, err := conn.Read(ctx)
	if err != nil {
		return f, err
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		return f, fmt.Errorf("%w: %v", ErrProtocol, err)
	}
	switch f.Type {
	case protocol.FrameTypeResponse:
		if strings.TrimSpace(f.ID) != "" && f.OK != nil && *f.OK == (f.Error == nil) &&
			(f.Error == nil || (strings.TrimSpace(f.Error.Code) != "" && strings.TrimSpace(f.Error.Message) != "" && f.Payload == nil)) {
			return f, nil
		}
	case protocol.FrameTypeEvent:
		if strings.TrimSpace(f.Event) != "" && f.Event != "connect.challenge" && f.OK == nil && f.Error == nil && f.ID == "" {
			return f, nil
		}
	}
	return f, fmt.Errorf("%w: malformed %q frame", ErrProtocol, f.Type)
}

func writeRequest(ctx context.Context, conn *websocket.Conn, id, method string, params json.RawMessage) error {
	return wsjson.Write(ctx, conn, protocol.RequestFrame{Type: protocol.FrameTypeRequest, ID: id, Method: method, Params: params})
}

// ConnectionState describes the generation, including why reconciliation is
// required. Done closes on disconnection; consult State after it closes.
type ConnectionState struct {
	Connected      bool
	ResyncRequired bool
	Err            error
}

// Client owns one live WS connection and does not replay any calls.
type Client struct {
	conn     *websocket.Conn
	features FeatureSet
	prefix   string
	writer   chan struct{}
	done     chan struct{}

	mu      sync.Mutex
	state   ConnectionState
	next    uint64
	pending map[string]chan wireFrame
	subs    map[*Subscription]struct{}
	subGate chan struct{}
}

func newClient(conn *websocket.Conn, features FeatureSet) *Client {
	c := &Client{
		conn: conn, features: features, prefix: strconv.FormatUint(generationID.Add(1), 10) + ":",
		writer: make(chan struct{}, 1), done: make(chan struct{}), subGate: make(chan struct{}, 1),
		state: ConnectionState{Connected: true}, pending: make(map[string]chan wireFrame),
		subs: make(map[*Subscription]struct{}),
	}
	go c.readLoop()
	return c
}

// Features returns an independent copy of the hello features.
func (c *Client) Features() FeatureSet {
	f := c.features
	f.Methods, f.Events, f.Scopes = slices.Clone(f.Methods), slices.Clone(f.Events), slices.Clone(f.Scopes)
	f.MethodDescriptors = slices.Clone(f.MethodDescriptors)
	return f
}

func (c *Client) Done() <-chan struct{} { return c.done }

func (c *Client) State() ConnectionState {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.state
}

// Close ends the generation. It is safe to call repeatedly.
func (c *Client) Close() error {
	c.end(ErrClosed, false)
	return nil
}

func (c *Client) end(err error, resync bool) {
	c.mu.Lock()
	ended := c.endLocked(err, resync)
	c.mu.Unlock()
	if ended {
		_ = c.conn.CloseNow()
	}
}

func (c *Client) endLocked(err error, resync bool) bool {
	if !c.state.Connected {
		return false
	}
	if resync {
		err = &classifiedError{error: err, class: ErrResync}
	}
	c.state = ConnectionState{ResyncRequired: resync, Err: err}
	for sub := range c.subs {
		sub.finishLocked(err)
	}
	clear(c.pending)
	close(c.done)
	return true
}

func (c *Client) acquire(ctx context.Context, gate chan struct{}) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-c.done:
		return c.State().Err
	case gate <- struct{}{}:
		if err := ctx.Err(); err != nil {
			<-gate
			return err
		}
		return nil
	}
}

// Call waits for a matching response. Cancellation after submission stops
// waiting, not server execution. A lost connection after writing is
// ErrIndeterminate; even a write error can mean the server received the call.
func (c *Client) Call(ctx context.Context, method string, params json.RawMessage) (json.RawMessage, error) {
	return c.call(ctx, method, params, nil)
}

// UploadNodeArtifact sends one binary node.artifact.upload request. Metadata
// carries the invocation ID, MIME type and lowercase SHA-256 digest.
func (c *Client) UploadNodeArtifact(ctx context.Context, params json.RawMessage, artifact []byte) (json.RawMessage, error) {
	if len(artifact) == 0 || len(artifact) > protocol.NodeArtifactMaxBytes {
		return nil, fmt.Errorf("invalid node artifact length")
	}
	return c.call(ctx, "node.artifact.upload", params, artifact)
}

func (c *Client) call(ctx context.Context, method string, params json.RawMessage, artifact []byte) (json.RawMessage, error) {
	if strings.TrimSpace(method) == "" || (len(params) != 0 && !json.Valid(params)) {
		return nil, fmt.Errorf("%s: invalid request", method)
	}
	if err := c.acquire(ctx, c.writer); err != nil {
		return nil, fmt.Errorf("%s: write request: %w", method, err)
	}
	c.mu.Lock()
	if !c.state.Connected || len(c.pending) == maxPending {
		err := c.state.Err
		if err == nil {
			err = ErrBusy
		}
		c.mu.Unlock()
		<-c.writer
		return nil, fmt.Errorf("%s: write request: %w", method, err)
	}
	c.next++
	id := c.prefix + strconv.FormatUint(c.next, 10)
	waiter := make(chan wireFrame, 1)
	c.pending[id] = waiter
	c.mu.Unlock()

	// Copy before handing ownership to the writer. Call may return on cancellation
	// while the admitted write is still using its private copy.
	params = slices.Clone(params)
	var binary []byte
	if artifact != nil {
		var err error
		binary, err = protocol.EncodeNodeArtifactFrame(protocol.RequestFrame{Type: protocol.FrameTypeRequest, ID: id, Method: method, Params: params}, artifact)
		if err != nil {
			c.mu.Lock()
			delete(c.pending, id)
			c.mu.Unlock()
			<-c.writer
			return nil, err
		}
	}
	written := make(chan error, 1)
	go func() {
		defer func() { <-c.writer }()
		if err := ctx.Err(); err != nil {
			c.mu.Lock()
			delete(c.pending, id)
			c.mu.Unlock()
			written <- fmt.Errorf("%s: write request: %w", method, err)
			return
		}
		// Canceling a waiter must not interrupt the shared socket mid-frame.
		writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		var err error
		if binary != nil {
			err = c.conn.Write(writeCtx, websocket.MessageBinary, binary)
		} else {
			err = writeRequest(writeCtx, c.conn, id, method, params)
		}
		if err != nil {
			c.end(err, true)
			written <- outcomeError(method, "write request", err)
			return
		}
		written <- nil
	}()
	select {
	case err := <-written:
		if err != nil {
			return nil, err
		}
	case <-ctx.Done():
		return nil, c.cancelCall(id, method, ctx.Err())
	}
	var f wireFrame
	select {
	case f = <-waiter:
	case <-ctx.Done():
		return nil, c.cancelCall(id, method, ctx.Err())
	case <-c.done:
		select {
		case f = <-waiter:
		default:
			return nil, outcomeError(method, "read response", c.State().Err)
		}
	}
	if !*f.OK {
		return nil, f.gatewayError(method)
	}
	return f.Payload, nil
}

func (c *Client) cancelCall(id, method string, err error) error {
	c.mu.Lock()
	// Keep only the ID until the late response arrives. Canceled IDs also
	// count toward maxPending so a silent peer cannot grow this state.
	if _, exists := c.pending[id]; exists {
		c.pending[id] = nil
	}
	c.mu.Unlock()
	return fmt.Errorf("%s: read response: %w", method, err)
}

func outcomeError(method, stage string, err error) error {
	return &classifiedError{error: fmt.Errorf("%s: %s: %w", method, stage, err), class: ErrIndeterminate}
}

// Preserve the underlying visible error while exposing a machine-readable class.
type classifiedError struct {
	error
	class error
}

func (e *classifiedError) Is(target error) bool { return e.class == target }
func (e *classifiedError) Unwrap() error        { return e.error }

func (c *Client) readLoop() {
	for {
		f, err := readFrame(context.Background(), c.conn)
		if err != nil {
			c.end(err, true)
			return
		}
		c.mu.Lock()
		if !c.state.Connected {
			c.mu.Unlock()
			return
		}
		if f.Type == protocol.FrameTypeResponse {
			if waiter, exists := c.pending[f.ID]; exists {
				if waiter != nil {
					waiter <- f
				}
				delete(c.pending, f.ID)
			} else {
				err = fmt.Errorf("%w: unexpected response ID %q", ErrProtocol, f.ID)
			}
		} else {
			err = c.deliverLocked(f)
		}
		if err != nil {
			c.endLocked(err, true)
			c.mu.Unlock()
			_ = c.conn.CloseNow()
			return
		}
		c.mu.Unlock()
	}
}
