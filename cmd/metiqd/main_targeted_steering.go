package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"time"

	"metiq/internal/agent"
	"metiq/internal/autoreply"
	"metiq/internal/gateway/sessioncoord"
	"metiq/internal/store/state"
)

type targetedSteeringInput struct {
	ID          string `json:"id"`
	RunID       string `json:"runId"`
	Incarnation string `json:"incarnation"`
	Profile     string `json:"profile"`
	Subject     string `json:"subject"`
	Text        string `json:"text,omitempty"`
	Fingerprint string `json:"fingerprint"`
	AcceptedAt  int64  `json:"acceptedAt"`
	State       string `json:"state"` // queued, injected, retired, dismissed
}

// The targeted lane uses the same active-run lifecycle lock and steering drain
// as transient messages. Durable receipts replace the lossy per-session queue
// policy in this lane: an exact target may never fall back into a new turn.
type targetedSteering struct {
	runs        *chatAbortRegistry
	sessions    *state.SessionStore
	sharing     *sessioncoord.Service
	docs        *state.DocsRepository
	transcripts *state.TranscriptRepository
	config      *runtimeConfigStore
}

func (s targetedSteering) key(key, id string) string { return historyDigest([]string{key, id}) }
func (s targetedSteering) load(ctx context.Context, key, id string) ([]targetedSteeringInput, error) {
	raw, err := s.docs.GetSteeringInputs(ctx, s.key(key, id))
	if err != nil || len(raw) == 0 {
		return nil, err
	}
	var items []targetedSteeringInput
	err = json.Unmarshal(raw, &items)
	return items, err
}
func (s targetedSteering) save(ctx context.Context, key, id string, items []targetedSteeringInput) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	raw, err := json.Marshal(items)
	if err != nil {
		return err
	}
	if len(raw) > 32*1024 {
		return fmt.Errorf("steering mailbox capacity reached")
	}
	return s.docs.PutSteeringInputs(ctx, s.key(key, id), raw)
}

func (s targetedSteering) currentRunLocked(key, id, runID string) *projectedChatRun {
	active := s.runs.projected[key]
	if len(active) != 1 {
		return nil
	}
	for _, run := range active {
		if run.control != nil && run.turnCtx.Err() == nil && run.targetSessionID == id && (runID == "" || run.RunID == runID) {
			return run
		}
	}
	return nil
}

func (s targetedSteering) retiredLocked(key, id string, input targetedSteeringInput) bool {
	if input.State == "retired" {
		return true
	}
	if input.State != "queued" {
		return false
	}
	run := s.runs.projected[key][input.RunID]
	return run == nil || run.targetSessionID != id || run.control == nil || run.turnCtx.Err() != nil || run.incarnation != input.Incarnation
}

func activeSteeringEnabled(cfg state.ConfigDoc) bool {
	gateway, _ := cfg.Extra["gateway"].(map[string]any)
	control, _ := gateway["sessionControl"].(map[string]any)
	if control == nil {
		control, _ = gateway["session_control"].(map[string]any)
	}
	enabled, ok := control["steeringEnabled"].(bool)
	if !ok {
		enabled, _ = control["steering_enabled"].(bool)
	}
	return enabled
}

// bind attaches an exact-run lane to the existing nonblocking model-boundary
// drain. Normal DM/channel steering still uses its original mailbox and policy.
func (s targetedSteering) bind(ctx context.Context, turn *agent.Turn, key, id, runID, agentID string) func() {
	if s.runs == nil || s.docs == nil || s.sessions == nil || s.sharing == nil || s.config == nil || !activeSteeringEnabled(s.config.Get()) {
		return s.runs.trackProjectedChatRun(key, runID, agentID)
	}
	entry, ok := s.sessions.Get(key)
	if !ok || id == "" || entry.SessionID != id {
		return s.runs.trackProjectedChatRun(key, runID, agentID)
	}
	run := &projectedChatRun{SessionID: key, RunID: runID, AgentID: agentID, targetSessionID: entry.SessionID, control: &agent.RunSteeringControl{}, incarnation: rand.Text(), turnCtx: ctx}
	turn.SteeringControl = run.control
	normal := turn.SteeringDrain
	turn.SteeringDrain = func(ctx context.Context) []agent.InjectedUserInput {
		var inputs []agent.InjectedUserInput
		if normal != nil {
			inputs = normal(ctx)
		}
		return append(inputs, s.drain(ctx, run)...)
	}
	return s.runs.trackChatRun(run)
}

func (s targetedSteering) drain(ctx context.Context, run *projectedChatRun) []agent.InjectedUserInput {
	if ctx.Err() != nil {
		return nil
	}
	key, id := run.SessionID, run.targetSessionID
	s.runs.mu.Lock()
	if !run.hasPending || s.currentRunLocked(key, id, run.RunID) != run {
		s.runs.mu.Unlock()
		return nil
	}
	run.hasPending = false
	items, err := s.load(ctx, key, id)
	if err != nil {
		run.hasPending = true
	}
	s.runs.mu.Unlock()
	if err != nil {
		log.Printf("read targeted steering mailbox: %v", err)
		return nil
	}
	var out []agent.InjectedUserInput
	for _, pending := range items {
		if pending.RunID != run.RunID || pending.Incarnation != run.incarnation || pending.State != "queued" {
			continue
		}
		var consumed string
		commit := func(authorized bool) error {
			if authorized {
				doc, err := s.docs.GetSession(ctx, key)
				if err != nil && !errors.Is(err, state.ErrNotFound) {
					return err
				}
				authorized = err == nil && !boolMeta(doc.Meta, "deleted")
			}
			_, err := s.sessions.WithSessionID(key, id, func(entry state.SessionEntry) error {
				s.runs.mu.Lock()
				defer s.runs.mu.Unlock()
				if s.currentRunLocked(key, id, run.RunID) != run {
					return nil
				}
				all, err := s.load(ctx, key, id)
				if err != nil {
					return err
				}
				for i := range all {
					item := &all[i]
					if item.ID != pending.ID || item.RunID != run.RunID || item.Incarnation != run.incarnation || item.State != "queued" {
						continue
					}
					if !authorized || !activeSteeringEnabled(s.config.Get()) || defaultAgentID(entry.AgentID) != defaultAgentID(run.AgentID) {
						item.State = "retired"
						return s.save(ctx, key, id, all)
					}
					text := item.Text
					item.State, item.Text = "injected", ""
					if err := s.save(ctx, key, id, all); err != nil {
						return err
					}
					consumed = text
					return nil
				}
				return nil
			})
			return err
		}
		// Re-evaluate the submitting identity, not the caller of the active run.
		err := s.sharing.WithSessionWriteAccess(ctx, key, sessioncoord.Actor{Subject: pending.Subject}, func() error { return commit(true) })
		if errors.Is(err, sessioncoord.ErrForbidden) {
			err = commit(false)
		}
		if err != nil {
			s.runs.mu.Lock()
			run.hasPending = true
			s.runs.mu.Unlock()
			log.Printf("settle targeted steering mailbox: %v", err)
			continue
		}
		if consumed != "" {
			if s.transcripts != nil {
				entryID := "steer:" + historyDigest([]string{id, pending.ID, pending.Incarnation})
				_, err := s.transcripts.PutEntry(ctx, state.TranscriptEntryDoc{SessionID: id, EntryID: entryID, Role: "user", Text: consumed, Unix: pending.AcceptedAt / 1000, Meta: map[string]any{"source": "gateway", "inline_steering": true, "target_run_id": run.RunID}})
				if err != nil {
					log.Printf("persist targeted steering transcript: %v", err)
				}
			}
			out = append(out, agent.InjectedUserInput{Content: formatSteeringForModel(autoreply.SteeringMessage{Text: consumed, SenderID: pending.Subject, Source: "gateway"})})
		}
	}
	return out
}

// Retain recoverable text for at least the life of an outstanding run, then
// bound history. A full mailbox never overwrites another caller's recent text.
func (s targetedSteering) reserve(items []targetedSteeringInput, key, id string, now time.Time) []targetedSteeringInput {
	cutoff := now.Add(-24 * time.Hour).UnixMilli()
	kept := items[:0]
	for _, v := range items {
		if v.AcceptedAt >= cutoff || (v.State == "queued" && !s.retiredLocked(key, id, v)) {
			kept = append(kept, v)
		}
	}
	return kept
}
