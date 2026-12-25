package tasks

import (
	"context"
	"fmt"

	"metiq/internal/store/state"
)

// TaskChanges is the complete editable surface. Nil means omitted.
type TaskChanges struct {
	Title         *string             `json:"title,omitempty"`
	Instructions  *string             `json:"instructions,omitempty"`
	Priority      *state.TaskPriority `json:"priority,omitempty"`
	AssignedAgent *string             `json:"assigned_agent,omitempty"`
	Dependencies  *[]string           `json:"dependencies,omitempty"`
}

func (s *Service) UpdateTask(ctx context.Context, id string, expected int, changes TaskChanges, knownAgent func(string) bool) (state.TaskSpec, error) {
	if s == nil || s.ledger == nil {
		return state.TaskSpec{}, fmt.Errorf("task service is nil")
	}
	l := s.ledger
	if _, err := l.ensureTaskLoaded(ctx, id); err != nil {
		return state.TaskSpec{}, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	next := cloneLedgerEntry(l.tasks[id])
	task := &next.Task
	if task.Revision != expected {
		return state.TaskSpec{}, &state.TaskRevisionConflict{TaskID: id, Expected: expected, Current: task.Revision}
	}
	switch task.Status {
	case state.TaskStatusPending, state.TaskStatusPlanned, state.TaskStatusReady, state.TaskStatusBlocked:
	default:
		return state.TaskSpec{}, fmt.Errorf("task %q is not editable in status %q", id, task.Status)
	}
	// A reserved/queued run also fences edits even before execution starts.
	if task.CurrentRunID != "" {
		return state.TaskSpec{}, fmt.Errorf("task %q has a current run", id)
	}
	for _, run := range next.Runs {
		switch run.Status {
		case state.TaskRunStatusQueued, state.TaskRunStatusRunning, state.TaskRunStatusRetrying, state.TaskRunStatusVerifying:
			return state.TaskSpec{}, fmt.Errorf("task %q has an active run", id)
		}
	}
	if changes.Title != nil {
		task.Title = *changes.Title
	}
	if changes.Instructions != nil {
		task.Instructions = *changes.Instructions
	}
	if changes.Priority != nil {
		if !changes.Priority.Valid() || *changes.Priority == "" {
			return state.TaskSpec{}, fmt.Errorf("invalid task priority")
		}
		task.Priority = *changes.Priority
	}
	if changes.AssignedAgent != nil {
		if knownAgent == nil || !knownAgent(*changes.AssignedAgent) {
			return state.TaskSpec{}, fmt.Errorf("unknown agent %q", *changes.AssignedAgent)
		}
		task.AssignedAgent = *changes.AssignedAgent
	}
	if changes.Dependencies != nil {
		task.Dependencies = append([]string(nil), (*changes.Dependencies)...)
	}
	if err := l.validateTaskGraph(ctx, *task); err != nil {
		return state.TaskSpec{}, err
	}
	if err := task.Validate(); err != nil {
		return state.TaskSpec{}, err
	}
	task.UpdatedAt = s.clock().Unix()
	next.UpdatedAt = task.UpdatedAt
	if err := l.persistTask(ctx, next, false); err != nil {
		return state.TaskSpec{}, err
	}
	l.tasks[id] = next
	return cloneLedgerEntry(next).Task, nil
}

// validateTaskGraph walks the proposed task's full reachable graph, without a
// list/page limit. The caller holds the same lock as all ledger writers.
func (l *Ledger) validateTaskGraph(ctx context.Context, task state.TaskSpec) error {
	visiting := map[string]bool{task.TaskID: true}
	done := map[string]bool{}
	var visit func(string) error
	visit = func(id string) error {
		if visiting[id] {
			return fmt.Errorf("task dependency cycle at %q", id)
		}
		if done[id] {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		entry := l.tasks[id]
		if entry == nil && l.store != nil {
			var err error
			entry, err = l.store.LoadTask(ctx, id)
			if err != nil {
				return err
			}
		}
		if entry == nil {
			return fmt.Errorf("task dependency %q does not exist", id)
		}
		visiting[id] = true
		for _, dep := range entry.Task.Dependencies {
			if err := visit(dep); err != nil {
				return err
			}
		}
		delete(visiting, id)
		done[id] = true
		return nil
	}
	for _, dep := range task.Dependencies {
		if err := visit(dep); err != nil {
			return err
		}
	}
	return nil
}

// ApplyRelayReplacement serializes live imports with graph validation and local
// transitions. Cached working snapshots see the new authoritative revision.
func (s *Service) ApplyRelayReplacement(ctx context.Context, e state.Event) error {
	docs, ok := s.store.(*DocsStore)
	if !ok || !docs.repo.HasTaskAuthority() {
		return fmt.Errorf("task relay import requires the daemon authority")
	}
	l := s.ledger
	l.mu.Lock()
	defer l.mu.Unlock()
	doc, applied, err := docs.repo.ApplyTaskReplacement(ctx, e)
	if !applied || err != nil {
		return err
	}
	if cached := l.tasks[doc.TaskID]; cached != nil {
		replacement := ledgerEntryFromTaskDoc(doc)
		replacement.Runs = cached.Runs
		l.tasks[doc.TaskID] = replacement
	}
	return nil
}
