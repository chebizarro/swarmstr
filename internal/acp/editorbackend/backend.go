// Package editorbackend adapts a supervised Agent Client Protocol v1 agent to
// the local ACP manager. It neither speaks nor upgrades Nostr ACP.
package editorbackend

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"sync"
	"time"

	"metiq/internal/acp"
	"metiq/internal/editoracp"
)

const (
	eventBudget      = 64
	startupDeadline  = 10 * time.Second
	approvalDeadline = 2 * time.Minute
	maxProcesses     = 16
)

type Reviewer func(context.Context, acp.ApprovalRequest) bool
type launchFunc func(context.Context, string, *os.File, *os.File) error
type cwdFunc func(string) (host, wire string, err error)

type Backend struct {
	id     string
	ctx    context.Context
	stop   context.CancelFunc
	launch launchFunc
	cwd    cwdFunc
	review Reviewer

	mu         sync.Mutex
	processes  map[string]*process
	generation uint64
}

type process struct {
	handle  acp.RuntimeHandle
	peer    *editoracp.Peer
	stop    context.CancelFunc
	done    chan struct{}
	wireID  string
	ready   bool
	oneShot bool
	retired bool
	reviews sync.WaitGroup
	turn    *turn
}
type turn struct {
	ctx       context.Context
	cancel    context.CancelFunc
	events    chan acp.RuntimeEvent
	reviewing bool
	overflow  bool
}
type pipes struct {
	io.ReadCloser
	io.WriteCloser
}

func (p pipes) Close() error { return errors.Join(p.ReadCloser.Close(), p.WriteCloser.Close()) }

func newBackend(ctx context.Context, id string, launch launchFunc, cwd cwdFunc, review Reviewer) *Backend {
	ctx, stop := context.WithCancel(ctx)
	return &Backend{id: id, ctx: ctx, stop: stop, launch: launch, cwd: cwd, review: review, processes: map[string]*process{}}
}

var _ acp.BackendRuntime = (*Backend)(nil)

func (b *Backend) EnsureSession(ctx context.Context, in acp.EnsureInput) (acp.RuntimeHandle, error) {
	if in.SessionKey == "" || len(in.Env) != 0 {
		return acp.RuntimeHandle{}, errors.New("editor backend requires a session key and does not accept environment overrides")
	}
	cwd, wireCWD, err := b.cwd(in.CWD)
	if err != nil {
		return acp.RuntimeHandle{}, err
	}
	b.mu.Lock()
	if b.ctx.Err() != nil || ctx.Err() != nil {
		b.mu.Unlock()
		return acp.RuntimeHandle{}, context.Canceled
	}
	if p := b.processes[in.SessionKey]; p != nil {
		if !p.ready || p.handle.CWD != cwd || (in.ResumeSessionID != "" && in.ResumeSessionID != p.wireID) {
			b.mu.Unlock()
			return acp.RuntimeHandle{}, errors.New("editor backend session busy or incompatible")
		}
		handle := p.handle
		b.mu.Unlock()
		if !b.HandleAlive(handle) {
			return acp.RuntimeHandle{}, errors.New("editor backend process ended")
		}
		return handle, nil
	}
	if len(b.processes) >= maxProcesses {
		b.mu.Unlock()
		return acp.RuntimeHandle{}, errors.New("editor backend process capacity reached")
	}
	b.generation++
	p, err := b.start(in.SessionKey, cwd, wireCWD, b.generation)
	if err != nil {
		b.mu.Unlock()
		return acp.RuntimeHandle{}, err
	}
	b.processes[in.SessionKey] = p
	b.mu.Unlock()

	ready := false
	defer func() {
		if !ready {
			p.stop()
			<-p.done
		}
	}()
	startup, cancel := context.WithTimeout(ctx, startupDeadline)
	defer cancel()
	stopWatch := context.AfterFunc(startup, p.stop)
	defer stopWatch()
	var init struct {
		ProtocolVersion   uint16
		AgentCapabilities struct {
			LoadSession         bool
			SessionCapabilities struct{ Resume *struct{} }
		}
	}
	if err := p.peer.Call(startup, "initialize", map[string]any{
		"protocolVersion":    editoracp.Version,
		"clientCapabilities": struct{}{},
		"clientInfo":         map[string]string{"name": "metiq", "version": "1"},
	}, &init); err != nil || init.ProtocolVersion != editoracp.Version {
		return acp.RuntimeHandle{}, errors.New("editor adapter failed ACP v1 initialization")
	}
	params := map[string]any{"cwd": wireCWD, "mcpServers": []any{}}
	canResume := init.AgentCapabilities.SessionCapabilities.Resume != nil
	canLoad := init.AgentCapabilities.LoadSession
	var wireID string
	if in.ResumeSessionID != "" {
		method := "session/load"
		if canResume {
			method = "session/resume"
		} else if !canLoad {
			return acp.RuntimeHandle{}, errors.New("editor adapter does not support session reattachment")
		}
		params["sessionId"] = in.ResumeSessionID
		if err := p.peer.Call(startup, method, params, nil); err != nil {
			return acp.RuntimeHandle{}, errors.New("editor adapter could not reattach session")
		}
		wireID = in.ResumeSessionID
	} else {
		var out struct{ SessionID string }
		if err := p.peer.Call(startup, "session/new", params, &out); err != nil || out.SessionID == "" || len(out.SessionID) > 512 {
			return acp.RuntimeHandle{}, errors.New("editor adapter failed ACP session setup")
		}
		wireID = out.SessionID
	}
	if !stopWatch() {
		return acp.RuntimeHandle{}, errors.New("editor adapter setup cancelled")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.processes[in.SessionKey] != p || ctx.Err() != nil || b.ctx.Err() != nil {
		return acp.RuntimeHandle{}, errors.New("editor adapter disconnected during setup")
	}
	p.wireID = wireID
	p.oneShot = in.Mode == acp.SessionModeOneshot
	if (canResume || canLoad) && !p.oneShot {
		p.handle.BackendSessionID = wireID
		// Manager's existing durable resume slot. No pid, generation, or local
		// handle is persisted for a peer that does not support reattachment.
		p.handle.RuntimeSessionName = wireID
	}
	p.ready = true
	ready = true
	return p.handle, nil
}

func (b *Backend) start(key, cwd, wireCWD string, generation uint64) (*process, error) {
	stdin, write, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	read, stdout, err := os.Pipe()
	if err != nil {
		_ = stdin.Close()
		_ = write.Close()
		return nil, err
	}
	ctx, cancel := context.WithCancel(b.ctx)
	peer := editoracp.NewPeer(ctx, pipes{read, write})
	p := &process{handle: acp.RuntimeHandle{SessionKey: key, Backend: b.id, CWD: cwd, LocalGeneration: generation, ExplicitSessionIdentity: true}, peer: peer, stop: cancel, done: make(chan struct{})}
	reaped := make(chan struct{})
	go func() {
		defer close(reaped)
		defer stdin.Close()
		defer stdout.Close()
		_ = b.launch(ctx, wireCWD, stdin, stdout)
	}()
	go func() {
		_ = peer.Serve(func(ctx context.Context, f editoracp.Frame) { b.handleFrame(ctx, p, f) })
		cancel()
		<-reaped
		p.reviews.Wait()
		b.mu.Lock()
		if b.processes[key] == p {
			delete(b.processes, key)
		}
		b.mu.Unlock()
		close(p.done)
	}()
	return p, nil
}

func (b *Backend) match(handle acp.RuntimeHandle) *process {
	p := b.processes[handle.SessionKey]
	if p == nil || !p.ready || handle.Backend != b.id || handle.LocalGeneration != p.handle.LocalGeneration {
		return nil
	}
	return p
}
func (b *Backend) HandleAlive(handle acp.RuntimeHandle) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	p := b.match(handle)
	if p == nil || p.retired {
		return false
	}
	select {
	case <-p.peer.Done():
		return false
	default:
		return true
	}
}

func (b *Backend) RunTurn(ctx context.Context, in acp.TurnInput) (<-chan acp.RuntimeEvent, error) {
	if in.Mode == "steer" || len(in.Attachments) != 0 || len(in.Text) > 256<<10 {
		return nil, errors.New("editor adapter supports bounded text prompts only")
	}
	b.mu.Lock()
	p := b.match(in.Handle)
	if p == nil || p.turn != nil || p.retired {
		b.mu.Unlock()
		return nil, errors.New("editor adapter session unavailable or busy")
	}
	turnCtx, cancel := context.WithCancel(ctx)
	t := &turn{ctx: turnCtx, cancel: cancel, events: make(chan acp.RuntimeEvent, eventBudget+1)}
	p.turn = t
	b.mu.Unlock()

	// A cancelled transport cannot carry late updates into another generation.
	// Kill the sandbox scope and require a new/reattached session on the next turn.
	stopWatch := context.AfterFunc(turnCtx, p.stop)
	go func() {
		var out struct{ StopReason string }
		err := p.peer.Call(turnCtx, "session/prompt", map[string]any{
			"sessionId": p.wireID, "prompt": []editoracp.Text{{Type: "text", Text: in.Text}},
		}, &out)
		stopWatch()
		b.mu.Lock()
		terminal := acp.RuntimeEvent{Kind: acp.EventDone, StopReason: out.StopReason}
		switch {
		case t.overflow:
			terminal = acp.RuntimeEvent{Kind: acp.EventError, Code: "output_overflow", Text: "editor adapter output exceeded the consumer buffer"}
		case turnCtx.Err() != nil:
			terminal = acp.RuntimeEvent{Kind: acp.EventDone, StopReason: "cancelled"}
		case err != nil:
			code := "adapter_disconnected"
			var rpcErr *editoracp.RPCError
			if errors.As(err, &rpcErr) {
				code = "adapter_prompt_failed"
			}
			terminal = acp.RuntimeEvent{Kind: acp.EventError, Code: code, Text: "editor adapter did not complete the prompt"}
		case !validStop(out.StopReason):
			terminal = acp.RuntimeEvent{Kind: acp.EventError, Code: "invalid_stop_reason", Text: "editor adapter returned an invalid stop reason"}
		}
		if t.reviewing || terminal.Kind == acp.EventError || terminal.StopReason == "cancelled" || p.oneShot {
			p.retired = true
			p.stop()
		}
		t.cancel()
		p.turn = nil
		t.events <- terminal // data can occupy only eventBudget slots
		close(t.events)
		b.mu.Unlock()
	}()
	return t.events, nil
}

func validStop(reason string) bool {
	switch reason {
	case "end_turn", "max_tokens", "max_turn_requests", "refusal", "cancelled":
		return true
	}
	return false
}

func (b *Backend) Cancel(ctx context.Context, in acp.CancelInput) error {
	b.mu.Lock()
	p := b.match(in.Handle)
	if p == nil || p.turn == nil {
		b.mu.Unlock()
		return nil
	}
	p.turn.cancel()
	p.retired = true
	p.stop()
	b.mu.Unlock()
	return await(ctx, p.done)
}

func (b *Backend) Close(ctx context.Context, in acp.CloseInput) error {
	b.mu.Lock()
	p := b.match(in.Handle)
	if p == nil {
		b.mu.Unlock()
		return nil
	}
	if p.turn != nil {
		p.turn.cancel()
	}
	p.retired = true
	p.stop()
	b.mu.Unlock()
	return await(ctx, p.done)
}

func (b *Backend) Shutdown() {
	b.mu.Lock()
	b.stop()
	active := make([]*process, 0, len(b.processes))
	for _, p := range b.processes {
		active = append(active, p)
	}
	b.mu.Unlock()
	for _, p := range active {
		<-p.done
	}
}

func await(ctx context.Context, done <-chan struct{}) error {
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (b *Backend) emit(p *process, t *turn, ev acp.RuntimeEvent) {
	if len(t.events) >= eventBudget {
		t.overflow = true
		p.stop()
		return
	}
	t.events <- ev
}

func (b *Backend) handleFrame(ctx context.Context, p *process, f editoracp.Frame) {
	switch f.Method {
	case "session/update":
		if len(f.ID) != 0 {
			_ = p.peer.Reply(f.ID, nil, &editoracp.RPCError{Code: -32600, Message: "session/update must be a notification"})
			return
		}
		b.update(p, f.Params)
	case "session/request_permission":
		if len(f.ID) != 0 {
			b.permission(ctx, p, f)
		}
	default:
		_ = p.peer.Reply(f.ID, nil, &editoracp.RPCError{Code: -32601, Message: "client capability unavailable"})
	}
}

func (b *Backend) update(p *process, raw json.RawMessage) {
	var q struct {
		SessionID string
		Update    struct {
			SessionUpdate, ToolCallID, Title, Status, Kind string
			Content                                        editoracp.Text
		}
	}
	if json.Unmarshal(raw, &q) != nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if !p.ready || p.turn == nil || q.SessionID != p.wireID {
		return
	}
	u := q.Update
	var event acp.RuntimeEvent
	switch u.SessionUpdate {
	case "agent_message_chunk", "agent_thought_chunk":
		if u.Content.Type != "text" || u.Content.Text == "" {
			return
		}
		event = acp.RuntimeEvent{Kind: acp.EventTextDelta, Stream: "output", Tag: u.SessionUpdate, Text: u.Content.Text}
		if u.SessionUpdate == "agent_thought_chunk" {
			event.Stream = "thought"
		}
	case "tool_call", "tool_call_update":
		if u.ToolCallID == "" {
			return
		}
		event = acp.RuntimeEvent{Kind: acp.EventToolCall, ToolCallID: u.ToolCallID, Title: u.Title, Text: u.Status, Tag: u.SessionUpdate}
	case "plan":
		event = acp.RuntimeEvent{Kind: acp.EventStatus, Tag: "plan"}
	default:
		return
	}
	b.emit(p, p.turn, event)
}

func denyResult(options []editoracp.PermissionOption, allowed bool) map[string]any {
	kind := "reject_once"
	if allowed {
		kind = "allow_once"
	}
	for _, option := range options {
		if option.Kind == kind && option.ID != "" {
			return map[string]any{"outcome": map[string]string{"outcome": "selected", "optionId": option.ID}}
		}
	}
	return map[string]any{"outcome": map[string]string{"outcome": "cancelled"}}
}

func (b *Backend) permission(ctx context.Context, p *process, f editoracp.Frame) {
	var q struct {
		SessionID string
		ToolCall  struct{ ToolCallID, Title, Kind string }
		Options   []editoracp.PermissionOption
	}
	err := json.Unmarshal(f.Params, &q)
	b.mu.Lock()
	t := p.turn
	if err != nil || !p.ready || t == nil || q.SessionID != p.wireID || q.ToolCall.ToolCallID == "" || t.reviewing || b.review == nil {
		b.mu.Unlock()
		_ = p.peer.Reply(f.ID, denyResult(q.Options, false), nil)
		return
	}
	t.reviewing = true
	reviewer := b.review
	request := acp.ApprovalRequest{ID: q.ToolCall.ToolCallID, Action: "editor_acp_tool", Description: q.ToolCall.Title, Risk: "high", Metadata: map[string]any{"backend": b.id, "session_key": p.handle.SessionKey, "kind": q.ToolCall.Kind}}
	eventRequest := request
	eventRequest.Metadata = nil
	b.emit(p, t, acp.RuntimeEvent{Kind: acp.EventApprovalRequest, ToolCallID: q.ToolCall.ToolCallID, ApprovalRequest: &eventRequest})
	p.reviews.Add(1)
	b.mu.Unlock()
	// Review outside the reader so cancellation, pipe failure, and independent
	// updates can be observed while the owner is waiting on a decision.
	go func() {
		defer p.reviews.Done()
		review, cancel := context.WithTimeout(t.ctx, approvalDeadline)
		stop := context.AfterFunc(ctx, cancel)
		defer stop()
		defer cancel()
		allow := review.Err() == nil && reviewer(review, request) && review.Err() == nil
		b.mu.Lock()
		current := p.turn == t && t.ctx.Err() == nil
		t.reviewing = false
		b.mu.Unlock()
		if current {
			_ = p.peer.Reply(f.ID, denyResult(q.Options, allow), nil)
		}
	}()
}
