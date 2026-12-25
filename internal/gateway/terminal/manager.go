// Package terminal implements WS-native PTY terminal sessions for the
// gateway. A session is owned by exactly one WebSocket connection: output is
// streamed only to that connection as terminal.data events and lifecycle end
// is reported as a terminal.exit event. All terminal methods are
// operator.admin (enforced by the method descriptor table); this package adds
// the per-connection ownership and lifecycle bookkeeping on top.
package terminal

import (
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf16"

	"github.com/creack/pty"
)

const (
	// EventData carries one raw output chunk from a PTY session.
	EventData = "terminal.data"
	// EventExit reports session end-of-life; the session id is invalid after.
	EventExit = "terminal.exit"

	// DefaultMaxSessions bounds concurrently open PTY sessions.
	DefaultMaxSessions = 12
	// DefaultBufferLimit bounds the retained replay ring buffer per session.
	DefaultBufferLimit = 256 * 1024
	// readChunkSize is the PTY read buffer size.
	readChunkSize = 16 * 1024

	minDimension = 1
	maxDimension = 2000
)

// DataEvent is the payload for terminal.data. Seq is the cumulative UTF-16
// code-unit end offset of Data within the session output stream, mirroring
// the OpenClaw wire contract so clients can reconcile replay buffers.
type DataEvent struct {
	SessionID string `json:"sessionId"`
	Seq       int64  `json:"seq"`
	Data      string `json:"data"`
}

// EncodingBase64 opts into a byte-exact stream instead of the legacy UTF-16 sequence.
const EncodingBase64 = "base64"

// Base64DataEvent.Offset is the exclusive byte offset after DataBase64.
type Base64DataEvent struct {
	SessionID  string `json:"sessionId"`
	Offset     int64  `json:"offset"`
	DataBase64 string `json:"dataBase64"`
}

// ExitEvent is the payload for terminal.exit.
type ExitEvent struct {
	SessionID string `json:"sessionId"`
	ExitCode  *int   `json:"exitCode,omitempty"`
	Signal    *int   `json:"signal,omitempty"`
	Reason    string `json:"reason,omitempty"`
	Error     string `json:"error,omitempty"`
}

// Exit reasons mirror the OpenClaw terminal.exit contract.
const (
	ExitReasonProcessExit  = "process_exit"
	ExitReasonClosed       = "closed"
	ExitReasonDisconnected = "disconnected"
	// ExitReasonDetached reports that another admin connection attached the
	// session away; the session is still alive server-side, but no longer
	// streams to this connection.
	ExitReasonDetached = "detached"
	ExitReasonError    = "error"
)

// Emitter delivers one event to one gateway connection. Implementations must
// be safe for concurrent use and non-blocking (queue or drop).
type Emitter interface {
	EmitTo(connID string, event string, payload any) bool
}

// OpenRequest describes one PTY session to spawn.
type OpenRequest struct {
	ConnID             string
	AgentID            string
	Shell              string
	Args               []string
	Cwd                string
	Env                []string
	Encoding           string
	DetachOnDisconnect bool
	IsolatedEnv        bool // Do not inherit daemon credentials for a managed launch plan.
	Cols               int
	Rows               int
}

// OpenResult reports the facts a client renders in its terminal header.
type OpenResult struct {
	SessionID string `json:"sessionId"`
	AgentID   string `json:"agentId"`
	Shell     string `json:"shell"`
	Cwd       string `json:"cwd"`
	Confined  bool   `json:"confined"`
}

// SessionInfo is one attachable session as reported by list.
type SessionInfo struct {
	SessionID string `json:"sessionId"`
	AgentID   string `json:"agentId"`
	Shell     string `json:"shell"`
	Cwd       string `json:"cwd"`
	Confined  bool   `json:"confined"`
	Attached  bool   `json:"attached"`
	// Owner is "conn" while attached and "detached" without an owner.
	Owner       string `json:"owner"`
	CreatedAtMs int64  `json:"createdAtMs"`
}

// AttachResult mirrors OpenResult plus the replay ring buffer so a client can
// catch up before live terminal.data resumes.
type AttachResult struct {
	SessionID string `json:"sessionId"`
	AgentID   string `json:"agentId"`
	Shell     string `json:"shell"`
	Cwd       string `json:"cwd"`
	// Buffer is recent raw output from the bounded ring buffer. Not a true
	// screen snapshot: after truncation it can start mid-escape-sequence;
	// emulators recover on the next full repaint.
	Buffer string `json:"buffer"`
	// Seq is the cumulative UTF-16 offset at the end of Buffer, so clients can
	// reconcile the replay against subsequent terminal.data events.
	Seq          int64  `json:"seq"`
	BufferBase64 string `json:"-"`
	Offset       int64  `json:"-"`
}

// Options configures a Manager.
type Options struct {
	Emitter     Emitter
	MaxSessions int
	BufferLimit int
	// NewID overrides session id generation (tests). Nil uses a random id.
	NewID func() string
	// Now overrides the clock (tests).
	Now func() time.Time
}

// Manager owns every live PTY session for one gateway process.
type Manager struct {
	mu       sync.Mutex
	opts     Options
	sessions map[string]*session
	closed   bool
}

type session struct {
	id                 string
	agentID            string
	shell              string
	cwd                string
	connID             string
	createdAt          time.Time
	encoding           string
	detachOnDisconnect bool

	mu     sync.Mutex
	ptmx   *os.File
	cmd    *exec.Cmd
	buffer []byte
	seq    int64
	offset int64
	done   bool
}

// ErrLimit reports that the session cap is reached; callers map it to an
// invalid-request error rather than an availability failure.
var ErrLimit = errors.New("terminal session limit reached")

// NewManager returns a Manager that emits through opts.Emitter.
func NewManager(opts Options) *Manager {
	if opts.MaxSessions <= 0 {
		opts.MaxSessions = DefaultMaxSessions
	}
	if opts.BufferLimit <= 0 {
		opts.BufferLimit = DefaultBufferLimit
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	return &Manager{opts: opts, sessions: map[string]*session{}}
}

func clampDimension(v int) int {
	if v < minDimension {
		return minDimension
	}
	if v > maxDimension {
		return maxDimension
	}
	return v
}

// Open spawns one PTY-backed shell session bound to req.ConnID.
func (m *Manager) Open(req OpenRequest) (OpenResult, error) {
	if strings.TrimSpace(req.ConnID) == "" {
		return OpenResult{}, errors.New("terminal requires an authenticated connection")
	}
	if req.Encoding != "" && req.Encoding != EncodingBase64 {
		return OpenResult{}, errors.New("unsupported terminal encoding")
	}
	shell := strings.TrimSpace(req.Shell)
	if shell == "" {
		shell = defaultShell()
	}
	cwd := strings.TrimSpace(req.Cwd)
	if cwd == "" {
		cwd = os.Getenv("HOME")
	}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return OpenResult{}, errors.New("terminal manager is shut down")
	}
	if len(m.sessions) >= m.opts.MaxSessions {
		m.mu.Unlock()
		return OpenResult{}, fmt.Errorf("%w (max %d)", ErrLimit, m.opts.MaxSessions)
	}
	id := ""
	if m.opts.NewID != nil {
		id = m.opts.NewID()
	}
	if id == "" {
		id = randomSessionID()
	}
	if _, exists := m.sessions[id]; exists {
		m.mu.Unlock()
		return OpenResult{}, fmt.Errorf("terminal session id collision: %s", id)
	}
	// Reserve the slot before the (slow) spawn so a burst of opens cannot
	// overshoot MaxSessions.
	s := &session{
		id:                 id,
		agentID:            strings.TrimSpace(req.AgentID),
		shell:              shell,
		cwd:                cwd,
		connID:             req.ConnID,
		createdAt:          m.opts.Now(),
		encoding:           req.Encoding,
		detachOnDisconnect: req.DetachOnDisconnect,
	}
	m.sessions[id] = s
	m.mu.Unlock()

	cmd := exec.Command(shell, req.Args...)
	cmd.Dir = cwd
	cmd.Env = terminalEnv(req.Env)
	if req.IsolatedEnv {
		cmd.Env = append([]string{"TERM=xterm-256color", "COLORTERM=truecolor"}, req.Env...)
	}
	winsize := &pty.Winsize{
		Cols: uint16(clampDimension(req.Cols)),
		Rows: uint16(clampDimension(req.Rows)),
	}
	ptmx, err := pty.StartWithSize(cmd, winsize)
	if err != nil {
		m.mu.Lock()
		delete(m.sessions, id)
		m.mu.Unlock()
		return OpenResult{}, fmt.Errorf("terminal spawn failed: %w", err)
	}
	s.mu.Lock()
	if s.done {
		s.mu.Unlock()
		_ = ptmx.Close()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return OpenResult{}, fmt.Errorf("terminal connection closed during spawn")
	}
	s.ptmx = ptmx
	s.cmd = cmd
	s.mu.Unlock()

	go m.pump(s)

	return OpenResult{
		SessionID: id,
		AgentID:   s.agentID,
		Shell:     shell,
		Cwd:       cwd,
		Confined:  false,
	}, nil
}

// pump streams PTY output to the owning connection until process exit.
func (m *Manager) pump(s *session) {
	buf := make([]byte, readChunkSize)
	for {
		s.mu.Lock()
		ptmx := s.ptmx
		s.mu.Unlock()
		if ptmx == nil {
			return
		}
		n, err := ptmx.Read(buf)
		if n > 0 {
			m.appendOutput(s, buf[:n])
		}
		if err != nil {
			// PTY read errors mark process end on both Linux (EIO) and macOS.
			m.finish(s, ExitReasonProcessExit, "", "")
			return
		}
	}
}

func (m *Manager) appendOutput(s *session, raw []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.done {
		return
	}
	s.buffer = append(s.buffer, raw...)
	if over := len(s.buffer) - m.opts.BufferLimit; over > 0 {
		s.buffer = s.buffer[over:]
	}
	chunk := string(raw)
	s.seq += utf16Len(chunk)
	s.offset += int64(len(raw))
	if s.connID == "" || m.opts.Emitter == nil {
		return
	}
	var payload any = DataEvent{SessionID: s.id, Seq: s.seq, Data: chunk}
	if s.encoding == EncodingBase64 {
		payload = Base64DataEvent{SessionID: s.id, Offset: s.offset, DataBase64: base64.StdEncoding.EncodeToString(raw)}
	}
	// The emitter is non-blocking. Queue under the ownership lock so a
	// takeover cannot race output destined for the previous owner.
	m.opts.Emitter.EmitTo(s.connID, EventData, payload)
}

// finish reaps the process, emits terminal.exit once, and forgets the session.
// If an owner is supplied, check it atomically with the lifecycle transition.
func (m *Manager) finish(s *session, reason, errText, owner string) bool {
	s.mu.Lock()
	if s.done || (owner != "" && s.connID != owner && !(reason == ExitReasonClosed && s.connID == "")) {
		s.mu.Unlock()
		return false
	}
	if reason == ExitReasonDisconnected && s.detachOnDisconnect {
		s.connID = ""
		s.mu.Unlock()
		return true
	}
	s.done = true
	ptmx := s.ptmx
	cmd := s.cmd
	connID := s.connID
	s.mu.Unlock()

	if ptmx != nil {
		_ = ptmx.Close()
	}
	var exitCode, signalNum *int
	if cmd != nil && cmd.Process != nil {
		if reason != ExitReasonProcessExit {
			_ = cmd.Process.Kill()
		}
		err := cmd.Wait()
		if state := cmd.ProcessState; state != nil {
			if code := state.ExitCode(); code >= 0 {
				exitCode = &code
			} else if ws, ok := sysWaitStatus(state); ok && ws.Signaled() {
				sig := int(ws.Signal())
				signalNum = &sig
			}
		}
		_ = err
	}

	m.mu.Lock()
	delete(m.sessions, s.id)
	m.mu.Unlock()

	if connID != "" && m.opts.Emitter != nil {
		payload := ExitEvent{SessionID: s.id, ExitCode: exitCode, Signal: signalNum, Reason: reason}
		if errText != "" {
			payload.Error = errText
		}
		m.opts.Emitter.EmitTo(connID, EventExit, payload)
	}
	return true
}

// Write forwards client keystrokes to the session stdin. It reports false for
// unknown sessions or callers that do not own the session.
func (m *Manager) Write(connID, sessionID, data string) bool {
	s := m.lookup(sessionID)
	if s == nil {
		return false
	}
	s.mu.Lock()
	ptmx := s.ptmx
	done := s.done || connID == "" || s.connID != connID
	s.mu.Unlock()
	if done || ptmx == nil {
		return false
	}
	_, err := ptmx.WriteString(data)
	return err == nil
}

// Resize adjusts the PTY grid.
func (m *Manager) Resize(connID, sessionID string, cols, rows int) bool {
	s := m.lookup(sessionID)
	if s == nil {
		return false
	}
	s.mu.Lock()
	ptmx := s.ptmx
	done := s.done || connID == "" || s.connID != connID
	s.mu.Unlock()
	if done || ptmx == nil {
		return false
	}
	err := pty.Setsize(ptmx, &pty.Winsize{
		Cols: uint16(clampDimension(cols)),
		Rows: uint16(clampDimension(rows)),
	})
	return err == nil
}

// Close tears down one owned session and kills its process tree.
func (m *Manager) Close(connID, sessionID string) bool {
	s := m.lookup(sessionID)
	return connID != "" && s != nil && m.finish(s, ExitReasonClosed, "", connID)
}

// DropConnection tears down every session owned by connID (socket closed).
func (m *Manager) DropConnection(connID string) {
	if connID == "" {
		return
	}
	m.mu.Lock()
	all := make([]*session, 0, len(m.sessions))
	for _, s := range m.sessions {
		all = append(all, s)
	}
	m.mu.Unlock()
	for _, s := range all {
		m.finish(s, ExitReasonDisconnected, "", connID)
	}
}

// Shutdown closes every session and refuses further opens.
func (m *Manager) Shutdown() {
	m.mu.Lock()
	m.closed = true
	all := make([]*session, 0, len(m.sessions))
	for _, s := range m.sessions {
		all = append(all, s)
	}
	m.mu.Unlock()
	for _, s := range all {
		m.finish(s, ExitReasonClosed, "", "")
	}
}

// List reports every live session, oldest first. The terminal surface is
// operator.admin, so cross-connection visibility adds no privilege.
func (m *Manager) List() []SessionInfo {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]SessionInfo, 0, len(m.sessions))
	for _, s := range m.sessions {
		s.mu.Lock()
		if s.done {
			s.mu.Unlock()
			continue
		}
		owner := "conn"
		if s.connID == "" {
			owner = "detached"
		}
		out = append(out, SessionInfo{
			SessionID:   s.id,
			AgentID:     s.agentID,
			Shell:       s.shell,
			Cwd:         s.cwd,
			Confined:    false,
			Attached:    s.connID != "",
			Owner:       owner,
			CreatedAtMs: s.createdAt.UnixMilli(),
		})
		s.mu.Unlock()
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAtMs != out[j].CreatedAtMs {
			return out[i].CreatedAtMs < out[j].CreatedAtMs
		}
		return out[i].SessionID < out[j].SessionID
	})
	return out
}

// Attach transfers ownership of one live session to connID and returns a
// replay snapshot of the ring buffer. Metiq sessions are connection-owned, so
// attach is always take-over (mirroring OpenClaw's conn-owned semantics): the
// previous owner receives terminal.exit with reason "detached" and stops
// receiving terminal.data, while the session stays alive server-side.
func (m *Manager) Attach(connID, sessionID string) (AttachResult, bool) {
	return m.AttachEncoded(connID, sessionID, "")
}

func (m *Manager) AttachEncoded(connID, sessionID, encoding string) (AttachResult, bool) {
	if strings.TrimSpace(connID) == "" || (encoding != "" && encoding != EncodingBase64) {
		return AttachResult{}, false
	}
	m.mu.Lock()
	s := m.sessions[sessionID]
	m.mu.Unlock()
	if s == nil {
		return AttachResult{}, false
	}
	s.mu.Lock()
	if s.done {
		s.mu.Unlock()
		return AttachResult{}, false
	}
	prevConnID := s.connID
	s.connID = connID
	s.encoding = encoding
	// Snapshot buffer and seq under the same lock as the ownership swap so the
	// replay boundary is exact: chunks emitted before the swap went to the old
	// owner, chunks after it go to the new owner with seq > result.Seq.
	result := AttachResult{
		SessionID: s.id,
		AgentID:   s.agentID,
		Shell:     s.shell,
		Cwd:       s.cwd,
	}
	if encoding == EncodingBase64 {
		result.BufferBase64 = base64.StdEncoding.EncodeToString(s.buffer)
		result.Offset = s.offset
	} else {
		result.Buffer = string(s.buffer)
		result.Seq = s.seq
	}
	defer s.mu.Unlock()
	if prevConnID != "" && prevConnID != connID && m.opts.Emitter != nil {
		m.opts.Emitter.EmitTo(prevConnID, EventExit, ExitEvent{SessionID: s.id, Reason: ExitReasonDetached})
	}
	return result, true
}

// Snapshot returns the raw buffered output for one live session without
// changing ownership. All admin connections may read it: the terminal surface
// is operator.admin, so cross-connection visibility adds no privilege.
func (m *Manager) Snapshot(sessionID string) (string, bool) {
	m.mu.Lock()
	s := m.sessions[sessionID]
	m.mu.Unlock()
	if s == nil {
		return "", false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.done {
		return "", false
	}
	return string(s.buffer), true
}

// SessionCwd reports the working directory of one owned session; uploads are
// staged there. It reports false for unknown sessions or callers that do not
// own the session.
func (m *Manager) SessionCwd(connID, sessionID string) (string, bool) {
	s := m.lookup(sessionID)
	if s == nil {
		return "", false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.done || connID == "" || s.connID != connID {
		return "", false
	}
	return s.cwd, true
}

// Count reports the number of live sessions.
func (m *Manager) Count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.sessions)
}

func (m *Manager) lookup(sessionID string) *session {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.sessions[sessionID]
}

func utf16Len(s string) int64 {
	var n int64
	for _, r := range s {
		n += int64(len(utf16.Encode([]rune{r})))
	}
	return n
}

func terminalEnv(extra []string) []string {
	env := append([]string{}, os.Environ()...)
	env = append(env, "TERM=xterm-256color", "COLORTERM=truecolor")
	return append(env, extra...)
}

func defaultShell() string {
	if sh := strings.TrimSpace(os.Getenv("SHELL")); sh != "" {
		return sh
	}
	return "/bin/sh"
}
