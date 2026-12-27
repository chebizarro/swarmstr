package memory

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"strings"
)

var errSyncReceiveDeclined = errors.New("sync receive declined at staging capacity")

// sqliteSyncReceive hydrates only rows read by the reducer, retaining their
// originals for the delta writer. Both the reads and the delta are within
// one immediate transaction; a declined admission writes nothing.
type sqliteSyncReceive struct {
	sqliteGraphExecutor
	backend   *SQLiteBackend
	old, next *syncReplica
	seen      map[string]map[string]bool
	err       error
}

func (b *SQLiteBackend) syncReceiveTransaction(ctx context.Context, space MemorySpace, fn func(*syncReplica) error) error {
	err := b.syncReceiveDelta(ctx, space, fn)
	if errors.Is(err, errSyncReceiveDeclined) {
		return nil
	}
	return err
}

const sqliteSyncPendingCount = `SELECT coalesce((SELECT pending_count FROM memory_graph_sync_staging WHERE space=?),0)`

func (b *SQLiteBackend) syncStagingFull(ctx context.Context, space MemorySpace) (bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.db == nil {
		return false, os.ErrClosed
	}
	var n int
	err := b.db.QueryRowContext(ctx, sqliteSyncPendingCount, space.key()).Scan(&n)
	return n >= syncPendingLimit, err
}

func (b *SQLiteBackend) syncReceiveDelta(ctx context.Context, space MemorySpace, fn func(*syncReplica) error) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.db == nil {
		return os.ErrClosed
	}
	if b.authorityLock == nil {
		return &GraphUnavailableError{"read-only authority"}
	}
	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	old := newSyncReplica(space, newJSONGraphSnapshot())
	next := newSyncReplica(space, newJSONGraphSnapshot())
	old.graph.sqliteDraft, next.graph.sqliteDraft = true, true
	old.graph.denials = map[[2]string]bool{}
	next.graph.denials = map[[2]string]bool{}
	l := &sqliteSyncReceive{sqliteGraphExecutor: sqliteGraphExecutor{ctx: ctx, tx: tx, backend: b}, backend: b, old: old, next: next, seen: map[string]map[string]bool{}}
	next.load = l
	if err := l.row(sqliteSyncPendingCount, space.key()).Scan(&next.pendingBase); err != nil {
		return err
	}
	err = fn(next)
	if l.err != nil {
		return l.err
	}
	if err != nil {
		return err
	}
	if err := dropSQLiteWorkRefs(ctx, tx, next.graph.revokedWorkRefs); err != nil {
		return err
	}
	if err := writeSQLiteSignerWork(ctx, tx, old.graph.SyncSignerWork, next.graph.SyncSignerWork); err != nil {
		return err
	}
	if err := writeSQLiteSyncLedger(ctx, tx, old, next); err != nil {
		return err
	}
	graph := !reflect.DeepEqual(old.graph, next.graph)
	var publish func()
	if graph {
		var witnesses []graphAdmission
		observe := b.graphCommits.enabled()
		if observe {
			witnesses = l.syncAdmissions(old.graph, next.graph)
		}
		if err := b.writeSyncGraph(ctx, tx, old.graph, next.graph, true); err != nil {
			return err
		}
		if observe {
			publish = b.graphCommits.stamp(append(witnesses, l.syncAdmissions(next.graph, old.graph)...))
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	b.mu.afterCommit(publish)
	if graph {
		b.clearCacheLocked()
		b.maintenanceWakeup.Notify()
	}
	return nil
}

// Capture admissions against the authority on each side of the same write.
// The draft identifies changed objects; dependencies are read via SQL, not
// inferred from omissions in the partial draft.
func (l *sqliteSyncReceive) syncAdmissions(here, other *jsonGraphSnapshot) (w []graphAdmission) {
	lookup := l.sqliteGraphExecutor.admissionLookup
	records := map[string]bool{}
	for id, r := range here.Records {
		if !reflect.DeepEqual(r, other.Records[id]) || !reflect.DeepEqual(here.Lineages[r.LineageID], other.Lineages[r.LineageID]) {
			records[id] = true
		}
	}
	for id, v := range here.Lineages {
		if v.HeadRecordID != "" && !reflect.DeepEqual(v, other.Lineages[id]) {
			records[v.HeadRecordID] = true
		}
	}
	for id := range records {
		r, ok, err := l.backend.readMemoryRecordWhere(l.ctx, l.tx, id, " AND NOT "+memoryRecordForgottenHistorySQL)
		if err != nil || !ok || r.DeletedAt != nil {
			continue
		}
		if _, current := lookup(id, false); current || r.SupersededBy != "" {
			w = captureAdmission(w, "record", l.recordVisibility(r), lookup)
		}
	}
	for id, v := range here.Links {
		if other.Links[id].HeadRevisionID != v.HeadRevisionID {
			w = captureAdmission(w, "link", l.linkVisibility(v, here.LinkRevisions[v.HeadRevisionID]), lookup)
		}
	}
	for id, m := range here.Mentions {
		if m.HeadAssignmentID == "" || reflect.DeepEqual(m, other.Mentions[id]) {
			continue
		}
		a, err := scanGraphAssignment(l.row(selectGraphAssignment, m.HeadAssignmentID))
		if err == nil && a.EntityID != "" {
			w = captureAdmission(w, "entity", l.entityAdmissionVisibility(m, a), lookup)
		}
	}
	return w
}

func (l *sqliteSyncReceive) first(group, id string) bool {
	if l.err != nil {
		return false
	}
	if l.seen[group] == nil {
		l.seen[group] = map[string]bool{}
	}
	if l.seen[group][id] {
		return false
	}
	l.seen[group][id] = true
	return true
}

func syncReceiveRows[T any](l *sqliteSyncReceive, scan func(graphRow) (T, error), visit func(T), query string, args ...any) {
	if l.err != nil {
		return
	}
	rows, err := l.tx.QueryContext(l.ctx, query, args...)
	if err != nil {
		l.err = err
		return
	}
	defer rows.Close()
	for rows.Next() {
		v, err := scan(rows)
		if err != nil {
			l.err = err
			return
		}
		visit(v)
	}
	if l.err == nil {
		l.err = rows.Err()
	}
}

const syncEventSelect = `SELECT space,event_id,event_kind,created_at,disposition,event_json FROM memory_graph_sync_events WHERE space=?`
const syncOpSelect = `SELECT envelope_json FROM memory_graph_sync_operations WHERE space=?`
const syncObjectSelect = `SELECT space,kind,object_id,coalesce(local_id,''),coalesce(address,''),coalesce(workspace_id,''),revoked FROM memory_graph_sync_objects WHERE space=?`
const syncLineageSelect = `SELECT id,partition_key,coalesce(head_record_id,''),pinned,pinned_at,coalesce(pinned_by,''),created_at,retired_at FROM memory_lineages WHERE id=?`

func (l *sqliteSyncReceive) event(id string) {
	if l.first("event", id) {
		syncReceiveRows(l, syncScanEvent, func(v SyncStoredEvent) { l.old.events[id] = v; l.next.events[id] = v }, syncEventSelect+` AND event_id=?`, l.next.space.key(), id)
	}
}

func syncScanOperation(row graphRow) (v syncStoredOperation, err error) {
	var raw []byte
	if err = row.Scan(&raw); err == nil {
		err = json.Unmarshal(raw, &v)
	}
	return
}

func (l *sqliteSyncReceive) readOps(where string, args ...any) {
	var found []syncStoredOperation
	syncReceiveRows(l, syncScanOperation, func(v syncStoredOperation) { found = append(found, v) }, syncOpSelect+where, append([]any{l.next.space.key()}, args...)...)
	for _, v := range found {
		if l.first("op-row", v.ID) {
			l.old.ops[v.ID] = v
			l.next.ops[v.ID] = v
			if v.MentionID != "" {
				l.next.mentionAliases[v.Op.ObjectID] = v.MentionID
			}
			l.event(v.Order.ID.Hex())
			l.pending(v.ID)
		}
	}
}

func (l *sqliteSyncReceive) operation(id string) {
	if l.next.ops[id].ID == "" && l.first("op-id", id) {
		l.readOps(` AND operation_id=?`, id)
	}
}

func (l *sqliteSyncReceive) competitors(kind, id string) {
	if !l.first("competitor:"+kind, id) {
		return
	}
	switch kind {
	case "head":
		if id == "" {
			l.readOps(` AND object_kind='head' AND json_extract(envelope_json,'$.head_lineage') IS NULL AND state='applied'`)
		} else {
			l.readOps(` AND json_extract(envelope_json,'$.head_lineage')=? AND state IN ('applied','revoked')`, id)
		}
	case "mention":
		l.readOps(` AND object_kind='mention' AND json_extract(envelope_json,'$.mention_local_id')=? AND state='applied'`, id)
	default:
		l.readOps(` AND object_kind=? AND object_id=? AND state='applied'`, kind, id)
	}
}

func scanSyncString(row graphRow) (v string, err error) { err = row.Scan(&v); return }

func (l *sqliteSyncReceive) pending(id string) {
	if !l.first("pending", id) {
		return
	}
	syncReceiveRows(l, scanSyncString, func(dep string) { l.old.addPending(id, dep); l.next.addPending(id, dep) }, `SELECT missing_object_id FROM memory_graph_sync_pending WHERE space=? AND operation_id=?`, l.next.space.key(), id)
	if len(l.next.pendingOps[id]) != 0 {
		l.next.pendingBase--
	}
}

func (l *sqliteSyncReceive) waiters(dep string) {
	if !l.first("waiters", dep) {
		return
	}
	var ids []string
	syncReceiveRows(l, scanSyncString, func(id string) { ids = append(ids, id) }, `SELECT operation_id FROM memory_graph_sync_pending WHERE space=? AND missing_object_id=?`, l.next.space.key(), dep)
	for _, id := range ids {
		l.operation(id)
	}
}

func (l *sqliteSyncReceive) drained() bool {
	for dep, ids := range l.old.pending {
		for id := range ids {
			if !l.next.pending[dep][id] {
				return true
			}
		}
	}
	return false
}

func syncScanObject(row graphRow) (v SyncObject, err error) {
	err = row.Scan(&v.Space, &v.Kind, &v.ObjectID, &v.LocalID, &v.Address, &v.WorkspaceID, &v.Revoked)
	return
}

func (l *sqliteSyncReceive) readObjects(where string, args ...any) {
	syncReceiveRows(l, syncScanObject, func(v SyncObject) {
		ref := SyncRef{v.Kind, v.ObjectID}
		if _, ok := l.old.objects[ref]; !ok {
			l.old.objects[ref] = v
			if _, ok := l.next.objects[ref]; !ok {
				l.next.objects[ref] = v
			}
		}
	}, syncObjectSelect+where, append([]any{l.next.space.key()}, args...)...)
}

func (l *sqliteSyncReceive) object(kind, id string) {
	if id == "" || !l.first("object:"+kind, id) {
		return
	}
	l.readObjects(` AND kind=? AND object_id=?`, kind, id)
	if kind == "mention" {
		l.readOps(` AND object_kind='mention' AND object_id=? AND json_extract(envelope_json,'$.mention_local_id') IS NOT NULL`, id)
	}
}

func (l *sqliteSyncReceive) denial(part, kind, id string) bool {
	if id == "" || l.err != nil {
		return false
	}
	var ok bool
	if part != "" {
		l.err = l.row(`SELECT EXISTS(SELECT 1 FROM memory_graph_scoped_denials WHERE partition_key=? AND kind=? AND id=?)`, part, kind, id).Scan(&ok)
	} else if kind == "record" {
		l.err = l.row(`SELECT EXISTS(SELECT 1 FROM memory_graph_denials WHERE kind=? AND id=? UNION ALL SELECT 1 FROM forgotten_records WHERE id=?)`, kind, id, id).Scan(&ok)
	} else {
		l.err = l.row(`SELECT EXISTS(SELECT 1 FROM memory_graph_denials WHERE kind=? AND id=?)`, kind, id).Scan(&ok)
	}
	return ok
}

func (l *sqliteSyncReceive) lineage(id string) {
	if id == "" || !l.first("lineage", id) {
		return
	}
	syncReceiveRows(l, scanDurableLineage, func(v MemoryLineage) {
		l.old.graph.Lineages[id] = v
		if l.next.graph.Lineages[id].ID == "" {
			l.next.graph.Lineages[id] = v
		}
	}, syncLineageSelect, id)
}

func (l *sqliteSyncReceive) records(column, id string) {
	if id == "" || !l.first("record:"+column, id) {
		return
	}
	rows, err := l.tx.QueryContext(l.ctx, memoryRecordSelectSQL("")+` FROM memory_records r WHERE r.lineage_id<>'' AND r.`+column+`=?`, id)
	if err != nil {
		l.err = err
		return
	}
	defer rows.Close()
	records, _ := l.backend.scanMemoryRecordRows(rows)
	l.err = rows.Err()
	for _, v := range records {
		if _, ok := l.old.graph.Records[v.ID]; !ok {
			l.old.graph.Records[v.ID] = v
		}
		if _, ok := l.next.graph.Records[v.ID]; !ok {
			l.next.graph.Records[v.ID] = v
		}
	}
}

func (l *sqliteSyncReceive) signerWork(id string) {
	if !l.first("signer", id) {
		return
	}
	syncReceiveRows(l, func(row graphRow) (v syncSignerWork, err error) {
		var raw []byte
		if err = row.Scan(&raw); err == nil {
			err = json.Unmarshal(raw, &v)
		}
		return
	}, func(v syncSignerWork) {
		l.old.graph.SyncSignerWork = append(l.old.graph.SyncSignerWork, v)
		l.next.graph.SyncSignerWork = append(l.next.graph.SyncSignerWork, v)
		l.next.graph.indexSignerWork()
	}, `SELECT work_json FROM memory_graph_sync_signer WHERE space=? AND id=?`, l.next.space.key(), id)
}

func (e sqliteGraphExecutor) refreshSyncAliases(old, s *jsonGraphSnapshot) error {
	mentions := map[string]bool{}
	for id, m := range s.Mentions {
		if p := old.Mentions[id]; p.ID == "" || p.HeadAssignmentID != m.HeadAssignmentID {
			mentions[id] = true
		}
	}
	records := map[string]bool{}
	for id, r := range s.Records {
		if p := old.Records[id]; (p.DeletedAt == nil) != (r.DeletedAt == nil) {
			records[id] = true
		}
	}
	for id, v := range s.Lineages {
		if p := old.Lineages[id]; (p.RetiredAt == nil) == (v.RetiredAt == nil) {
			continue
		}
		rows, err := e.tx.QueryContext(e.ctx, `SELECT id FROM memory_records WHERE lineage_id=?`, id)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id string
			if err = rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			records[id] = true
		}
		rows.Close()
		if err = rows.Err(); err != nil {
			return err
		}
	}
	for id := range records {
		rows, err := e.tx.QueryContext(e.ctx, `SELECT id FROM memory_graph_mentions WHERE record_id=? UNION SELECT a.mention_id FROM memory_graph_evidence ev JOIN memory_graph_assignments a ON a.revision_id=ev.revision_id WHERE ev.record_id=? AND ev.object_kind='assignment'`, id, id)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id string
			if err = rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			mentions[id] = true
		}
		rows.Close()
		if err = rows.Err(); err != nil {
			return err
		}
	}
	for id := range mentions {
		if err := e.exec(`DELETE FROM memory_graph_aliases WHERE mention_id=?`, id); err != nil {
			return err
		}
		if err := e.exec(`INSERT INTO memory_graph_aliases
		 SELECT a.entity_id,m.id,m.normalized_label,m.label FROM memory_graph_mentions m
		 JOIN memory_graph_assignments a ON m.head_assignment_id=a.revision_id
		 JOIN memory_records r ON r.id=m.record_id JOIN memory_lineages l ON l.id=r.lineage_id
		 WHERE m.id=? AND a.entity_id IS NOT NULL AND r.deleted_at IS NULL AND l.retired_at IS NULL
		 AND NOT EXISTS(SELECT 1 FROM memory_graph_evidence ev JOIN memory_records dep ON dep.id=ev.record_id
		 JOIN memory_lineages dl ON dl.id=dep.lineage_id WHERE ev.object_kind='assignment' AND ev.revision_id=a.revision_id
		 AND (dep.deleted_at IS NOT NULL OR dl.retired_at IS NOT NULL))`, id); err != nil {
			return err
		}
	}
	return nil
}

func (l *sqliteSyncReceive) versionHistory(id string) {
	if !l.first("version-history", id) {
		return
	}
	l.readOps(` AND object_kind='version' AND object_id=? AND state IN ('applied','conflict')`, id)
	l.readOps(` AND object_kind='head' AND json_extract(envelope_json,'$.head_version')=? AND state IN ('applied','conflict')`, id)
}

func (l *sqliteSyncReceive) entity(id string) {
	if !l.first("entity", id) {
		return
	}
	syncReceiveRows(l, scanGraphEntity, func(v MemoryEntity) { l.old.graph.Entities[v.ID] = v; l.next.graph.Entities[v.ID] = v }, selectGraphEntity, id)
}

func (l *sqliteSyncReceive) readMentions(query string, args ...any) {
	syncReceiveRows(l, scanGraphMention, func(v MemoryMention) {
		if _, ok := l.old.graph.Mentions[v.ID]; !ok {
			l.old.graph.Mentions[v.ID] = v
			if _, ok := l.next.graph.Mentions[v.ID]; !ok {
				l.next.graph.Mentions[v.ID] = v
			}
		}
	}, query, args...)
}

func (l *sqliteSyncReceive) mention(id string) {
	if id != "" && l.first("mention", id) {
		l.readMentions(selectGraphMention, id)
	}
}

func (l *sqliteSyncReceive) evidence(kind, id string) {
	if !l.first("evidence:"+kind, id) {
		return
	}
	syncReceiveRows(l, func(row graphRow) (v jsonGraphEvidence, err error) {
		err = row.Scan(&v.ObjectKind, &v.RevisionID, &v.RecordID, &v.Role)
		return
	}, func(v jsonGraphEvidence) {
		l.old.graph.Evidence = append(l.old.graph.Evidence, v)
		l.next.graph.Evidence = append(l.next.graph.Evidence, v)
	}, `SELECT object_kind,revision_id,record_id,role FROM memory_graph_evidence WHERE object_kind=? AND revision_id=?`, kind, id)
}

func (l *sqliteSyncReceive) link(id string) {
	if !l.first("link", id) {
		return
	}
	syncReceiveRows(l, scanGraphLink, func(v MemoryLink) { l.old.graph.Links[id] = v; l.next.graph.Links[id] = v }, selectGraphLink, id)
	if rev := l.next.graph.Links[id].HeadRevisionID; rev != "" {
		syncReceiveRows(l, scanGraphLinkRevision, func(v MemoryLinkRevision) { l.old.graph.LinkRevisions[rev] = v; l.next.graph.LinkRevisions[rev] = v }, selectGraphLinkRevision, rev)
	}
}

func (l *sqliteSyncReceive) referencing(id string) []string {
	var ids []string
	syncReceiveRows(l, scanSyncString, func(id string) { ids = append(ids, id) }, `SELECT operation_id FROM memory_graph_sync_operation_refs WHERE space=? AND object_id=?`, l.next.space.key(), id)
	for _, id := range ids {
		l.operation(id)
	}
	return ids
}

func (l *sqliteSyncReceive) assignment(id string) {
	if id == "" || !l.first("assignment", id) {
		return
	}
	l.readAssignments(selectGraphAssignment, id)
}

func (l *sqliteSyncReceive) readAssignments(query string, args ...any) {
	syncReceiveRows(l, scanGraphAssignment, func(v MentionAssignment) {
		if _, ok := l.old.graph.Assignments[v.RevisionID]; !ok {
			l.old.graph.Assignments[v.RevisionID] = v
			if _, ok := l.next.graph.Assignments[v.RevisionID]; !ok {
				l.next.graph.Assignments[v.RevisionID] = v
			}
		}
	}, query, args...)
}

func (l *sqliteSyncReceive) assignmentsForObject(kind, id string) {
	column := "entity_id"
	if kind == "entity_decision" {
		column = "decision_id"
	}
	l.readAssignments(syncSelectWhere(selectGraphAssignment, column+"=?"), id)
}

func (l *sqliteSyncReceive) assignmentOps(id string) {
	if id == "" || !l.first("assignment-ops", id) {
		return
	}
	l.readObjects(` AND kind='assignment' AND local_id=?`, id)
	for ref, v := range l.next.objects {
		if ref.Kind == "assignment" && v.LocalID == id {
			l.referencing(ref.ID)
		}
	}
}

func (l *sqliteSyncReceive) mentionAssignments(id string) {
	l.mention(id)
	if l.first("mention-assignments", id) {
		l.readAssignments(syncSelectWhere(selectGraphAssignment, "mention_id=?"), id)
		for aid, a := range l.next.graph.Assignments {
			if a.MentionID == id {
				l.assignmentOps(aid)
			}
		}
	}
}

func (l *sqliteSyncReceive) decision(id string) {
	if !l.first("decision", id) {
		return
	}
	syncReceiveRows(l, scanGraphDecision, func(v EntityDecision) { l.old.graph.Decisions[id] = v; l.next.graph.Decisions[id] = v }, selectGraphDecision, id)
}

func (l *sqliteSyncReceive) linkWork(id string, refs map[GraphWorkRef]bool) {
	l.link(id)
	syncReceiveRows(l, scanSyncString, func(id string) { refs[GraphWorkRef{"link_revision", id}] = true }, `SELECT revision_id FROM memory_graph_link_revisions WHERE link_id=?`, id)
}

func (l *sqliteSyncReceive) prepare(body syncLogBody, id string) error {
	switch v := body.(type) {
	case *SyncEntity:
		l.entity(id)
	case *SyncMention:
		l.mention(id)
		record := l.next.mapped("version", v.VersionID)
		if l.first("mention-span", id) {
			l.readMentions(syncSelectWhere(selectGraphMention, `record_id=? AND byte_start=? AND byte_end=? AND kind=?`), record, v.ByteStart, v.ByteEnd, v.Kind)
		}
	case *SyncLink:
		l.link(id)
	}
	return l.err
}

// Stored portable identities need not match the current endpoints or evidence.
// Index the revision provenance, not the private producer/key on the link row.
const sqliteSuppressionProducer = `json_extract(r.provenance_json,'$.source_class')`
const sqliteSuppressionKey = `json_extract(r.provenance_json,'$.assertion_key')`
const sqliteSuppressionHeads = `SELECT g.link_id FROM memory_graph_link_revisions AS r
	CROSS JOIN memory_graph_links AS g ON g.link_id=r.link_id AND g.head_revision_id=r.revision_id
	WHERE r.state<>'removed' AND g.partition_key=? AND ` + sqliteSuppressionProducer + `=?`

func (l *sqliteSyncReceive) suppressionLinks(part string, v *SyncLink, wireID string) {
	var ids []string
	add := func(id string) { ids = append(ids, id) }
	syncReceiveRows(l, scanSyncString, add, sqliteSuppressionHeads+` AND `+sqliteSuppressionKey+`=?`, part, v.Producer, v.AssertionKey)
	if syncHex(v.AssertionKey) {
		if v.AssertionKey == portableLinkAssertionKey(v.Producer, v.Kind, v.SourceLineageID, v.TargetLineageID, wireID, v.Evidence) {
			// A derived key binds kind and wire endpoints; the existing link
			// identity index has the corresponding local tuple as a prefix.
			src, dst := l.next.mapped("lineage", v.SourceLineageID), l.next.mapped("lineage", v.TargetLineageID)
			if v.Kind == LinkContradicts && src > dst {
				src, dst = dst, src
			}
			syncReceiveRows(l, scanSyncString, add, `SELECT link_id FROM memory_graph_links
				WHERE partition_key=? AND kind=? AND src_lineage_id=? AND dst_lineage_id=?`, part, v.Kind, src, dst)
		} else {
			// Older peers can supply an opaque key without binding it to the
			// body. Do not narrow legacy matching to those body's endpoints.
			syncReceiveRows(l, scanSyncString, add, sqliteSuppressionHeads, part, v.Producer)
		}
	}
	for _, id := range ids {
		l.link(id)
	}
}

func (l *sqliteSyncReceive) suppressionMappings(link MemoryLink, rev MemoryLinkRevision) {
	for _, ref := range localLinkKeyRefs(link, rev) {
		if l.first("suppression-mapping:"+ref.Kind, ref.ID) {
			l.readObjects(` AND kind=? AND local_id=?`, ref.Kind, ref.ID)
		}
	}
}

func syncSelectWhere(query, where string) string {
	base, _, _ := strings.Cut(query, " WHERE ")
	return base + " WHERE " + where
}
