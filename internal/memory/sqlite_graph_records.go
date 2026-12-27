package memory

import (
	"database/sql"
	"encoding/json"
	"math"
	"slices"
	"strings"
	"time"
)

func prepareQuarantinedRecord(r MemoryRecord, reason string) (MemoryRecord, error) {
	r.LineageID, r.PartitionKey = "", QuarantinePartitionKey
	r.Metadata = cloneMetadata(r.Metadata)
	if r.Metadata == nil {
		r.Metadata = make(map[string]any)
	}
	r.Metadata["quarantine_reason"] = reason
	return NormalizeMemoryRecord(r)
}

func normalizeNewGraphRecord(r MemoryRecord, actor GraphActor) (MemoryRecord, error) {
	if r.PartitionKey != "" && r.PartitionKey != actor.PartitionKey {
		return MemoryRecord{}, ErrGraphForbidden
	}
	if r.LineageID != "" || r.SupersededBy != "" || r.DeletedAt != nil {
		return MemoryRecord{}, invalidGraph("create cannot set lineage or retirement state")
	}
	var parts []string
	key, ok := strings.CutPrefix(actor.PartitionKey, "mg1:")
	if !ok || json.Unmarshal([]byte(key), &parts) != nil || len(parts) < 2 {
		return MemoryRecord{}, ErrGraphForbidden
	}
	if r.Scope == "" {
		r.Scope = parts[0]
	}
	if r.Scope != parts[0] {
		return MemoryRecord{}, ErrGraphForbidden
	}
	session, err := graphActorSourceSession(actor)
	if err != nil {
		return MemoryRecord{}, err
	}
	r.Source.SessionID = session
	r.AgentID = graphID(actor.AgentID)
	if agent, ok := strings.CutPrefix(actor.ID, "agent:"); ok && r.AgentID == "" {
		r.AgentID = graphID(agent)
	}
	if r.AgentID == "" && parts[0] == MemoryRecordScopeAgent && len(parts) == 3 {
		r.AgentID = parts[2]
	}
	if parts[0] == MemoryRecordScopeAgent && len(parts) == 3 && r.AgentID != parts[2] {
		return MemoryRecord{}, ErrGraphForbidden
	}
	r.PartitionKey = actor.PartitionKey
	if math.IsNaN(r.Confidence) || math.IsInf(r.Confidence, 0) || r.Confidence < 0 || r.Confidence > 1 {
		return MemoryRecord{}, invalidGraph("record confidence")
	}
	// Leave absent times absent until the transaction distinguishes a create
	// from a replay. Other fields are normalized before taking the lock.
	created, updated, valid := r.CreatedAt, r.UpdatedAt, r.ValidFrom
	normalized, err := NormalizeMemoryRecord(r)
	if err != nil {
		return MemoryRecord{}, invalidGraph(err.Error())
	}
	if actor.ManualOperator && actor.Admin {
		normalized.Confidence = r.Confidence // Zero is an explicit operator value.
		normalized.Source.Kind, normalized.Source.Ref = MemorySourceKindManual, actor.ID
	}
	normalized.CreatedAt, normalized.UpdatedAt, normalized.ValidFrom = created, updated, valid
	return normalized, nil
}

func (e *sqliteGraphExecutor) recordVisibility(r MemoryRecord) *GraphVisibility {
	// The canonical SQLite time columns are stored in seconds.
	r.ValidFrom = r.ValidFrom.Truncate(time.Second)
	if r.ValidUntil != nil {
		t := r.ValidUntil.Truncate(time.Second)
		r.ValidUntil = &t
	}
	return recordGraphVisibility(r)
}

func (e *sqliteGraphExecutor) loadRecord(id string) (MemoryRecord, error) {
	r, found, err := e.backend.readMemoryRecord(e.ctx, e.tx, id)
	if err != nil {
		return r, err
	}
	if !found || r.PartitionKey != e.actor.PartitionKey || r.LineageID == "" || r.DeletedAt != nil {
		return MemoryRecord{}, ErrGraphNotFound
	}
	return r, nil
}

// createRecord resolves the optional legacy supersedes list under the write
// lock. Only a single admitted current record can supply the edited lineage.
func (e *sqliteGraphExecutor) createRecord(r MemoryRecord) error {
	old, exists, err := e.backend.readMemoryRecord(e.ctx, e.tx, r.ID)
	if err != nil {
		return err
	}
	if exists && old.PartitionKey != r.PartitionKey {
		return ErrGraphNotFound
	}
	if blocked, err := sqliteMemoryBlocked(e.tx, r.Source.SessionID, r.ID); err != nil {
		return err
	} else if blocked {
		return ErrSessionForgotten
	}
	r, err = graphRecordCreateTimes(r, old, exists, e.actor.Now)
	if err != nil {
		return err
	}
	if exists {
		return checkGraphRecordReplay(r, old)
	}
	var targets []MemoryRecord
	for _, id := range r.Supersedes {
		if id == r.ID {
			return invalidGraph("record cannot supersede itself")
		}
		target, err := e.loadRecord(id)
		if err != nil {
			return err
		}
		if _, err := e.record(id, false); err != nil {
			return err
		}
		targets = append(targets, target)
	}
	var current []MemoryRecord
	for _, target := range targets {
		_, err := e.record(target.ID, true)
		if err == nil && target.SupersededBy == "" {
			current = append(current, target)
		} else if err != nil && err != ErrGraphNotFound {
			return err
		}
	}
	if len(current) == 1 {
		p := current[0]
		r.LineageID = p.LineageID
		// A legacy write that supplies a replacement body does not implicitly unpin.
		r.Pinned = r.Pinned || p.Pinned
		if err := e.advanceRecord(p, r); err != nil {
			return err
		}
		for _, target := range targets {
			if target.ID != p.ID {
				if err := e.supersession(r, target); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if err := e.createRecordLineage(&r); err != nil {
		return err
	}
	for _, p := range targets {
		if err := e.supersession(r, p); err != nil {
			return err
		}
	}
	return nil
}

func graphRecordCreateTimes(r, old MemoryRecord, exists bool, now time.Time) (MemoryRecord, error) {
	if r.CreatedAt.IsZero() {
		r.CreatedAt = now
		if exists {
			r.CreatedAt = old.CreatedAt
		}
	}
	if r.UpdatedAt.IsZero() {
		r.UpdatedAt = r.CreatedAt
	}
	if r.ValidFrom.IsZero() {
		r.ValidFrom = r.CreatedAt
	}
	if r.ValidUntil != nil && r.ValidUntil.Unix() <= r.ValidFrom.Unix() {
		return MemoryRecord{}, invalidGraph("record validity interval")
	}
	r.CreatedAt = recordSecond(r.CreatedAt)
	r.UpdatedAt = recordSecond(r.UpdatedAt)
	r.ValidFrom = recordSecond(r.ValidFrom)
	if r.ValidUntil != nil {
		v := recordSecond(*r.ValidUntil)
		r.ValidUntil = &v
	}
	return r, nil
}

func checkGraphRecordReplay(r, old MemoryRecord) error {
	if old.DeletedAt != nil {
		return ErrGraphNotFound
	}
	// Pin and lifecycle pointers describe a lineage, not revision content.
	old.Pinned, old.SupersededBy, old.LineageID = r.Pinned, "", ""
	old.EmbeddingModel, old.EmbeddingVersion = r.EmbeddingModel, r.EmbeddingVersion
	if recordJSON(r) != recordJSON(old) {
		return ErrGraphConflict
	}
	return nil
}

func (e *sqliteGraphExecutor) createRecordLineage(r *MemoryRecord) error {
	r.LineageID = NewMemoryRecordID()
	var at, by any
	if r.Pinned {
		at, by = e.actor.Now.UnixMilli(), e.actor.ID
	}
	if err := e.insert(`INSERT INTO memory_lineages(id,partition_key,head_record_id,pinned,pinned_at,pinned_by,created_at) VALUES(?,?,?,?,?,?,?)`, r.LineageID, r.PartitionKey, r.ID, r.Pinned, at, by, e.actor.Now.UnixMilli()); err != nil {
		return err
	}
	if err := e.insertRecord(*r); err != nil {
		return err
	}
	e.changed("lineage", r.LineageID, nil, e.recordVisibility(*r))
	return nil
}

func (e *sqliteGraphExecutor) insertRecord(r MemoryRecord) error {
	if blocked, err := sqliteMemoryBlocked(e.tx, r.Source.SessionID, r.ID); err != nil {
		return err
	} else if blocked {
		return ErrSessionForgotten
	}
	var denied bool
	if err := e.row(`SELECT EXISTS(SELECT 1 FROM memory_graph_denials WHERE (kind='record' AND id=?1) OR (kind='lineage' AND id=?2)
	UNION ALL SELECT 1 FROM memory_graph_scoped_denials WHERE partition_key=?3 AND ((kind='record' AND id=?1) OR (kind='lineage' AND id=?2) OR (kind='session' AND id=?4)))`, r.ID, r.LineageID, r.PartitionKey, r.Source.SessionID).Scan(&denied); err != nil {
		return err
	}
	if denied {
		return ErrGraphNotFound
	}
	changed, err := e.backend.writeMemoryRecordWithExecutor(e.tx, r)
	if err != nil {
		return err
	}
	if !changed {
		return ErrGraphConflict
	}
	if err := bumpMemoryWriteCounters(e.tx, 1); err != nil {
		return err
	}
	e.changed("record", r.ID, nil, e.recordVisibility(r))
	return nil
}

func (e *sqliteGraphExecutor) reviseRecord(id string, patch map[string]any) (MemoryRecord, error) {
	old, err := e.loadRecord(id)
	if err != nil {
		return MemoryRecord{}, err
	}
	if _, err := e.record(id, false); err != nil {
		return MemoryRecord{}, err
	}
	var head sql.NullString
	if err := e.row(`SELECT head_record_id FROM memory_lineages WHERE id=? AND partition_key=? AND retired_at IS NULL`, old.LineageID, old.PartitionKey).Scan(&head); err != nil {
		return MemoryRecord{}, graphMissing(err)
	}
	if head.String != id || old.SupersededBy != "" {
		return MemoryRecord{}, ErrGraphConflict
	}
	next, versioned, pinned, err := prepareGraphRecordRevision(old, patch, e.actor)
	if err != nil {
		return MemoryRecord{}, err
	}
	if versioned {
		if err := e.advanceRecord(old, next); err != nil {
			return MemoryRecord{}, err
		}
	} else if pinned != old.Pinned {
		if err := e.pinRecord(old.LineageID, pinned); err != nil {
			return MemoryRecord{}, err
		}
		next = old
		next.Pinned = pinned
		e.changed("lineage", old.LineageID, e.recordVisibility(old), e.recordVisibility(next))
		if err := bumpMemoryWriteCounters(e.tx, 1); err != nil {
			return MemoryRecord{}, err
		}
	} else {
		next = old
	}
	return next, nil
}

func prepareGraphRecordRevision(old MemoryRecord, patch map[string]any, actor GraphActor) (MemoryRecord, bool, bool, error) {
	var explicitConfidence *float64
	for key, value := range patch {
		switch strings.ToLower(strings.TrimSpace(key)) {
		case "scope":
			if scope, ok := value.(string); !ok || strings.ToLower(strings.TrimSpace(scope)) != old.Scope {
				return MemoryRecord{}, false, false, invalidGraph("patch cannot change partition")
			}
		case "lineage_id", "partition_key", "source", "source_session_id", "owner", "agent_id", "workspace_id", "session_id":
			return MemoryRecord{}, false, false, invalidGraph("patch cannot change partition or lineage")
		case "confidence":
			f, ok := anyFloat(value)
			if !ok || !(f >= 0 && f <= 1) {
				return MemoryRecord{}, false, false, invalidGraph("record confidence")
			}
			explicitConfidence = &f
		}
	}
	next := old
	applyRecordPatch(&next, patch)
	manual := actor.ManualOperator && actor.Admin
	oldDurable := hasDurableMetadata(old)
	newDurable := oldDurable
	if manual {
		if d, ok := patch["durable"].(bool); ok && d != oldDurable {
			newDurable = d
			next.Metadata = cloneMetadata(old.Metadata)
			if next.Metadata == nil {
				next.Metadata = make(map[string]any)
			}
			next.Metadata["durable"] = d
		}
		if strings.TrimSpace(next.Text) != old.Text {
			next.Summary = ""
		}
	}
	pinned := next.Pinned
	next.Pinned = old.Pinned
	// Do not turn an empty/lineage-only patch into a new version just
	// because a legacy version predates defaults for otherwise untouched fields.
	if next.Text == old.Text && next.Summary == old.Summary && next.Type == old.Type &&
		next.Subject == old.Subject && next.Confidence == old.Confidence && slices.Equal(next.Tags, old.Tags) && newDurable == oldDurable {
		return old, false, pinned, nil
	}
	next, err := NormalizeMemoryRecord(next)
	if err != nil {
		return MemoryRecord{}, false, false, invalidGraph(err.Error())
	}
	next.Confidence = old.Confidence
	if explicitConfidence != nil {
		next.Confidence = *explicitConfidence
	}
	// Only revision content participates in the normalized no-op check.
	versioned := next.Text != old.Text || next.Summary != old.Summary || next.Type != old.Type || next.Subject != old.Subject || next.Confidence != old.Confidence || !slices.Equal(next.Tags, old.Tags) || newDurable != oldDurable
	if versioned {
		if next.AgentID == "" {
			next.AgentID = graphID(actor.AgentID)
		}
		if manual {
			// Keep trusted session attribution and taint; only the new version's
			// author/source class changes. The predecessor retains its provenance.
			next.Source.Kind, next.Source.Ref = MemorySourceKindManual, actor.ID
		}
		next.ID = NewMemoryRecordID()
		next.CreatedAt = actor.Now.UTC().Truncate(time.Second)
		next.UpdatedAt = next.CreatedAt
		next.Supersedes = []string{old.ID}
		next.Pinned = pinned
		if next.Text != old.Text {
			next.EmbeddingModel, next.EmbeddingVersion = "", ""
		}
	}
	return next, versioned, pinned, nil
}

func (e *sqliteGraphExecutor) pinRecord(lineage string, pinned bool) error {
	return graphOneRow(e.tx.ExecContext(e.ctx, `UPDATE memory_lineages SET pinned=?,pinned_at=?,pinned_by=? WHERE id=?`, pinned, e.actor.Now.UnixMilli(), e.actor.ID, lineage))
}

func (e *sqliteGraphExecutor) advanceRecord(old, next MemoryRecord) error {
	if err := e.insertRecord(next); err != nil {
		return err
	}
	if err := graphOneRow(e.tx.ExecContext(e.ctx, `UPDATE memory_lineages SET head_record_id=? WHERE id=? AND head_record_id=? AND retired_at IS NULL`, next.ID, old.LineageID, old.ID)); err != nil {
		return err
	}
	if err := graphOneRow(e.tx.ExecContext(e.ctx, `UPDATE memory_records SET superseded_by=? WHERE id=? AND COALESCE(superseded_by,'')='' AND deleted_at IS NULL`, next.ID, old.ID)); err != nil {
		return err
	}
	if err := e.exec(`DELETE FROM chunks WHERE id=?`, old.ID); err != nil {
		return err
	}
	if next.Pinned != old.Pinned {
		if err := e.pinRecord(old.LineageID, next.Pinned); err != nil {
			return err
		}
	}
	e.changed("record", old.ID, e.recordVisibility(old), nil)
	e.changed("lineage", old.LineageID, e.recordVisibility(old), e.recordVisibility(next))
	return e.supersession(next, old)
}

func (e *sqliteGraphExecutor) supersession(next, old MemoryRecord) error {
	return e.putLink(graphSupersession(next, old, e.actor))
}

func graphSupersession(next, old MemoryRecord, actor GraphActor) PutGraphLink {
	id := StableMemoryRecordID("graph-supersedes", next.ID, old.ID)
	revision := StableMemoryRecordID("graph-supersedes-revision", id)
	l := MemoryLink{LinkID: id, PartitionKey: next.PartitionKey, Kind: LinkSupersedes, SrcLineageID: next.LineageID, DstLineageID: old.LineageID, Producer: actor.ID, AssertionKey: id, HeadRevisionID: revision}
	p := GraphProvenance{SourceClass: GraphSourceLineage, ActorID: actor.ID, AssertionKey: id, Evidence: []GraphEvidence{{next.ID, EvidenceSource}, {old.ID, EvidenceTarget}}}
	r := MemoryLinkRevision{LinkID: id, RevisionID: revision, State: LinkActive, Confidence: 1, CreatedAt: graphTime(actor.Now), Provenance: p, Taint: MemoryTaint{ExternalTool: next.Taint.ExternalTool || old.Taint.ExternalTool, Network: next.Taint.Network || old.Taint.Network}}
	return PutGraphLink{Link: l, Revision: r}
}

func (e *sqliteGraphExecutor) derivedFrom(result, source MemoryRecord, producer GraphSourceClass) error {
	return e.putLink(graphDerivation(result, source, producer, e.actor))
}

func graphDerivation(result, source MemoryRecord, producer GraphSourceClass, actor GraphActor) PutGraphLink {
	id := StableMemoryRecordID("graph-derived-from", string(producer), result.ID, source.ID)
	revision := StableMemoryRecordID("graph-derived-from-revision", id)
	return PutGraphLink{
		Link: MemoryLink{LinkID: id, PartitionKey: result.PartitionKey, Kind: LinkDerivedFrom, SrcLineageID: result.LineageID, DstLineageID: source.LineageID, Producer: actor.ID, AssertionKey: id, HeadRevisionID: revision},
		Revision: MemoryLinkRevision{LinkID: id, RevisionID: revision, State: LinkActive, Confidence: 1, CreatedAt: graphTime(actor.Now), Taint: result.Taint,
			Provenance: GraphProvenance{SourceClass: producer, ActorID: actor.ID, AssertionKey: id, Evidence: []GraphEvidence{{result.ID, EvidenceSource}, {source.ID, EvidenceTarget}}}},
	}
}

func (e *sqliteGraphExecutor) forgetRecord(id, mode string) error {
	r, found, err := e.backend.readMemoryRecord(e.ctx, e.tx, id)
	if err != nil {
		return err
	}
	if !found || r.PartitionKey != e.actor.PartitionKey || r.LineageID == "" {
		return ErrGraphNotFound
	}
	var before *GraphVisibility
	if e.backend.graphCommits.enabled() {
		admitted, found, err := e.backend.readMemoryRecordWhere(e.ctx, e.tx, id, " AND NOT "+memoryRecordForgottenHistorySQL)
		blocked, blockErr := sqliteMemoryBlocked(e.tx, r.Source.SessionID, r.ID)
		if found && err == nil && blockErr == nil && !blocked {
			before = e.recordVisibility(admitted)
		}
	} else {
		before = e.recordVisibility(r)
	}
	if r.DeletedAt != nil && mode != "local_only" {
		return nil
	}
	retired, err := e.tx.ExecContext(e.ctx, `UPDATE memory_lineages SET retired_at=? WHERE id=? AND head_record_id=? AND retired_at IS NULL`, e.actor.Now.UnixMilli(), r.LineageID, r.ID)
	if err != nil {
		return err
	}
	count, err := retired.RowsAffected()
	if err != nil {
		return err
	}
	e.receipt.LineageForgotten = count != 0
	e.syncForget = syncForget{records: map[string]bool{id: true}, localOnly: mode == "local_only"}
	if mode == "local_only" {
		if err := e.purgeGraphRecord(r); err != nil {
			return err
		}
	} else {
		refs, err := readSQLiteWorkRefSet(e.ctx, e.tx, sqliteForgottenVersionWorkRefs, id, r.LineageID)
		if err != nil {
			return err
		}
		if err := dropSQLiteWorkRefs(e.ctx, e.tx, refs); err != nil {
			return err
		}
		if err := e.exec(`UPDATE memory_records SET deleted_at=? WHERE id=?`, e.actor.Now.Unix(), id); err != nil {
			return err
		}
		if err := e.exec(`DELETE FROM chunks WHERE id=?`, id); err != nil {
			return err
		}

	}
	w := recordForgetWork(e.ctx, e.backend.path, r, mode, e.actor.Now)
	if err := e.exec(`INSERT INTO memory_graph_work(kind,work_key,payload_json,due_at,refs_json) VALUES(?,?,?,?,?) ON CONFLICT(kind,work_key) DO UPDATE SET payload_json=excluded.payload_json, due_at=excluded.due_at, refs_json=excluded.refs_json`, w.Kind, w.Key, string(w.Payload), w.DueAt.UnixMilli(), workRefsJSON(w.Refs)); err != nil {
		return err
	}
	if err := bumpMemoryWriteCounters(e.tx, 1); err != nil {
		return err
	}
	e.changed("record", id, before, nil)
	return nil
}

func (e *sqliteGraphExecutor) purgeGraphRecord(r MemoryRecord) error {
	// Retain no assertion data, only identity edges for later session erasure.
	if err := e.exec(`INSERT OR IGNORE INTO memory_graph_erasure_edges
	SELECT 'session',source_session_id,id FROM memory_records WHERE id=?1 AND source_session_id<>''
	UNION SELECT 'session',session_id,record_id FROM memory_sources WHERE record_id=?1 AND session_id<>''
	UNION SELECT 'session',session_id,id FROM chunks WHERE id=?1 AND session_id<>''
	UNION SELECT 'record',?1,id FROM memory_records WHERE lineage_id=?2 AND id<>?1
	UNION SELECT 'record',id,?1 FROM memory_records WHERE lineage_id=?2 AND id<>?1
	UNION SELECT 'record',dep.record_id,derived.record_id FROM memory_graph_links l
	JOIN memory_graph_link_revisions v ON v.link_id=l.link_id
	JOIN memory_graph_evidence dep ON dep.object_kind='link' AND dep.revision_id=v.revision_id AND dep.role IN ('target','support')
	JOIN memory_graph_evidence derived ON derived.object_kind='link' AND derived.revision_id=v.revision_id AND derived.role='source'
	WHERE l.kind='derived_from' AND (dep.record_id=?1 OR derived.record_id=?1 OR EXISTS(SELECT 1 FROM memory_lineages head WHERE head.id=?2 AND head.head_record_id=?1 AND (head.id=l.src_lineage_id OR head.id=l.dst_lineage_id)))
	UNION SELECT 'record',t.memory_id,c.id FROM recall_tracking t JOIN chunks c ON c.id=t.promoted_to AND c.source='promotion'
	WHERE t.memory_id=?1 OR c.id=?1`, r.ID, r.LineageID); err != nil {
		return err
	}
	if err := e.exec(`INSERT OR IGNORE INTO forgotten_records(id) VALUES(?)`, r.ID); err != nil {
		return err
	}
	return purgeSQLiteForgottenRows(e.ctx, e.tx, e.actor.Now)
}
