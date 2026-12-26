package memory

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"slices"
	"strings"
	"time"
)

func (s *jsonGraphSnapshot) reflectionRecord(id string) (MemoryRecord, bool) {
	r, ok := s.readRecord(id)
	return r, ok && r.PartitionKey != QuarantinePartitionKey && r.DeletedAt == nil && r.SupersededBy == "" && s.Lineages[r.LineageID].RetiredAt == nil
}

func (g *JSONGraph) fetchReflectionSources(ctx context.Context, req MemoryReflectRequest) ([]MemoryRecord, error) {
	s := g.current.Load()
	if s == nil {
		return nil, os.ErrClosed
	}
	var records []MemoryRecord
	for id := range s.Records {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		r, ok := s.reflectionRecord(id)
		if !ok || r.UpdatedAt.Unix() < req.Since.Unix() || (req.SessionID != "" && r.Source.SessionID != req.SessionID) || (len(req.Scopes) > 0 && !slices.Contains(req.Scopes, r.Scope)) {
			continue
		}
		switch r.Type {
		case MemoryRecordTypeEpisode, MemoryRecordTypeToolLesson, MemoryRecordTypeSummary:
		default:
			switch r.Source.Kind {
			case MemorySourceKindTurn, "tool", "session_summary":
			default:
				continue
			}
		}
		records = append(records, r)
	}
	slices.SortFunc(records, compareReflectionRecords)
	return records[:min(len(records), req.Limit)], nil
}

func compareReflectionRecords(a, b MemoryRecord) int {
	if order := b.UpdatedAt.Compare(a.UpdatedAt); order != 0 {
		return order
	}
	return cmp.Compare(a.ID, b.ID)
}

func (g *JSONGraph) findReflectionTargets(ctx context.Context, c ReflectionCandidate, partition string) []string {
	s := g.current.Load()
	if s == nil {
		return nil
	}
	var records []MemoryRecord
	for id := range s.Records {
		if ctx.Err() != nil {
			return nil
		}
		r, ok := s.reflectionRecord(id)
		if !ok || r.PartitionKey != partition || r.Type != c.Type || r.Scope != c.Scope || slices.Contains(c.SourceIDs, id) {
			continue
		}
		if (c.Subject != "" && c.Subject != r.Subject) || (c.Subject == "" && normalizedTextHash(c.Text) != normalizedTextHash(r.Text)) {
			continue
		}
		records = append(records, r)
	}
	slices.SortFunc(records, func(a, b MemoryRecord) int {
		if a.Pinned != b.Pinned {
			if a.Pinned {
				return -1
			}
			return 1
		}
		return compareReflectionRecords(a, b)
	})
	var targets []string
	for _, r := range records[:min(5, len(records))] {
		targets = append(targets, r.ID)
	}
	return targets
}

func (e *jsonGraphExecutor) loadReflectionEvidence(c ReflectionCandidate, extraTargets ...string) (map[string]MemoryRecord, error) {
	return loadReflectionEvidence(c, &e.actor, func(id string) (MemoryRecord, bool, error) {
		r, ok := e.s.readRecord(id)
		return r, ok, nil
	}, e.record, extraTargets...)
}

func (e *jsonGraphExecutor) loadRecord(id string) (MemoryRecord, error) {
	r, err := e.record(id, true)
	if err != nil {
		return MemoryRecord{}, err
	}
	r, _, err = copyJSONGraphRecord(r)
	return r, err
}

func (g *JSONGraph) getReflectionCandidate(id string) (ReflectionCandidate, bool, error) {
	s := g.current.Load()
	if s == nil {
		return ReflectionCandidate{}, false, os.ErrClosed
	}
	c, ok := s.Candidates[strings.TrimSpace(id)]
	if !ok {
		return ReflectionCandidate{}, false, nil
	}
	// Never return mutable data owned by the published snapshot.
	raw, err := json.Marshal(c)
	if err != nil {
		return ReflectionCandidate{}, false, err
	}
	var detached ReflectionCandidate
	err = decodeJSONGraphValue(raw, &detached)
	return detached, err == nil, err
}

// reflectionSnapshot requires the writer lock.
func (g *JSONGraph) reflectionSnapshot(ctx context.Context, actor GraphActor) (jsonGraphExecutor, error) {
	if err := ctx.Err(); err != nil {
		return jsonGraphExecutor{}, err
	}
	s := g.current.Load()
	if s == nil {
		return jsonGraphExecutor{}, os.ErrClosed
	}
	if g.lock == nil {
		return jsonGraphExecutor{}, &GraphUnavailableError{"read-only authority"}
	}
	return jsonGraphExecutor{ctx: ctx, path: g.path, s: s.copy(), actor: actor}, nil
}

func (g *JSONGraph) upsertReflectionCandidate(ctx context.Context, c ReflectionCandidate) (ReflectionCandidate, error) {
	c = normalizeReflectionCandidate(c)
	if c.ID == "" {
		c.ID = reflectionCandidateID(c)
	}
	g.writer.Lock()
	defer g.writer.Unlock()
	e, err := g.reflectionSnapshot(ctx, GraphActor{ID: "system:reflection", Now: time.Now().UTC()})
	if err != nil {
		return ReflectionCandidate{}, err
	}
	if _, err := e.loadReflectionEvidence(c); err != nil {
		return ReflectionCandidate{}, err
	}
	if _, ok := e.s.Candidates[c.ID]; !ok {
		e.s.Candidates[c.ID] = c
		if _, err := g.commitGraphChanges(ctx, &e); err != nil {
			return ReflectionCandidate{}, err
		}
	}
	stored, _, err := g.getReflectionCandidate(c.ID)
	return stored, err
}

func (g *JSONGraph) applyBoundReflection(ctx context.Context, c ReflectionCandidate, storedTargets []string, action, durableRoot string) (MemoryApplyReflectionResult, error) {
	actor, valid := memoryWriteActor(ctx)
	if !valid {
		return MemoryApplyReflectionResult{}, ErrGraphForbidden
	}
	actor.ID, actor.Admin, actor.ManualOperator = "system:reflection", false, false
	g.writer.Lock()
	defer g.writer.Unlock()
	e, err := g.reflectionSnapshot(ctx, actor)
	if err != nil {
		return MemoryApplyReflectionResult{}, err
	}
	if stored, ok := e.s.Candidates[c.ID]; !ok || stored.Status != ReflectionCandidateStatusPending {
		return MemoryApplyReflectionResult{}, ErrGraphConflict
	}
	sources, err := e.loadReflectionEvidence(c, storedTargets...)
	if err != nil {
		return MemoryApplyReflectionResult{}, err
	}
	out, err := applyReflectionChange(&e, actor, c, sources, action, durableRoot)
	if err != nil {
		return MemoryApplyReflectionResult{}, err
	}
	e.s.Candidates[c.ID] = out.Candidate
	// Queue the same projection updates as an ordinary graph mutation.
	if err := e.apply(nil, nil); err != nil {
		return MemoryApplyReflectionResult{}, err
	}
	if _, err := g.commitGraphChanges(ctx, &e); err != nil {
		var committed *JSONGraphDurabilityError
		if errors.As(err, &committed) {
			return out, err
		}
		return MemoryApplyReflectionResult{}, err
	}
	return out, nil
}

func validateStoredReflectionCandidate(id string, c ReflectionCandidate) error {
	validUnit := func(v float64) bool { return !math.IsNaN(v) && v >= 0 && v <= 1 }
	if id == "" || id != c.ID || strings.TrimSpace(c.Text) == "" || len(c.SourceIDs) == 0 ||
		!validUnit(c.Confidence) || !validUnit(c.Salience) || c.CreatedAt.IsZero() || c.UpdatedAt.IsZero() ||
		c.ProposedAction == "" || normalizeReflectionAction(c.ProposedAction) != c.ProposedAction {
		return invalidGraph("invalid reflection candidate")
	}
	var action string
	switch c.Status {
	case ReflectionCandidateStatusPending, ReflectionCandidateStatusIgnored:
	case ReflectionCandidateStatusPromoted:
		action = ReflectionActionPromote
	case ReflectionCandidateStatusMerged:
		action = ReflectionActionMerge
	case ReflectionCandidateStatusSuperseded:
		action = ReflectionActionSupersede
	default:
		return invalidGraph("invalid reflection candidate status")
	}
	applied := action != ""
	if applied != (c.AppliedRecordID != "") || (action != "" && c.ProposedAction != action) {
		return invalidGraph("invalid reflection candidate transition")
	}
	return nil
}
