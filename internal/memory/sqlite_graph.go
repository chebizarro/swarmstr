package memory

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"time"
)

var _ GraphStore = (*SQLiteBackend)(nil)

func (b *SQLiteBackend) ReadGraph(context.Context, GraphQuery, MemoryAccess) (GraphPage, error) {
	return GraphPage{}, &GraphUnavailableError{"ReadGraph"}
}
func (b *SQLiteBackend) ListRecords(context.Context, GraphRecordFilter, MemoryAccess) (GraphRecordPage, error) {
	return GraphRecordPage{}, &GraphUnavailableError{"ListRecords"}
}
func (b *SQLiteBackend) GraphStatus(context.Context) (GraphStatus, error) {
	return GraphStatus{}, &GraphUnavailableError{"GraphStatus"}
}

func (b *SQLiteBackend) ApplyGraphMutation(ctx context.Context, m GraphMutation, actor GraphActor) (GraphReceipt, error) {
	if err := ctx.Err(); err != nil {
		return GraphReceipt{}, err
	}
	switch m.Change.(type) {
	case ApplyGraphImport:
		return GraphReceipt{}, &GraphUnavailableError{"import mutation"}
	}
	actor.ID = graphID(actor.ID)
	if actor.ID == "" || actor.PartitionKey == "" || actor.PartitionKey == QuarantinePartitionKey {
		return GraphReceipt{}, ErrGraphForbidden
	}
	if actor.Now.IsZero() {
		actor.Now = time.Now()
	}
	change, err := normalizeGraphChange(m.Change, actor)
	if err != nil {
		return GraphReceipt{}, err
	}
	queue := make([]GraphWork, len(m.Work))
	for i, w := range m.Work {
		queue[i], err = normalizeGraphWork(w)
		if err != nil {
			return GraphReceipt{}, err
		}
	}
	if change == nil && len(queue) == 0 {
		return GraphReceipt{}, invalidGraph("empty operation")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		return GraphReceipt{}, err
	}
	defer tx.Rollback()
	e := sqliteGraphExecutor{ctx: ctx, tx: tx, actor: actor, backend: b}
	if err := e.apply(change, queue); err != nil {
		return GraphReceipt{}, err
	}
	if err := tx.Commit(); err != nil {
		return GraphReceipt{}, err
	}
	if len(e.receipt.Changed) != 0 {
		b.clearCacheLocked()
		b.maintenanceWakeup.Notify()
	}
	return e.receipt, nil
}

// The caller owns the transaction and store lock. MG1.3 can compose graph
// writes with canonical record/FTS changes without opening another transaction.
type sqliteGraphExecutor struct {
	backend *SQLiteBackend
	ctx     context.Context
	tx      *sql.Tx
	actor   GraphActor
	receipt GraphReceipt
}

func (e *sqliteGraphExecutor) apply(change GraphChange, queue []GraphWork) error {
	var err error
	switch v := change.(type) {
	case nil:
	case CreateGraphRecord:
		err = e.createRecord(v.Record)
	case ReviseGraphRecord:
		_, err = e.reviseRecord(v.ExpectedRecordID, v.Patch)
	case ForgetGraphRecord:
		err = e.forgetRecord(v.RecordID, v.Mode)
	case PutGraphLink:
		err = e.putLink(v)
	case RemoveGraphLink:
		err = e.removeLink(v)
	case PutGraphMentions:
		err = e.putMentions(v)
	case ResolveGraphAssignments:
		err = e.resolve(v)
	default:
		return invalidGraph("unknown operation")
	}
	if err != nil {
		return err
	}
	// A replay of an authoritative change must not resurrect completed work.
	if change == nil || len(e.receipt.Changed) != 0 {
		for _, w := range queue {
			if err := e.putWork(w); err != nil {
				return err
			}
		}
	}
	return nil
}

func (e *sqliteGraphExecutor) row(query string, args ...any) *sql.Row {
	return e.tx.QueryRowContext(e.ctx, query, args...)
}
func (e *sqliteGraphExecutor) exec(query string, args ...any) error {
	_, err := e.tx.ExecContext(e.ctx, query, args...)
	return err
}
func (e *sqliteGraphExecutor) insert(query string, args ...any) error {
	return graphOneRow(e.tx.ExecContext(e.ctx, query+" ON CONFLICT DO NOTHING", args...))
}
func graphOneRow(r sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := r.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrGraphConflict
	}
	return nil
}
func graphMissing(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return ErrGraphNotFound
	}
	return err
}
func (e *sqliteGraphExecutor) changed(kind, id string, before, after *GraphVisibility) {
	e.receipt.Changed = append(e.receipt.Changed, GraphObjectChange{kind, id, before, after})
}
func (e *sqliteGraphExecutor) visibility(recordIDs ...string) *GraphVisibility {
	return &GraphVisibility{PartitionKey: e.actor.PartitionKey, RecordIDs: recordIDs}
}
func graphNullID(id string) any {
	if id == "" {
		return nil
	}
	return id
}
func graphNullMS(t *time.Time) any {
	if t == nil {
		return nil
	}
	return t.UnixMilli()
}
func graphFromNullMS(n sql.NullInt64) *time.Time {
	if !n.Valid {
		return nil
	}
	t := time.UnixMilli(n.Int64).UTC()
	return &t
}

func graphBody(v GraphProvenance) string {
	// Provenance is composed only of strings and a slice of string pairs.
	b, _ := json.Marshal(v)
	return string(b)
}
func taintBits(t MemoryTaint) int {
	var bits int
	if t.ExternalTool {
		bits |= 1
	}
	if t.Network {
		bits |= 2
	}
	return bits
}

type graphRecordRef struct {
	lineage, text string
	taint         int
}

func (e *sqliteGraphExecutor) record(id string, current bool) (graphRecordRef, error) {
	var r graphRecordRef
	err := e.row(`SELECT r.lineage_id,r.text,r.external_tool_taint | (r.network_taint << 1)
 FROM memory_records r JOIN memory_lineages l ON l.id=r.lineage_id AND l.partition_key=r.partition_key
 WHERE r.id=? AND r.partition_key=? AND r.deleted_at IS NULL AND l.retired_at IS NULL
 AND (r.valid_from IS NULL OR r.valid_from=0 OR r.valid_from<=?)
 AND (r.valid_until IS NULL OR r.valid_until=0 OR r.valid_until>?)
 AND (NOT ? OR l.head_record_id=r.id)
 AND NOT EXISTS (SELECT 1 FROM memory_graph_denials WHERE (kind='record' AND id=r.id) OR (kind='lineage' AND id=l.id))`,
		id, e.actor.PartitionKey, e.actor.Now.Unix(), e.actor.Now.Unix(), current).Scan(&r.lineage, &r.text, &r.taint)
	return r, graphMissing(err)
}

func (e *sqliteGraphExecutor) evidence(p GraphProvenance, kind, id string, sourceIDs ...string) error {
	evidence := make(map[GraphEvidence]struct{}, len(p.Evidence)+len(sourceIDs))
	// Explicit entries are already normalized and sorted. Append implicit
	// sources deterministically, without duplicating a provenance entry.
	entries := append([]GraphEvidence(nil), p.Evidence...)
	for _, id := range sourceIDs {
		entries = append(entries, GraphEvidence{RecordID: id, Role: EvidenceSource})
	}
	for _, v := range entries {
		if _, seen := evidence[v]; seen {
			continue
		}
		evidence[v] = struct{}{}
		if _, err := e.record(v.RecordID, false); err != nil {
			return err
		}
		if err := e.exec(`INSERT INTO memory_graph_evidence(object_kind,revision_id,record_id,role) VALUES(?,?,?,?)`,
			kind, id, v.RecordID, v.Role); err != nil {
			return err
		}
	}
	return nil
}

type graphRow interface{ Scan(...any) error }

func scanGraphLink(row graphRow) (MemoryLink, error) {
	var l MemoryLink
	err := row.Scan(&l.LinkID, &l.PartitionKey, &l.Kind, &l.SrcLineageID, &l.DstLineageID, &l.Producer, &l.AssertionKey, &l.HeadRevisionID)
	return l, err
}

const selectGraphLink = `SELECT link_id,partition_key,kind,src_lineage_id,dst_lineage_id,producer,assertion_key,head_revision_id FROM memory_graph_links WHERE link_id=?`

func scanGraphLinkRevision(row graphRow) (MemoryLinkRevision, error) {
	var r MemoryLinkRevision
	var ms int64
	var from, until sql.NullInt64
	var prov string
	var bits int
	if err := row.Scan(&r.RevisionID, &r.LinkID, &r.PreviousRevisionID, &r.State, &r.Confidence, &ms, &from, &until, &prov, &bits); err != nil {
		return r, err
	}
	r.CreatedAt = time.UnixMilli(ms).UTC()
	r.ValidFrom, r.ValidUntil = graphFromNullMS(from), graphFromNullMS(until)
	r.Taint = MemoryTaint{ExternalTool: bits&1 != 0, Network: bits&2 != 0}
	return r, json.Unmarshal([]byte(prov), &r.Provenance)
}

const selectGraphLinkRevision = `SELECT revision_id,link_id,coalesce(previous_revision_id,''),state,confidence,
 created_at,valid_from,valid_until,provenance_json,taint FROM memory_graph_link_revisions WHERE revision_id=?`

func (e *sqliteGraphExecutor) linkVisibility(l MemoryLink, r MemoryLinkRevision) *GraphVisibility {
	v := e.visibility()
	v.State = r.State
	v.LineageIDs = []string{l.SrcLineageID, l.DstLineageID}
	for _, ev := range r.Provenance.Evidence {
		v.RecordIDs = append(v.RecordIDs, ev.RecordID)
	}
	return v
}

func (e *sqliteGraphExecutor) putLink(v PutGraphLink) error {
	l, r := v.Link, v.Revision
	old, linkErr := scanGraphLink(e.row(selectGraphLink, l.LinkID))
	if linkErr != nil && !errors.Is(linkErr, sql.ErrNoRows) {
		return linkErr
	}
	var before *GraphVisibility
	if linkErr == nil {
		if old.PartitionKey != e.actor.PartitionKey {
			return ErrGraphNotFound
		}
		immutable := old
		immutable.HeadRevisionID = l.HeadRevisionID
		if immutable != l {
			return ErrGraphConflict
		}
	}
	if !e.actor.Admin && l.Producer != e.actor.ID {
		return ErrGraphForbidden
	}
	replay, err := scanGraphLinkRevision(e.row(selectGraphLinkRevision, r.RevisionID))
	switch {
	case err == nil:
		if linkErr != nil || !reflect.DeepEqual(replay, r) {
			return ErrGraphConflict
		}
		return nil
	case !errors.Is(err, sql.ErrNoRows):
		return err
	}
	var denied bool
	if err := e.row(`SELECT EXISTS(SELECT 1 FROM memory_graph_denials WHERE kind='assertion' AND id=?)`, l.LinkID).Scan(&denied); err != nil {
		return err
	}
	if denied {
		return ErrGraphNotFound
	}
	if linkErr == nil {
		if old.HeadRevisionID != r.PreviousRevisionID {
			return ErrGraphConflict
		}
		previous, err := scanGraphLinkRevision(e.row(selectGraphLinkRevision, old.HeadRevisionID))
		if err != nil {
			return err
		}
		if previous.State == LinkRemoved || l.Kind == LinkSupersedes || l.Kind == LinkDerivedFrom ||
			!reflect.DeepEqual(previous.Provenance, r.Provenance) || taintBits(previous.Taint)&^taintBits(r.Taint) != 0 {
			return ErrGraphConflict
		}
		if previous.State != r.State && r.State != LinkRemoved {
			if previous.State != LinkProposed || (r.State != LinkActive && r.State != LinkRejected) {
				return ErrGraphConflict
			}
			if !e.actor.Admin {
				return ErrGraphForbidden
			}
		}
		before = e.linkVisibility(l, previous)
	} else if r.PreviousRevisionID != "" || r.State == LinkRemoved || r.State == LinkRejected {
		return ErrGraphConflict
	} else if r.Provenance.ActorID != e.actor.ID {
		return ErrGraphForbidden
	}
	for _, lineage := range []string{l.SrcLineageID, l.DstLineageID} {
		var head string
		if err := e.row(`SELECT head_record_id FROM memory_lineages WHERE id=? AND partition_key=? AND retired_at IS NULL AND head_record_id IS NOT NULL`,
			lineage, l.PartitionKey).Scan(&head); err != nil {
			return graphMissing(err)
		}
		ref, err := e.record(head, true)
		if err != nil {
			return err
		}
		if ref.lineage != lineage {
			return ErrGraphNotFound
		}
	}
	var sourceID, targetID string
	var distinctVersions bool
	for _, ev := range r.Provenance.Evidence {
		ref, err := e.record(ev.RecordID, false)
		if err != nil {
			return err
		}
		if ref.taint&^taintBits(r.Taint) != 0 {
			return invalidGraph("link taint omits evidence taint")
		}
		if ev.Role == EvidenceSource && ref.lineage == l.SrcLineageID {
			sourceID = ev.RecordID
			distinctVersions = distinctVersions || (targetID != "" && targetID != sourceID)
		}
		if ev.Role == EvidenceTarget && ref.lineage == l.DstLineageID {
			targetID = ev.RecordID
			distinctVersions = distinctVersions || (sourceID != "" && sourceID != targetID)
		}
	}
	if (l.Kind == LinkDerivedFrom && targetID == "") || (l.Kind == LinkSupersedes && !distinctVersions) {
		return invalidGraph("structural link requires exact endpoint evidence")
	}
	if linkErr != nil {
		if err := e.insert(`INSERT INTO memory_graph_links(link_id,partition_key,kind,src_lineage_id,dst_lineage_id,producer,assertion_key,head_revision_id)
   VALUES(?,?,?,?,?,?,?,?)`, l.LinkID, l.PartitionKey, l.Kind, l.SrcLineageID, l.DstLineageID, l.Producer, l.AssertionKey, l.HeadRevisionID); err != nil {
			return err
		}
	}
	if err := e.insert(`INSERT INTO memory_graph_link_revisions(revision_id,link_id,previous_revision_id,state,confidence,created_at,valid_from,valid_until,provenance_json,taint)
 VALUES(?,?,?,?,?,?,?,?,?,?)`, r.RevisionID, l.LinkID, graphNullID(r.PreviousRevisionID), r.State, r.Confidence, r.CreatedAt.UnixMilli(),
		graphNullMS(r.ValidFrom), graphNullMS(r.ValidUntil), graphBody(r.Provenance), taintBits(r.Taint)); err != nil {
		return err
	}
	if err := e.evidence(r.Provenance, "link", r.RevisionID); err != nil {
		return err
	}
	if linkErr == nil {
		if err := graphOneRow(e.tx.ExecContext(e.ctx, `UPDATE memory_graph_links SET head_revision_id=? WHERE link_id=? AND head_revision_id=?`,
			r.RevisionID, l.LinkID, r.PreviousRevisionID)); err != nil {
			return err
		}
	}
	e.changed("link", l.LinkID, before, e.linkVisibility(l, r))
	return nil
}

func (e *sqliteGraphExecutor) removeLink(v RemoveGraphLink) error {
	l, err := scanGraphLink(e.row(selectGraphLink, v.LinkID))
	if err != nil {
		return graphMissing(err)
	}
	if l.PartitionKey != e.actor.PartitionKey {
		return ErrGraphNotFound
	}
	if !e.actor.Admin && l.Producer != e.actor.ID {
		return ErrGraphForbidden
	}
	head, err := scanGraphLinkRevision(e.row(selectGraphLinkRevision, l.HeadRevisionID))
	if err != nil {
		return err
	}
	if head.State == LinkRemoved && v.ExpectedRevisionID == head.RevisionID && v.RevisionID == "" {
		return nil
	}
	if v.RevisionID == "" {
		return ErrGraphConflict
	}
	if v.RevisionID == v.ExpectedRevisionID {
		return invalidGraph("removal revision must differ from its predecessor")
	}
	r := head
	r.PreviousRevisionID, r.RevisionID, r.CreatedAt, r.State = v.ExpectedRevisionID, v.RevisionID, v.CreatedAt, LinkRemoved
	l.HeadRevisionID = r.RevisionID
	return e.putLink(PutGraphLink{Link: l, Revision: r})
}
