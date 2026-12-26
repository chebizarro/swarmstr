package memory

import (
	"context"
	"errors"
	"fmt"
	"time"
)

func (h *HybridIndex) WriteMemoryRecord(ctx context.Context, rec MemoryRecord) error {
	if h == nil {
		return fmt.Errorf("memory hybrid index is nil")
	}
	if h.Index != nil {
		h.Index.ingestMu.RLock()
		defer h.Index.ingestMu.RUnlock()
	}
	if h.Index != nil && h.Index.blocked(rec.Source.SessionID, rec.ID) {
		return ErrSessionForgotten
	}
	if backend, ok := h.backend.(MemoryRecordStore); ok {
		if err := backend.WriteMemoryRecord(ctx, rec); err == nil {
			if h.Index != nil {
				if _, sqlite := h.backend.(*SQLiteBackend); sqlite && hasMemoryWriteActor(ctx) {
					if stored, found, err := backend.GetMemoryRecord(ctx, rec.ID); err == nil && found && stored.DeletedAt == nil && stored.SupersededBy == "" {
						h.Index.Add(stored.ToDoc())
					}
				} else {
					h.Index.Add(rec.ToDoc())
				}
			}
			return nil
		} else if _, sqlite := h.backend.(*SQLiteBackend); sqlite || h.Index == nil || errors.Is(err, ErrSessionForgotten) || hasMemoryWriteActor(ctx) {
			return err
		}
	}
	if h.Index == nil {
		return fmt.Errorf("no memory backend available")
	}
	h.Index.Add(rec.ToDoc())
	return nil
}

func (h *HybridIndex) QueryMemoryRecords(ctx context.Context, q MemoryQuery) ([]MemoryCard, error) {
	if h == nil {
		return nil, fmt.Errorf("memory hybrid index is nil")
	}
	if backend, ok := h.backend.(MemoryRecordStore); ok {
		cards, err := backend.QueryMemoryRecords(ctx, q)
		if err == nil && len(cards) > 0 {
			return filterForgotten(h.Index, cards, func(c MemoryCard) (string, string) { return c.Source.SessionID, c.ID }), nil
		}
		if err != nil && h.Index == nil {
			return nil, err
		}
	}
	return filterSQLiteMirror(ctx, h, queryLegacyStore(ctx, h.Index, q), func(c MemoryCard) string { return c.ID }), nil
}

// Legacy fallback may still contain a graph version whose head changed or
// whose content was erased. Do not let fallback bypass SQLite lifecycle state.
func filterSQLiteMirror[T any](ctx context.Context, h *HybridIndex, candidates []T, idOf func(T) string) []T {
	b, ok := h.backend.(*SQLiteBackend)
	if !ok {
		return candidates
	}
	now := time.Now().Unix()
	visible := make([]T, 0, len(candidates))
	for _, c := range candidates {
		id := idOf(c)
		var allowed bool
		err := b.db.QueryRowContext(ctx, `SELECT NOT EXISTS(SELECT 1 FROM forgotten_records WHERE id=?1)
			AND NOT EXISTS(SELECT 1 FROM memory_records r LEFT JOIN memory_lineages l ON l.id=r.lineage_id AND l.partition_key=r.partition_key
			 WHERE r.id=?1 AND (`+memoryRecordQuarantineSQL+` OR (r.lineage_id<>'' AND (l.head_record_id IS NOT r.id OR l.retired_at IS NOT NULL OR r.deleted_at IS NOT NULL
			 OR r.valid_from>?2 OR (r.valid_until>0 AND r.valid_until<=?2)))))`, id, now).Scan(&allowed)
		if err == nil && allowed {
			visible = append(visible, c)
		}
	}
	return visible
}

func (h *HybridIndex) GetMemoryRecord(ctx context.Context, id string) (MemoryRecord, bool, error) {
	if h == nil {
		return MemoryRecord{}, false, fmt.Errorf("memory hybrid index is nil")
	}
	if backend, ok := h.backend.(MemoryRecordStore); ok {
		// The lexical cache is not an authority for an exact reference: it may
		// still contain a record that has been removed from the primary store.
		rec, found, err := backend.GetMemoryRecord(ctx, id)
		if found && h.Index != nil && h.Index.blocked(rec.Source.SessionID, id) {
			return MemoryRecord{}, false, nil
		}
		return rec, found, err
	}
	if h.Index == nil {
		return MemoryRecord{}, false, nil
	}
	return h.Index.GetMemoryRecord(ctx, id)
}

func (h *HybridIndex) UpdateMemoryRecord(ctx context.Context, id string, patch map[string]any) (MemoryRecord, error) {
	if backend, ok := h.backend.(MemoryRecordStore); ok {
		rec, err := backend.UpdateMemoryRecord(ctx, id, patch)
		if err == nil && h.Index != nil {
			if rec.LineageID != "" && rec.ID != graphID(id) {
				h.Index.Delete(graphID(id))
			}
			h.Index.Add(rec.ToDoc())
		}
		return rec, err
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
	if backend, ok := h.backend.(MemoryRecordStore); ok {
		ok, err := backend.ForgetMemoryRecord(ctx, id, mode)
		if err == nil && ok && h.Index != nil {
			h.Index.Delete(id)
		}
		return ok, err
	}
	if h.Index == nil {
		return false, nil
	}
	return h.Index.Delete(id), nil
}

func (h *HybridIndex) CompactMemoryRecords(ctx context.Context, cfg CompactionConfig) (CompactionResult, error) {
	if backend, ok := h.backend.(interface {
		CompactMemoryRecords(context.Context, CompactionConfig) (CompactionResult, error)
	}); ok {
		return backend.CompactMemoryRecords(ctx, cfg)
	}
	removed := h.Compact(0)
	return CompactionResult{Expired: removed}, nil
}

func (h *HybridIndex) ExplainMemoryQuery(ctx context.Context, q MemoryQuery) (MemoryQueryExplanation, error) {
	if backend, ok := h.backend.(interface {
		ExplainMemoryQuery(context.Context, MemoryQuery) (MemoryQueryExplanation, error)
	}); ok {
		explain, err := backend.ExplainMemoryQuery(ctx, q)
		if err == nil && len(explain.Results) > 0 {
			explain.Results = filterForgotten(h.Index, explain.Results, func(c MemoryCard) (string, string) { return c.Source.SessionID, c.ID })
			return explain, nil
		}
		if err != nil && h.Index == nil {
			return MemoryQueryExplanation{}, err
		}
	}
	return ExplainMemoryQuery(ctx, h.Index, q)
}

func (h *HybridIndex) MemoryStats(ctx context.Context) (MemoryStatsReport, error) {
	if backend, ok := h.backend.(interface {
		MemoryStats(context.Context) (MemoryStatsReport, error)
	}); ok {
		return backend.MemoryStats(ctx)
	}
	return MemoryStats(ctx, h.Index)
}

func (h *HybridIndex) MemoryHealth(ctx context.Context) (MemoryHealthReport, error) {
	if backend, ok := h.backend.(interface {
		MemoryHealth(context.Context) (MemoryHealthReport, error)
	}); ok {
		return backend.MemoryHealth(ctx)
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
