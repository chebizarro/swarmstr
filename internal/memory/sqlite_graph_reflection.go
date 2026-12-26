package memory

import "context"

func (e *sqliteGraphExecutor) loadReflectionEvidence(c ReflectionCandidate, extraTargets ...string) (map[string]MemoryRecord, error) {
	return loadReflectionEvidence(c, &e.actor, func(id string) (MemoryRecord, bool, error) {
		return e.backend.readMemoryRecord(e.ctx, e.tx, id)
	}, func(id string, current bool) (MemoryRecord, error) {
		if _, err := e.record(id, current); err != nil {
			return MemoryRecord{}, err
		}
		return e.loadRecord(id)
	}, extraTargets...)
}

// applyBoundReflection resolves inputs from the same transaction that commits
// the record, links and pending-to-applied candidate transition.
func (b *SQLiteBackend) applyBoundReflection(ctx context.Context, c ReflectionCandidate, storedTargets []string, action, durableRoot string) (MemoryApplyReflectionResult, error) {
	out := MemoryApplyReflectionResult{}
	b.mu.Lock()
	defer b.mu.Unlock()
	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	actor, valid := memoryWriteActor(ctx)
	if !valid {
		return out, ErrGraphForbidden
	}
	actor.ID = "system:reflection"
	actor.Admin, actor.ManualOperator = false, false
	e := sqliteGraphExecutor{backend: b, ctx: ctx, tx: tx, actor: actor}
	sources, err := e.loadReflectionEvidence(c, storedTargets...)
	if err != nil {
		return out, err
	}
	out, err = applyReflectionChange(&e, actor, c, sources, action, durableRoot)
	if err != nil {
		return MemoryApplyReflectionResult{}, err
	}
	c = out.Candidate
	if err := graphOneRow(tx.ExecContext(ctx, `UPDATE memory_reflection_candidates SET status=?,proposed_action=?,target_ids=?,durable=?,pinned=?,updated_at=?,applied_record_id=? WHERE id=? AND status=?`, c.Status, c.ProposedAction, recordJSON(c.TargetIDs), boolInt(c.Durable), boolInt(c.Pinned), c.UpdatedAt.Unix(), c.AppliedRecordID, c.ID, ReflectionCandidateStatusPending)); err != nil {
		return MemoryApplyReflectionResult{}, err
	}
	if err := e.commit(); err != nil {
		return MemoryApplyReflectionResult{}, err
	}
	b.clearCacheLocked()
	b.maintenanceWakeup.Notify()
	return out, nil
}
