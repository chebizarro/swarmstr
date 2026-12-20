package sessioncoord

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"metiq/internal/store/state"
)

const EventSessionReaction = "session.reaction"

type ReactionSummary struct {
	Emoji      string             `json:"emoji"`
	Count      int                `json:"count"`
	Identities []ReactionIdentity `json:"identities"`
}

type ReactionIdentity struct {
	ID string `json:"id"`
}

type ReactionEvent struct {
	SessionKey string            `json:"sessionKey"`
	SessionID  string            `json:"sessionId"`
	AgentID    string            `json:"agentId"`
	MessageID  string            `json:"messageId"`
	Emoji      string            `json:"emoji"`
	Action     string            `json:"action"`
	Actor      Identity          `json:"actor"`
	Reactions  []ReactionSummary `json:"reactions"`
}

func (e ReactionEvent) SessionMessageKey() string { return e.SessionKey }

type ReactionRequest struct {
	Key, AgentID, MessageID, Emoji string
	Remove                         bool
}

func projectReactions(emojis map[string][]string) []ReactionSummary {
	out := make([]ReactionSummary, 0, len(emojis))
	for emoji, actors := range emojis {
		ids := make([]ReactionIdentity, 0, len(actors))
		for _, actor := range actors {
			ids = append(ids, ReactionIdentity{ID: actor})
		}
		out = append(out, ReactionSummary{Emoji: emoji, Count: len(ids), Identities: ids})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Emoji < out[j].Emoji })
	return out
}

// Reactions serializes authorization, message membership and durable changes
// against sharing edits and physical-session rollover.
func (s *Service) Reactions(ctx context.Context, tx *state.TranscriptRepository, req ReactionRequest, actor Actor) (any, error) {
	if s == nil || s.repo == nil || s.store == nil || tx == nil {
		return nil, fmt.Errorf("session reactions unavailable")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	doc, err := s.repo.GetSession(ctx, req.Key)
	if err != nil {
		return nil, err
	}
	deleted, _ := doc.Meta["deleted"].(bool)
	if deleted {
		return nil, state.ErrNotFound
	}
	sharing, err := s.sharingDocLocked(ctx, req.Key)
	if err != nil {
		return nil, err
	}
	role, vis := s.resolveRoleLocked(ctx, req.Key, sharing, actor), normalizeVisibility(sharing.Visibility)
	if vis == VisibilityDraft && !canManageSharing(role) {
		return nil, state.ErrNotFound
	}
	write := req.MessageID != ""
	if write && (strings.TrimSpace(actor.Subject) == "" || !canMutateSession(role, vis)) {
		return nil, ErrForbidden
	}
	entry, ok := s.store.Get(req.Key)
	if !ok || entry.SessionID == "" {
		return nil, state.ErrNotFound
	}
	var result any
	var event *ReactionEvent
	current, err := s.store.WithSessionID(req.Key, entry.SessionID, func(current state.SessionEntry) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		agent := current.AgentID
		if agent == "" {
			agent = "main"
		}
		if req.AgentID != "" && agent != req.AgentID {
			return state.ErrNotFound
		}
		id := current.SessionID
		var entries []state.TranscriptEntryDoc
		var err error
		if current.TranscriptGraphVersion > 0 {
			entries, err = tx.ListSessionPath(ctx, id, current.ActiveTranscriptLeafID)
		} else {
			entries, err = tx.ListSessionAllBranches(ctx, id)
		}
		if err != nil {
			return err
		}
		visible := make(map[string]bool)
		for _, e := range entries {
			if e.Role == "user" || e.Role == "assistant" {
				visible[e.EntryID] = true
			}
		}
		if write && !visible[req.MessageID] {
			return fmt.Errorf("invalid request: unknown message")
		}
		ledger, err := s.repo.GetSessionReactions(ctx, req.Key, id)
		if err != nil && !errors.Is(err, state.ErrNotFound) {
			return err
		}
		if ledger == nil {
			ledger = make(state.SessionReactionsDoc)
		}
		if !write {
			reactions := make(map[string][]ReactionSummary)
			for msg, emojis := range ledger {
				if visible[msg] {
					reactions[msg] = projectReactions(emojis)
				}
			}
			result = map[string]any{"sessionId": id, "reactions": reactions}
			return nil
		}
		emojis := ledger[req.MessageID]
		if emojis == nil {
			emojis = make(map[string][]string)
		}
		actors := emojis[req.Emoji]
		i := slices.Index(actors, actor.Subject)
		changed := (i >= 0) == req.Remove
		reason := "reaction already in that state"
		if changed {
			action := "added"
			if req.Remove {
				actors = slices.Delete(actors, i, i+1)
				action = "removed"
			} else {
				total := 0
				for _, existing := range ledger {
					for _, identities := range existing {
						total += len(identities)
					}
				}
				if total >= 512 || (ledger[req.MessageID] == nil && len(ledger) >= 2000) || (len(actors) == 0 && len(emojis) >= 32) || len(actors) >= 128 {
					return fmt.Errorf("invalid request: reaction limit reached")
				}
				actors = append(actors, actor.Subject)
			}
			if len(actors) == 0 {
				delete(emojis, req.Emoji)
			} else {
				emojis[req.Emoji] = actors
			}
			if len(emojis) == 0 {
				delete(ledger, req.MessageID)
			} else {
				ledger[req.MessageID] = emojis
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := s.repo.PutSessionReactions(ctx, req.Key, id, ledger); err != nil {
				return err
			}
			reason = "native transcript has no authorized reaction transport binding"
			event = &ReactionEvent{SessionKey: req.Key, SessionID: id, AgentID: agent, MessageID: req.MessageID, Emoji: req.Emoji, Action: action, Actor: actor.Identity(), Reactions: projectReactions(emojis)}
		}
		result = map[string]any{"messageId": req.MessageID, "reactions": projectReactions(emojis), "mirror": map[string]string{"status": "skipped", "reason": reason}}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if !current {
		return nil, state.ErrNotFound
	}
	if event != nil {
		s.emitLocked(EventSessionReaction, *event)
	}
	return result, nil
}
