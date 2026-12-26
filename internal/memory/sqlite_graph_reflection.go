package memory

import (
	"context"
	"strings"
	"time"
)

func (b *SQLiteBackend) checkReflectionCandidateWriteAccess(ctx context.Context, c ReflectionCandidate) error {
	actor, admitted := memoryWriteActor(ctx)
	for _, id := range c.SourceIDs {
		r, found, err := b.readMemoryRecord(ctx, b.db, id)
		if err != nil {
			return err
		}
		if !found && hasMemoryWriteActor(ctx) || (found && r.PartitionKey != "" && (!admitted || r.PartitionKey != actor.PartitionKey)) {
			return ErrGraphNotFound
		}
	}
	if hasMemoryWriteActor(ctx) && !admitted {
		return ErrGraphForbidden
	}
	return nil
}

// applyBoundReflection resolves all inputs from one snapshot. The candidate
// claim serializes reviewers, but is not itself an access or source binding.
func (b *SQLiteBackend) applyBoundReflection(ctx context.Context, c ReflectionCandidate, action string, durableRoot string) (MemoryApplyReflectionResult, bool, error) {
	out := MemoryApplyReflectionResult{}
	b.mu.Lock()
	defer b.mu.Unlock()
	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		return out, true, err
	}
	defer tx.Rollback()
	actor, valid := memoryWriteActor(ctx)
	if hasMemoryWriteActor(ctx) && !valid {
		return out, true, ErrGraphForbidden
	}
	if !valid {
		actor = GraphActor{ID: "system:reflection", Now: time.Now().UTC()}
	}
	sources := make(map[string]MemoryRecord)
	mixed := false
	for _, id := range uniqueTrimmedStrings(append(append([]string{}, c.SourceIDs...), c.TargetIDs...)) {
		src, found, err := b.readMemoryRecord(ctx, tx, id)
		if err != nil {
			return out, true, err
		}
		if !found || src.PartitionKey == "" {
			mixed = true
			continue
		}
		if !valid || src.PartitionKey != actor.PartitionKey {
			return out, true, ErrGraphNotFound
		}
		sources[id] = src
	}
	if actor.PartitionKey == "" {
		return out, false, nil
	}
	if mixed || len(c.SourceIDs) == 0 {
		return out, true, ErrGraphNotFound
	}
	e := sqliteGraphExecutor{backend: b, ctx: ctx, tx: tx, actor: actor}
	for _, id := range c.SourceIDs {
		if _, err := e.record(id, true); err != nil {
			return out, true, err
		}
	}
	for _, id := range c.TargetIDs {
		if _, err := e.record(id, true); err != nil {
			return out, true, err
		}
	}
	src := sources[c.SourceIDs[0]]
	next := MemoryRecord{ID: NewMemoryRecordID(), Type: c.Type, Scope: src.Scope, Subject: c.Subject, Text: c.Text, Summary: c.Summary,
		Confidence: c.Confidence, Salience: c.Salience, Tags: appendUniqueStrings(c.Tags, "reflection-approved"),
		Source: MemorySource{Kind: "reflection", Ref: c.ID, SessionID: src.Source.SessionID}, OriginClass: MemoryOriginAgent,
		CreatedAt: actor.Now, UpdatedAt: actor.Now, Pinned: c.Pinned,
		Metadata: map[string]any{"durable": c.Durable, "reflection_candidate_id": c.ID, "reflection_source_ids": c.SourceIDs, "reflection_action": action, "reflection_reasons": c.Reasons},
	}
	status := ReflectionCandidateStatusPromoted
	if action == ReflectionActionSupersede {
		next.Supersedes = c.TargetIDs
		status = ReflectionCandidateStatusSuperseded
	}
	var predecessor MemoryRecord
	if action == ReflectionActionMerge {
		if len(c.TargetIDs) == 0 {
			return out, true, invalidGraph("reflection merge requires a target")
		}
		predecessor = sources[c.TargetIDs[0]]
		if !IsMemoryPromotionEligible(predecessor) {
			return out, true, ErrGraphForbidden
		}
		next = predecessor
		next.ID = NewMemoryRecordID()
		next.CreatedAt, next.UpdatedAt = actor.Now, actor.Now
		next.Supersedes = []string{predecessor.ID}
		next.Tags = appendUniqueStrings(append(append([]string{}, predecessor.Tags...), c.Tags...), "reflection-approved")
		if !strings.Contains(strings.ToLower(next.Text), strings.ToLower(c.Text)) && normalizedTextHash(next.Text) != normalizedTextHash(c.Text) {
			next.Text += "\n\nReflection note: " + strings.TrimSpace(c.Text)
			next.Summary = summarizeMemoryText(next.Text, 220)
			next.EmbeddingModel, next.EmbeddingVersion = "", ""
		}
		next.Confidence = maxFloat(next.Confidence, c.Confidence)
		next.Salience = maxFloat(next.Salience, c.Salience)
		next.Metadata = cloneMetadata(next.Metadata)
		if next.Metadata == nil {
			next.Metadata = make(map[string]any)
		}
		next.Metadata["durable"] = c.Durable || isDurableMemory(predecessor)
		next.Metadata["reflection_merged_candidate_id"] = c.ID
		var prior []string
		switch saved := next.Metadata["reflection_source_ids"].(type) {
		case []string:
			prior = append(prior, saved...)
		case []any:
			for _, value := range saved {
				if id, ok := value.(string); ok {
					prior = append(prior, id)
				}
			}
		}
		next.Metadata["reflection_source_ids"] = uniqueTrimmedStrings(append(prior, c.SourceIDs...))
		status = ReflectionCandidateStatusMerged
	}
	for _, source := range sources {
		next.Taint.ExternalTool = next.Taint.ExternalTool || source.Taint.ExternalTool
		next.Taint.Network = next.Taint.Network || source.Taint.Network
	}
	if root := firstNonEmpty(durableRoot, durableRootFromRecordFile(next.Source.FilePath)); root != "" && (next.Pinned || isDurableMemory(next)) {
		next.Source.FilePath = durableMemoryPath(root, next)
	}
	if predecessor.ID != "" {
		next, err = NormalizeMemoryRecord(next)
		if err == nil {
			err = e.advanceRecord(predecessor, next)
		}
	} else {
		// Evidence supplies inherited source identity. The reviewer is the actor,
		// but their unrelated review session is not the source of the result.
		inherited := actor
		inherited.SessionID = src.Source.SessionID
		if src.AgentID != "" {
			inherited.AgentID = src.AgentID
		}
		next, err = normalizeNewGraphRecord(next, inherited)
		if err == nil {
			err = e.createRecord(next)
		}
	}
	if err != nil {
		return out, true, err
	}
	next, err = e.loadRecord(next.ID)
	if err != nil {
		return out, true, err
	}
	for _, id := range c.SourceIDs {
		source := sources[id]
		if source.LineageID != next.LineageID {
			if err := e.derivedFrom(next, source, GraphSourceReflection); err != nil {
				return out, true, err
			}
		}
	}
	c.Status, c.ProposedAction, c.AppliedRecordID, c.UpdatedAt = status, action, next.ID, actor.Now
	if err := graphOneRow(tx.ExecContext(ctx, `UPDATE memory_reflection_candidates SET status=?,proposed_action=?,target_ids=?,durable=?,pinned=?,updated_at=?,applied_record_id=? WHERE id=? AND status=?`, status, action, recordJSON(c.TargetIDs), boolInt(c.Durable), boolInt(c.Pinned), actor.Now.Unix(), next.ID, c.ID, ReflectionCandidateStatusApplying)); err != nil {
		return out, true, err
	}
	if err := tx.Commit(); err != nil {
		return out, true, err
	}
	b.clearCacheLocked()
	b.maintenanceWakeup.Notify()
	return MemoryApplyReflectionResult{Candidate: c, Action: action, Applied: true, Record: &next}, true, nil
}
