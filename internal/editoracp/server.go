package editoracp

import (
	"context"
	"encoding/json"
	"io"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

type Session struct {
	ID        string    `json:"sessionId"`
	CWD       string    `json:"cwd"`
	UpdatedAt time.Time `json:"updatedAt"`
	Model     string    `json:"-"`
	Thinking  string    `json:"-"`
	History   []Message `json:"-"`
}

type Message struct{ Role, Text string }

type Permission struct{ ID, Title string }
type AskPermission func(context.Context, Permission) bool
type PromptFunc func(context.Context, Session, string, AskPermission) (string, error)
type Settings struct {
	DefaultModel   string
	Models         []string
	ThinkingLevels []string
}

type sessionState struct {
	Session
	owner     *Peer
	turn      context.CancelFunc
	detaching bool
}

type Server struct {
	prompt   PromptFunc
	settings Settings
	mu       sync.Mutex
	sessions map[string]*sessionState
	opens    []time.Time
}

func NewServer(prompt PromptFunc, settings Settings) *Server {
	return &Server{prompt: prompt, settings: settings, sessions: make(map[string]*sessionState)}
}

func (s *Server) Serve(ctx context.Context, stream io.ReadWriteCloser) error {
	peer := NewPeer(ctx, stream)
	var workers sync.WaitGroup
	initialized := false
	err := peer.Serve(func(ctx context.Context, f Frame) {
		if len(f.ID) == 0 && f.Method != "session/cancel" {
			return
		}
		reply := func(v any, e *RPCError) {
			if peer.Reply(f.ID, v, e) != nil {
				peer.Close()
			}
		}
		if f.Method == "initialize" {
			var q struct {
				Version uint16 `json:"protocolVersion"`
			}
			if initialized || json.Unmarshal(f.Params, &q) != nil || q.Version == 0 {
				reply(nil, invalidParams)
				return
			}
			initialized = true
			reply(map[string]any{
				"protocolVersion": Version,
				"agentInfo":       map[string]string{"name": "metiq", "title": "Metiq", "version": "1"},
				"authMethods":     []any{},
				"agentCapabilities": map[string]any{
					"sessionCapabilities": map[string]any{"list": empty, "resume": empty, "close": empty},
				},
			}, nil)
			return
		}
		if !initialized {
			reply(nil, &RPCError{-32000, "initialize first"})
			return
		}
		var q struct {
			SessionID, CWD, Cursor, ConfigID, ModeID string
			Value                                    string
			MCPServers                               []json.RawMessage
			Prompt                                   []Text
		}
		if json.Unmarshal(f.Params, &q) != nil {
			reply(nil, invalidParams)
			return
		}
		switch f.Method {
		case "session/new", "session/resume":
			if !filepath.IsAbs(q.CWD) || len(q.MCPServers) > 0 {
				reply(nil, invalidParams)
				return
			}
			v, e := s.open(peer, f.Method == "session/new", q.SessionID, filepath.Clean(q.CWD))
			reply(v, e)
		case "session/list":
			if q.Cursor != "" || (q.CWD != "" && !filepath.IsAbs(q.CWD)) {
				reply(nil, invalidParams)
				return
			}
			s.mu.Lock()
			rows := make([]Session, 0)
			for _, state := range s.sessions {
				if q.CWD == "" || state.CWD == filepath.Clean(q.CWD) {
					rows = append(rows, state.Session)
				}
			}
			s.mu.Unlock()
			sort.Slice(rows, func(i, j int) bool {
				if rows[i].UpdatedAt.Equal(rows[j].UpdatedAt) {
					return rows[i].ID < rows[j].ID
				}
				return rows[i].UpdatedAt.After(rows[j].UpdatedAt)
			})
			reply(map[string]any{"sessions": rows}, nil)
		case "session/cancel", "session/close":
			s.mu.Lock()
			state := s.sessions[q.SessionID]
			if state == nil || state.owner != peer {
				s.mu.Unlock()
				reply(nil, unknownSession)
				return
			}
			if state.turn != nil {
				state.turn()
				if f.Method == "session/close" {
					state.detaching = true
				}
			} else if f.Method == "session/close" {
				state.owner = nil
			}
			s.mu.Unlock()
			reply(empty, nil)
		case "session/set_mode", "session/set_config_option":
			s.mu.Lock()
			state := s.sessions[q.SessionID]
			if state == nil || state.owner != peer || state.detaching {
				s.mu.Unlock()
				reply(nil, unknownSession)
				return
			}
			if state.turn != nil {
				s.mu.Unlock()
				reply(nil, busy)
				return
			}
			if f.Method == "session/set_mode" {
				q.ConfigID, q.Value = "thought_level", q.ModeID
			}
			ok := s.configure(state, q.ConfigID, q.Value)
			v := s.snapshot(state, false)
			s.mu.Unlock()
			if !ok {
				reply(nil, invalidParams)
				return
			}
			if f.Method == "session/set_mode" {
				if peer.Notify("session/update", map[string]any{"sessionId": q.SessionID, "update": map[string]any{"sessionUpdate": "config_option_update", "configOptions": v["configOptions"]}}) != nil {
					peer.Close()
				}
				reply(empty, nil)
			} else {
				reply(map[string]any{"configOptions": v["configOptions"]}, nil)
			}
		case "session/prompt":
			var chunks []string
			for _, block := range q.Prompt {
				if block.Type != "text" {
					reply(nil, invalidParams)
					return
				}
				chunks = append(chunks, block.Text)
			}
			text := strings.Join(chunks, "\n")
			if len(text) > 256<<10 || strings.TrimSpace(text) == "" {
				reply(nil, invalidParams)
				return
			}
			s.mu.Lock()
			state := s.sessions[q.SessionID]
			if state == nil || state.owner != peer || state.detaching {
				s.mu.Unlock()
				reply(nil, unknownSession)
				return
			}
			if state.turn != nil {
				s.mu.Unlock()
				reply(nil, busy)
				return
			}
			turn, cancel := context.WithCancel(ctx)
			state.turn = cancel
			session := state.Session
			s.mu.Unlock()
			workers.Add(1)
			go func() {
				defer workers.Done()
				answer, err := s.prompt(turn, session, text, func(ctx context.Context, permission Permission) bool {
					return requestPermission(ctx, peer, session.ID, permission)
				})
				if err == nil && turn.Err() == nil {
					err = sendAnswer(turn, peer, session.ID, answer)
				}
				s.mu.Lock()
				cancelled := turn.Err() != nil
				cancel()
				if !cancelled && err == nil {
					state.UpdatedAt = time.Now().UTC()
					if len(answer)+len(text) <= 256<<10 {
						history := append(state.History, Message{"user", text}, Message{"assistant", answer})
						total := 0
						first := len(history)
						for first >= 2 {
							size := len(history[first-2].Text) + len(history[first-1].Text)
							if total+size > 256<<10 || len(history)-first >= 32 {
								break
							}
							first -= 2
							total += size
						}
						state.History = append([]Message(nil), history[first:]...)
					}
				}
				state.turn = nil
				if state.detaching {
					state.owner = nil
					state.detaching = false
				}
				s.mu.Unlock()
				switch {
				case cancelled:
					reply(map[string]string{"stopReason": "cancelled"}, nil)
				case err != nil:
					reply(nil, &RPCError{-32603, "daemon turn failed"})
				default:
					reply(map[string]string{"stopReason": "end_turn"}, nil)
				}
			}()
		default:
			reply(nil, &RPCError{-32601, "method not found"})
		}
	})
	workers.Wait()
	s.mu.Lock()
	for _, state := range s.sessions {
		if state.owner == peer {
			state.owner = nil
		}
	}
	s.mu.Unlock()
	return err
}

var (
	empty          = struct{}{}
	invalidParams  = &RPCError{-32602, "invalid or unsupported params"}
	unknownSession = &RPCError{-32000, "session not attached"}
	busy           = &RPCError{-32000, "session busy"}
)

func (s *Server) open(peer *Peer, create bool, id, cwd string) (any, *RPCError) {
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.sessions[id]
	if !create {
		if state == nil || state.CWD != cwd {
			return nil, unknownSession
		}
		if state.detaching || (state.owner != nil && state.owner != peer) {
			return nil, busy
		}
		if state.owner == peer {
			return s.snapshot(state, false), nil
		}
	}
	now := time.Now()
	for len(s.opens) != 0 && now.Sub(s.opens[0]) >= time.Minute {
		s.opens = s.opens[1:]
	}
	if len(s.opens) >= 10 {
		return nil, &RPCError{-32000, "session open rate exceeded"}
	}
	if create && len(s.sessions) >= 128 {
		var oldest *sessionState
		for _, candidate := range s.sessions {
			if candidate.owner == nil && (oldest == nil || candidate.UpdatedAt.Before(oldest.UpdatedAt)) {
				oldest = candidate
			}
		}
		if oldest == nil {
			return nil, &RPCError{-32000, "session capacity reached"}
		}
		delete(s.sessions, oldest.ID)
	}
	s.opens = append(s.opens, now)
	if create {
		state = &sessionState{Session: Session{ID: "editor-" + uuid.NewString(), CWD: cwd, UpdatedAt: now.UTC(), Model: s.settings.DefaultModel}}
		if len(s.settings.ThinkingLevels) > 0 {
			state.Thinking = s.settings.ThinkingLevels[0]
		}
		s.sessions[state.ID] = state
	}
	state.owner = peer
	return s.snapshot(state, create), nil
}

func (s *Server) configure(st *sessionState, key, value string) bool {
	switch key {
	case "model":
		for _, allowed := range s.settings.Models {
			if value == allowed {
				st.Model = value
				return true
			}
		}
	case "thought_level":
		for _, allowed := range s.settings.ThinkingLevels {
			if value == allowed {
				st.Thinking = value
				return true
			}
		}
	}
	return false
}

func (s *Server) snapshot(st *sessionState, created bool) map[string]any {
	out := map[string]any{}
	if created {
		out["sessionId"] = st.ID
	}
	opts := []any{}
	add := func(id, name, current string, values []string) {
		if len(values) == 0 {
			return
		}
		choices := make([]map[string]string, 0, len(values))
		for _, v := range values {
			choices = append(choices, map[string]string{"value": v, "name": v})
		}
		opts = append(opts, map[string]any{"type": "select", "id": id, "name": name, "category": id, "currentValue": current, "options": choices})
	}
	add("model", "Model", st.Model, s.settings.Models)
	add("thought_level", "Thinking", st.Thinking, s.settings.ThinkingLevels)
	if len(opts) > 0 {
		out["configOptions"] = opts
	}
	return out
}

func requestPermission(ctx context.Context, peer *Peer, sessionID string, permission Permission) bool {
	var result PermissionResult
	err := peer.Call(ctx, "session/request_permission", map[string]any{
		"sessionId": sessionID,
		"toolCall":  map[string]string{"toolCallId": permission.ID, "title": permission.Title, "kind": "execute", "status": "pending"},
		"options":   []PermissionOption{{"deny", "Deny", "reject_once"}, {"allow", "Allow once", "allow_once"}},
	}, &result)
	return err == nil && result.Outcome.Kind == "selected" && result.Outcome.ID == "allow"
}

func sendAnswer(ctx context.Context, peer *Peer, sessionID, answer string) error {
	answer = strings.ToValidUTF8(answer, "\uFFFD")
	for len(answer) > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		end := min(len(answer), 128<<10)
		if end < len(answer) {
			for answer[end]&0xc0 == 0x80 {
				end--
			}
		}
		if err := peer.Notify("session/update", map[string]any{"sessionId": sessionID, "update": map[string]any{
			"sessionUpdate": "agent_message_chunk", "content": Text{"text", answer[:end]},
		}}); err != nil {
			peer.Close()
			return err
		}
		answer = answer[end:]
	}
	return nil
}
