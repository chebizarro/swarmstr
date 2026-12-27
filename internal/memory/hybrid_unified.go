package memory

import (
	"context"
	"errors"
	"fmt"
)

func (h *HybridIndex) typedSource() any {
	if h.authority != nil {
		return h.authority
	}
	if h.legacyTyped() {
		return h.backend
	}
	return nil
}

func (h *HybridIndex) WriteMemoryRecord(ctx context.Context, rec MemoryRecord) error {
	if h == nil || h.readOnly {
		return &GraphUnavailableError{"WriteMemoryRecord"}
	}
	if h.authority != nil {
		h.mirrorMu.Lock()
		defer h.mirrorMu.Unlock()
	}
	if h.Index != nil {
		h.Index.ingestMu.RLock()
		defer h.Index.ingestMu.RUnlock()
		if h.Index.blocked(rec.Source.SessionID, rec.ID) {
			return ErrSessionForgotten
		}
	}
	if writer, ok := h.typedSource().(interface {
		WriteMemoryRecord(context.Context, MemoryRecord) error
		GetMemoryRecord(context.Context, string) (MemoryRecord, bool, error)
	}); ok {
		err := writer.WriteMemoryRecord(ctx, rec)
		if err == nil {
			if h.Index != nil {
				if h.legacyTyped() {
					h.Index.Add(rec.ToDoc())
				} else {
					h.mirrorCommittedRecord(ctx, graphID(rec.ID))
				}
			}
			return nil
		}
		if !h.legacyTyped() || h.Index == nil || errors.Is(err, ErrSessionForgotten) || hasMemoryWriteActor(ctx) {
			return err
		}
	}
	if !h.legacyTyped() || h.Index == nil {
		return &GraphUnavailableError{"WriteMemoryRecord"}
	}
	return h.Index.Add(rec.ToDoc())
}

func (h *HybridIndex) QueryMemoryRecords(ctx context.Context, q MemoryQuery) ([]MemoryCard, error) {
	if normalizeMemoryQuery(q).Mode == MemoryQueryGraph {
		explanation, err := h.ExplainMemoryQuery(ctx, q)
		return explanation.Results, err
	}
	if h != nil {
		if reader, ok := h.typedSource().(interface {
			QueryMemoryRecords(context.Context, MemoryQuery) ([]MemoryCard, error)
		}); ok {
			cards, err := reader.QueryMemoryRecords(ctx, q)
			if !h.legacyTyped() || (err == nil && len(cards) > 0) || (err != nil && h.Index == nil) {
				return filterForgotten(h.Index, cards, func(c MemoryCard) (string, string) { return c.Source.SessionID, c.ID }), err
			}
		}
		if h.legacyTyped() {
			return queryLegacyStore(ctx, h.Index, q), nil
		}
	}
	return nil, &GraphUnavailableError{"QueryMemoryRecords"}
}

// The inline mirror reduces the delay for callers of HybridIndex. Reads
// still join against the authority; the portable worker covers direct writes.
func (h *HybridIndex) mirrorCommittedRecord(ctx context.Context, id string) {
	if r, ok := h.projectionRecords(ctx, []string{id})[id]; ok {
		current := h.projectionRecords(ctx, r.Supersedes)
		for _, old := range r.Supersedes {
			if _, live := current[old]; !live {
				h.Index.Delete(old)
			}
		}
		h.Index.Add(r.ToDoc())
	}
}

func (h *HybridIndex) GetMemoryRecord(ctx context.Context, id string) (MemoryRecord, bool, error) {
	if h != nil {
		if reader, ok := h.typedSource().(interface {
			GetMemoryRecord(context.Context, string) (MemoryRecord, bool, error)
		}); ok {
			rec, found, err := reader.GetMemoryRecord(ctx, id)
			if err == nil && found && h.Index != nil && h.Index.blocked(rec.Source.SessionID, id) {
				return MemoryRecord{}, false, nil
			}
			return rec, found, err
		}
		if h.legacyTyped() && h.Index != nil {
			return h.Index.GetMemoryRecord(ctx, id)
		}
	}
	return MemoryRecord{}, false, &GraphUnavailableError{"GetMemoryRecord"}
}

func (h *HybridIndex) UpdateMemoryRecord(ctx context.Context, id string, patch map[string]any) (MemoryRecord, error) {
	if h.authority != nil {
		h.mirrorMu.Lock()
		defer h.mirrorMu.Unlock()
	}
	if h.Index != nil {
		h.Index.ingestMu.RLock()
		if h.Index.blocked("", id) {
			h.Index.ingestMu.RUnlock()
			return MemoryRecord{}, ErrSessionForgotten
		}
	}
	if writer, ok := h.typedSource().(interface {
		UpdateMemoryRecord(context.Context, string, map[string]any) (MemoryRecord, error)
	}); ok {
		if h.Index != nil {
			defer h.Index.ingestMu.RUnlock()
		}
		rec, err := writer.UpdateMemoryRecord(ctx, id, patch)
		if err == nil && h.Index != nil {
			if h.authority != nil {
				if rec.ID != graphID(id) {
					h.Index.Delete(graphID(id))
				}
				h.mirrorCommittedRecord(ctx, rec.ID)
			} else {
				h.Index.Add(rec.ToDoc())
			}
		}
		return rec, err
	}
	if h.Index != nil {
		h.Index.ingestMu.RUnlock()
	}
	if !h.legacyTyped() {
		return MemoryRecord{}, &GraphUnavailableError{"UpdateMemoryRecord"}
	}
	rec, ok, err := h.GetMemoryRecord(ctx, id)
	if err != nil {
		return MemoryRecord{}, err
	}
	if !ok {
		return MemoryRecord{}, fmt.Errorf("memory record %q not found", id)
	}
	applyRecordPatch(&rec, patch)
	return rec, h.WriteMemoryRecord(ctx, rec)
}

func (h *HybridIndex) ForgetMemoryRecord(ctx context.Context, id string, mode string) (bool, error) {
	if writer, ok := h.typedSource().(interface {
		ForgetMemoryRecord(context.Context, string, string) (bool, error)
	}); ok {
		ok, err := func() (bool, error) {
			if h.authority != nil {
				h.mirrorMu.Lock()
				defer h.mirrorMu.Unlock()
				if h.Index != nil {
					h.Index.sourceMu.Lock()
					defer h.Index.sourceMu.Unlock()
				}
			}
			return writer.ForgetMemoryRecord(ctx, id, mode)
		}()
		if err != nil {
			return false, err
		}
		if h.authority != nil {
			return ok, h.finishRecordForget(ctx, graphID(id))
		}
		if ok && h.Index != nil {
			h.Index.Delete(id)
		}
		return ok, nil
	}
	if !h.legacyTyped() {
		return false, &GraphUnavailableError{"ForgetMemoryRecord"}
	}
	return h.Index != nil && h.Index.Delete(id), nil
}

func (h *HybridIndex) CompactMemoryRecords(ctx context.Context, cfg CompactionConfig) (CompactionResult, error) {
	if writer, ok := h.typedSource().(interface {
		CompactMemoryRecords(context.Context, CompactionConfig) (CompactionResult, error)
	}); ok {
		return writer.CompactMemoryRecords(ctx, cfg)
	}
	if !h.legacyTyped() {
		return CompactionResult{}, &GraphUnavailableError{"CompactMemoryRecords"}
	}
	return CompactionResult{Expired: h.Compact(0)}, nil
}

func (h *HybridIndex) ExplainMemoryQuery(ctx context.Context, q MemoryQuery) (MemoryQueryExplanation, error) {
	if normalizeMemoryQuery(q).Mode == MemoryQueryGraph {
		if h == nil || h.authority == nil {
			return MemoryQueryExplanation{}, &GraphUnavailableError{"graph recall"}
		}
		ctx = context.WithValue(ctx, admittedQueryStoreKey{}, Store(h))
	}
	if reader, ok := h.typedSource().(interface {
		ExplainMemoryQuery(context.Context, MemoryQuery) (MemoryQueryExplanation, error)
	}); ok {
		explain, err := reader.ExplainMemoryQuery(ctx, q)
		if !h.legacyTyped() || (err == nil && len(explain.Results) > 0) || (err != nil && h.Index == nil) {
			explain.Results = filterForgotten(h.Index, explain.Results, func(c MemoryCard) (string, string) { return c.Source.SessionID, c.ID })
			return explain, err
		}
	}
	if !h.legacyTyped() {
		return MemoryQueryExplanation{}, &GraphUnavailableError{"ExplainMemoryQuery"}
	}
	return ExplainMemoryQuery(ctx, h.Index, q)
}

func (h *HybridIndex) MemoryStats(ctx context.Context) (MemoryStatsReport, error) {
	if backend, ok := h.typedSource().(interface {
		MemoryStats(context.Context) (MemoryStatsReport, error)
	}); ok {
		return backend.MemoryStats(ctx)
	}
	if !h.legacyTyped() {
		return MemoryStatsReport{}, &GraphUnavailableError{"MemoryStats"}
	}
	return MemoryStats(ctx, h.Index)
}

func (h *HybridIndex) MemoryHealth(ctx context.Context) (MemoryHealthReport, error) {
	if backend, ok := h.typedSource().(interface {
		MemoryHealth(context.Context) (MemoryHealthReport, error)
	}); ok {
		return backend.MemoryHealth(ctx)
	}
	if !h.legacyTyped() {
		return MemoryHealthReport{}, &GraphUnavailableError{"MemoryHealth"}
	}
	return MemoryHealth(ctx, h.Index)
}

func (h *HybridIndex) RepairMemoryHealth(ctx context.Context, opts MemoryHealthRepairOptions) (MemoryHealthRepairReport, error) {
	if backend, ok := h.backend.(interface {
		RepairMemoryHealth(context.Context, MemoryHealthRepairOptions) (MemoryHealthRepairReport, error)
	}); ok {
		return backend.RepairMemoryHealth(ctx, opts)
	}
	return MemoryHealthRepairReport{}, fmt.Errorf("memory health repairs are not supported by this backend")
}

func (h *HybridIndex) MemoryMigrationPlan(ctx context.Context) (MemoryMigrationPlan, error) {
	if planner, ok := h.backend.(MemoryMigrationPlanner); ok {
		return planner.MemoryMigrationPlan(ctx)
	}
	return MemoryMigrationPlan{}, fmt.Errorf("memory store does not support versioned migrations")
}

func (h *HybridIndex) MemoryMigrationApply(ctx context.Context, opts MemoryMigrationApplyOptions) (MemoryMigrationApplyReport, error) {
	if planner, ok := h.backend.(MemoryMigrationPlanner); ok {
		return planner.MemoryMigrationApply(ctx, opts)
	}
	return MemoryMigrationApplyReport{}, fmt.Errorf("memory store does not support versioned migrations")
}

func (h *HybridIndex) RunREMHarness(ctx context.Context, opts REMHarnessOptions) (REMHarnessResult, error) {
	if runner, ok := h.backend.(REMHarnessRunner); ok {
		return runner.RunREMHarness(ctx, opts)
	}
	return REMHarnessResult{}, fmt.Errorf("memory store does not support REM consolidation harness")
}

// ── Dream diary / grounded-short-term forwarding (swarmstr-qc53) ────────────

func (h *HybridIndex) AppendDreamDiaryEntry(ctx context.Context, entry DreamDiaryEntry) (DreamDiaryEntry, error) {
	if ds, ok := h.backend.(DreamDiaryStore); ok {
		return ds.AppendDreamDiaryEntry(ctx, entry)
	}
	return DreamDiaryEntry{}, errNoDreamDiaryStore
}

func (h *HybridIndex) ListDreamDiaryEntries(ctx context.Context, filter DreamDiaryFilter) ([]DreamDiaryEntry, error) {
	if ds, ok := h.backend.(DreamDiaryStore); ok {
		return ds.ListDreamDiaryEntries(ctx, filter)
	}
	return nil, errNoDreamDiaryStore
}

func (h *HybridIndex) ResetDreamDiary(ctx context.Context, scope string) (int, error) {
	if ds, ok := h.backend.(DreamDiaryStore); ok {
		return ds.ResetDreamDiary(ctx, scope)
	}
	return 0, errNoDreamDiaryStore
}

func (h *HybridIndex) DreamDiaryEntryExists(ctx context.Context, scope, date string, phase DreamingPhase, synthetic bool) (bool, error) {
	if ds, ok := h.backend.(DreamDiaryStore); ok {
		return ds.DreamDiaryEntryExists(ctx, scope, date, phase, synthetic)
	}
	return false, errNoDreamDiaryStore
}

func (h *HybridIndex) BackfillDreamDiary(ctx context.Context, opts BackfillDreamDiaryOptions) (BackfillDreamDiaryResult, error) {
	if r, ok := h.backend.(BackfillDreamDiaryRunner); ok {
		return r.BackfillDreamDiary(ctx, opts)
	}
	return BackfillDreamDiaryResult{}, errNoDreamDiaryStore
}

func (h *HybridIndex) GroundedShortTerm(ctx context.Context, opts GroundedShortTermOptions) ([]GroundedShortTermItem, error) {
	if gs, ok := h.backend.(GroundedShortTermStore); ok {
		return gs.GroundedShortTerm(ctx, opts)
	}
	return nil, errNoGroundedShortTerm
}

func (h *HybridIndex) ResetGroundedShortTerm(ctx context.Context, opts GroundedShortTermOptions) (GroundedShortTermResetResult, error) {
	if gs, ok := h.backend.(GroundedShortTermStore); ok {
		return gs.ResetGroundedShortTerm(ctx, opts)
	}
	return GroundedShortTermResetResult{}, errNoGroundedShortTerm
}

// DreamDiaryManager builds a PromotionManager over the concrete SQLite backend
// so callers (e.g. the DreamingJob) can run diary-writing dreaming cycles. It
// returns nil when the backend is not a SQLite backend.
func (h *HybridIndex) DreamDiaryManager(cfg PromotionConfig) *PromotionManager {
	if be, ok := h.backend.(*SQLiteBackend); ok {
		return NewPromotionManager(be, cfg)
	}
	return nil
}

func (h *HybridIndex) MemoryCompactionState(ctx context.Context) (MemoryCompactionState, error) {
	if backend, ok := h.backend.(interface {
		MemoryCompactionState(context.Context) (MemoryCompactionState, error)
	}); ok {
		return backend.MemoryCompactionState(ctx)
	}
	if h == nil || h.Index == nil {
		return MemoryCompactionState{}, fmt.Errorf("memory hybrid index is nil")
	}
	return MemoryCompactionState{RecordCount: h.Index.Count()}, nil
}
