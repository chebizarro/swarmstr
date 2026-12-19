package sessioncoord

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"metiq/internal/store/state"
)

type CompanionExchange struct {
	Question string `json:"question"`
	Answer   string `json:"answer"`
	TS       int64  `json:"ts"`
}
type CompanionAnswerer func(context.Context, string, string, string, string, []CompanionExchange) (string, error)
type CompanionRequest struct {
	Key, AgentID, Profile, AskID, CancelAskID, Question, Selection string
	Authority                                                      func() error
}
type companionKey struct{ key, id, agent, profile string }
type companionAsk struct {
	id     string
	cancel context.CancelFunc
}
type companionThread struct {
	used      time.Time
	exchanges []CompanionExchange
	active    *companionAsk
}

var ErrCompanionBusy = errors.New("side chat is answering another question")

func (s *Service) withCompanionTarget(ctx context.Context, r CompanionRequest, actor Actor, use func(companionKey) error) error {
	if s == nil || s.store == nil {
		return fmt.Errorf("side chat is unavailable")
	}
	return s.WithSessionReadAccess(ctx, r.Key, actor, func() error {
		if r.Profile == "" || r.Authority == nil {
			return ErrForbidden
		}
		if err := r.Authority(); err != nil {
			return err
		}
		entry, ok := s.store.Get(r.Key)
		if !ok || entry.SessionID == "" {
			return state.ErrNotFound
		}
		doc, err := s.repo.GetSession(ctx, r.Key)
		if err != nil {
			return err
		}
		deleted, _ := doc.Meta["deleted"].(bool)
		private, _ := doc.Meta["incognito"].(bool)
		if deleted || private {
			return state.ErrNotFound
		}
		same, err := s.store.WithSessionID(r.Key, entry.SessionID, func(e state.SessionEntry) error {
			agent := strings.TrimSpace(e.AgentID)
			if agent == "" {
				agent = "main"
			}
			if r.AgentID != "" && agent != r.AgentID {
				return state.ErrNotFound
			}
			return use(companionKey{key: r.Key, id: e.SessionID, agent: agent, profile: r.Profile})
		})
		if !same && err == nil {
			return state.ErrNotFound
		}
		return err
	})
}

func (s *Service) CompanionState(ctx context.Context, r CompanionRequest, actor Actor) ([]CompanionExchange, error) {
	out := []CompanionExchange{}
	err := s.withCompanionTarget(ctx, r, actor, func(key companionKey) error {
		if t := s.companions[key]; t != nil && (t.active != nil || s.now().Sub(t.used) < 2*time.Hour) {
			t.used = s.now()
			out = append(out, t.exchanges...)
		}
		return nil
	})
	return out, err
}

func (s *Service) CompanionReset(ctx context.Context, r CompanionRequest, actor Actor) error {
	return s.withCompanionTarget(ctx, r, actor, func(key companionKey) error {
		t := s.companions[key]
		if r.CancelAskID != "" {
			if t == nil || t.active == nil || t.active.id != r.CancelAskID {
				return fmt.Errorf("side chat question is not running")
			}
			t.active.cancel()
			return nil
		}
		if t != nil && t.active != nil {
			t.active.cancel()
		}
		delete(s.companions, key)
		return nil
	})
}

func (s *Service) CompanionAsk(ctx context.Context, r CompanionRequest, actor Actor, provider CompanionAnswerer) (CompanionExchange, error) {
	if provider == nil {
		return CompanionExchange{}, fmt.Errorf("side chat is unavailable")
	}
	runCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	run := &companionAsk{id: r.AskID, cancel: cancel}
	var key companionKey
	var prior []CompanionExchange
	if err := s.withCompanionTarget(ctx, r, actor, func(target companionKey) error {
		key = target
		now := s.now()
		for k, t := range s.companions {
			if t.active != nil {
				continue
			}
			if now.Sub(t.used) >= 2*time.Hour {
				delete(s.companions, k)
			}
		}
		t := s.companions[key]
		if t != nil && t.active != nil {
			return ErrCompanionBusy
		}
		if s.activeCompanionCalls >= 6 || (t == nil && len(s.companions) >= 128) {
			return fmt.Errorf("side chat is at capacity")
		}
		if t == nil {
			if s.companions == nil {
				s.companions = make(map[companionKey]*companionThread)
			}
			t = &companionThread{}
			s.companions[key] = t
		}
		s.activeCompanionCalls++
		t.used, t.active = now, run
		prior = slices.Clone(t.exchanges)
		return nil
	}); err != nil {
		return CompanionExchange{}, err
	}
	defer func() {
		s.mu.Lock()
		s.activeCompanionCalls--
		if t := s.companions[key]; t != nil && t.active == run {
			t.active = nil
		}
		s.mu.Unlock()
	}()
	answer, err := provider(runCtx, key.id, key.agent, r.Question, r.Selection, prior)
	if err != nil {
		if runCtx.Err() != nil {
			return CompanionExchange{}, fmt.Errorf("side chat was stopped")
		}
		return CompanionExchange{}, fmt.Errorf("side chat could not answer right now")
	}
	answer = strings.TrimSpace(answer)
	if answer == "" {
		return CompanionExchange{}, fmt.Errorf("side chat returned an empty answer")
	}
	// Cap stored conversation data independently of the model.
	if len(answer) > 8192 {
		answer = answer[:8192]
		for !utf8.ValidString(answer) {
			answer = answer[:len(answer)-1]
		}
	}
	var exchange CompanionExchange
	err = s.withCompanionTarget(runCtx, r, actor, func(current companionKey) error {
		t := s.companions[key]
		if current != key || t == nil || t.active != run || runCtx.Err() != nil {
			return state.ErrNotFound
		}
		exchange = CompanionExchange{Question: r.Question, Answer: answer, TS: s.now().UnixMilli()}
		t.exchanges = append(t.exchanges, exchange)
		if len(t.exchanges) > 24 {
			t.exchanges = slices.Clone(t.exchanges[len(t.exchanges)-24:])
		}
		t.used = s.now()
		return nil
	})
	return exchange, err
}
