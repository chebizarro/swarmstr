package ws

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"github.com/google/uuid"
	"metiq/internal/gateway/methods"
	"metiq/internal/gateway/protocol"
)

const (
	EventOperatorInputRequested = "operator.input.requested"
	EventOperatorInputResolved  = "operator.input.resolved"
)

type OperatorInput struct {
	ID          string          `json:"id"`
	Kind        string          `json:"kind"`
	SessionKey  string          `json:"sessionKey,omitempty"`
	RunID       string          `json:"runId,omitempty"`
	Server      string          `json:"server,omitempty"`
	Tool        string          `json:"tool,omitempty"`
	Mode        string          `json:"mode,omitempty"`
	URL         string          `json:"url,omitempty"`
	Schema      json.RawMessage `json:"schema,omitempty"`
	Message     string          `json:"message"`
	Target      string          `json:"target,omitempty"`
	Operation   string          `json:"operation,omitempty"`
	Digest      string          `json:"digest,omitempty"`
	ExpiresAtMs int64           `json:"expiresAtMs"`
}

type OperatorInputAnswer struct {
	ID      string         `json:"id"`
	Action  string         `json:"action"`
	Content map[string]any `json:"content,omitempty"`
}

type inputBroker struct {
	mu      sync.Mutex
	pending map[string]*pendingInput
}

type pendingInput struct {
	prompt   OperatorInput
	owner    ControlPrincipal
	conn     string
	ctx      context.Context
	answer   chan OperatorInputAnswer
	finished bool
	validate func(OperatorInputAnswer) bool
}

func inputPrincipal(p ControlPrincipal) bool {
	return p.Authenticated && p.Role == "operator" && p.DeviceCredentialID != "" &&
		scopeAllowed(protocol.MethodScopeOperatorApprovals, p.Scopes)
}

func sameInputDevice(a, b ControlPrincipal) bool {
	return inputPrincipal(a) && a.Subject == b.Subject && a.PubKey == b.PubKey && a.DeviceCredentialID == b.DeviceCredentialID
}

func attendedInputMethod(method string) bool {
	switch method {
	case methods.MethodSkillsInstall, methods.MethodSkillsLibrarySave, methods.MethodSkillsLibraryImport, methods.MethodSkillsLibraryUpload:
		return true
	}
	return false
}

// OperatorInputOwner captures only the verified gateway identity of the turn
// initiator. It does not carry the connection's cancellation into a managed run.
type OperatorInputOwner struct {
	runtime   *Runtime
	principal ControlPrincipal
	conn      string
}

func CaptureOperatorInputOwner(ctx context.Context) *OperatorInputOwner {
	r := RuntimeFromContext(ctx)
	conn, ok := ConnectionIDFromContext(ctx)
	p, _ := PrincipalFromContext(ctx)
	if !ok || r == nil || !inputPrincipal(p) {
		return nil
	}
	return &OperatorInputOwner{r, p, conn}
}

func (o *OperatorInputOwner) Subject() string { return o.principal.DeviceCredentialID }

// recipient prefers the original connection. Only a single opted-in connection
// of the same device may resume after that connection has gone away.
func (o *OperatorInputOwner) recipient() string {
	r := o.runtime
	r.mu.RLock()
	defer r.mu.RUnlock()
	if c := r.clients[o.conn]; c != nil {
		if c.attendedInput.Load() && sameInputDevice(c.principal, o.principal) {
			return c.id
		}
		return ""
	}
	var conn string
	for _, c := range r.clients {
		if c.attendedInput.Load() && sameInputDevice(c.principal, o.principal) {
			if conn != "" {
				return ""
			}
			conn = c.id
		}
	}
	return conn
}

func (o *OperatorInputOwner) Ask(ctx context.Context, prompt OperatorInput, validate func(OperatorInputAnswer) bool) OperatorInputAnswer {
	if ctx.Err() != nil {
		return OperatorInputAnswer{Action: "cancel"}
	}
	if o == nil {
		return OperatorInputAnswer{Action: "decline"}
	}
	r := o.runtime
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	deadline, _ := ctx.Deadline()
	prompt.ID, prompt.ExpiresAtMs = uuid.NewString(), deadline.UnixMilli()
	p := &pendingInput{prompt: prompt, owner: o.principal, ctx: ctx, answer: make(chan OperatorInputAnswer, 1), validate: validate}
	r.inputs.mu.Lock()
	p.conn = o.recipient()
	if p.conn == "" || len(r.inputs.pending) >= 64 {
		r.inputs.mu.Unlock()
		return OperatorInputAnswer{Action: "decline"}
	}
	if r.inputs.pending == nil {
		r.inputs.pending = make(map[string]*pendingInput)
	}
	r.inputs.pending[prompt.ID] = p
	if !r.EmitToConnection(p.conn, EventOperatorInputRequested, prompt) {
		delete(r.inputs.pending, prompt.ID)
		r.inputs.mu.Unlock()
		return OperatorInputAnswer{Action: "decline"}
	}
	r.inputs.mu.Unlock()
	answer := OperatorInputAnswer{Action: "cancel"}
	select {
	case answer = <-p.answer:
	case <-ctx.Done():
	}
	r.inputs.mu.Lock()
	delete(r.inputs.pending, prompt.ID)
	conn := p.conn
	r.inputs.mu.Unlock()
	if ctx.Err() != nil {
		answer.Action, answer.Content = "cancel", nil
	}
	r.EmitToConnection(conn, EventOperatorInputResolved, OperatorInputAnswer{ID: prompt.ID, Action: answer.Action})
	return answer
}

func (r *Runtime) handleOperatorInput(c *client, req protocol.RequestFrame) (any, *protocol.ErrorShape) {
	invalid := func(message string) (any, *protocol.ErrorShape) {
		return nil, protocol.NewError(protocol.ErrorCodeInvalidRequest, message, nil)
	}
	if !inputPrincipal(c.principal) {
		return invalid("attended input requires a paired operator with operator.approvals")
	}
	r.inputs.mu.Lock()
	defer r.inputs.mu.Unlock()
	switch req.Method {
	case methods.MethodOperatorInputList:
		if err := decodeStrict(req.Params, &struct{}{}); err != nil {
			return invalid("invalid input list params")
		}
		c.attendedInput.Store(true)
		pending := []OperatorInput{}
		for _, p := range r.inputs.pending {
			if p.finished || p.ctx.Err() != nil || !sameInputDevice(c.principal, p.owner) {
				continue
			}
			if p.conn != c.id && r.IsConnectionActive(p.conn) {
				continue
			}
			p.conn = c.id
			pending = append(pending, p.prompt)
		}
		return map[string]any{"pending": pending}, nil
	default:
		var answer OperatorInputAnswer
		if len(req.Params) > 17<<10 || decodeStrict(req.Params, &answer) != nil {
			return invalid("invalid input answer")
		}
		p := r.inputs.pending[answer.ID]
		if p == nil || p.finished || p.ctx.Err() != nil || p.conn != c.id || !sameInputDevice(c.principal, p.owner) {
			return invalid("no pending input for this connection")
		}
		switch answer.Action {
		case "decline", "cancel":
			if answer.Content != nil {
				return invalid("content is only allowed on form acceptance")
			}
		case "accept":
			if !p.validate(answer) {
				return invalid("invalid acceptance for this request")
			}
		default:
			return invalid("unknown input action")
		}
		p.finished = true
		p.answer <- answer
		return map[string]any{"ok": true}, nil
	}
}
