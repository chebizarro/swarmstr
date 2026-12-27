package memory

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"time"
)

var _ GraphStore = (*SQLiteBackend)(nil)

type sqliteGraphEditorKey struct{}

type sqliteGraphEditorQuerier interface {
	editorQuerier
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func (b *SQLiteBackend) graphEditorDB(ctx context.Context) sqliteGraphEditorQuerier {
	if tx, ok := ctx.Value(sqliteGraphEditorKey{}).(sqliteGraphEditorQuerier); ok {
		return tx
	}
	if b.db == nil {
		return nil
	}
	return b.db
}

func (b *SQLiteBackend) ReadGraph(ctx context.Context, q GraphQuery, a MemoryAccess) (GraphPage, error) {
	tx, err := b.beginGraphRead(ctx)
	if err != nil {
		return GraphPage{}, err
	}
	defer tx.Rollback()
	return readEditorGraph(context.WithValue(ctx, sqliteGraphEditorKey{}, tx), b, q, a)
}
func (b *SQLiteBackend) beginGraphRead(ctx context.Context) (*sql.Tx, error) {
	b.mu.RLock()
	db, ready := b.db, b.authorityLock != nil || b.readOnly
	b.mu.RUnlock()
	if db == nil || !ready {
		return nil, &GraphUnavailableError{"ReadGraph"}
	}
	// The read-only BEGIN pins a WAL view without taking the writer lock
	// across the external admission callbacks.
	return db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
}

func (b *SQLiteBackend) ListRecords(ctx context.Context, filter GraphRecordFilter, access MemoryAccess) (GraphRecordPage, error) {
	var editor MemoryEditorStore
	if b.authorityOpen() {
		editor = b
	}
	return listAdmittedRecords(ctx, nil, editor, filter, access)
}
func (b *SQLiteBackend) authorityOpen() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.db != nil && (b.authorityLock != nil || b.readOnly)
}

func (b *SQLiteBackend) GraphStatus(ctx context.Context) (GraphStatus, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.db == nil {
		return GraphStatus{Authority: "unavailable", Reason: "closed"}, nil
	}
	version, err := sqliteGraphVersion(ctx, b.db)
	if err != nil {
		return GraphStatus{}, err
	}
	if version != sqliteSchemaVersion {
		return GraphStatus{Authority: "unavailable", Reason: "migration_incomplete", SchemaVersion: version, MigrationState: "incomplete"}, nil
	}
	status := GraphStatus{Authority: "sqlite", Ready: true, SchemaVersion: version, MigrationState: "complete", SyncHealth: "not_implemented", EnrichmentHealth: "idle"}
	status.MemoryGraphDiagnostics, err = b.inspectMemoryGraph(ctx)
	if err != nil {
		return GraphStatus{}, err
	}
	err = b.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM memory_graph_work WHERE kind='projection'`).Scan(&status.ProjectionLag)
	if err != nil {
		return status, err
	}
	status.Curation, err = sqliteCurationDiagnostics(ctx, b.db)
	status.Curation.Disabled = b.graphCurationDisabled()
	if err != nil {
		return status, err
	}
	rows, err := b.db.QueryContext(ctx, `SELECT COALESCE(last_error,'invalid_output'),COUNT(*) FROM memory_graph_work
 WHERE kind='enrichment' AND json_extract(payload_json,'$.status')='invalid' GROUP BY last_error`)
	if err != nil {
		return status, err
	}
	defer rows.Close()
	for rows.Next() {
		var reason string
		var count int
		if err = rows.Scan(&reason, &count); err != nil {
			return status, err
		}
		addEnrichmentInvalid(&status, reason, count)
	}
	return status, rows.Err()
}

func (b *SQLiteBackend) ApplyGraphMutation(ctx context.Context, m GraphMutation, actor GraphActor) (GraphReceipt, error) {
	change, queue, err := prepareGraphMutation(ctx, m, &actor)
	if err != nil {
		return GraphReceipt{}, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	// Recovery can use an internal handle while its caller holds the writer
	// lock. Standalone readers, in contrast, open SQLite in read-only mode.
	if b.db == nil || b.readOnly {
		return GraphReceipt{}, &GraphUnavailableError{"ApplyGraphMutation"}
	}
	fence, guarded := ctx.Value(graphEditGenerationKey{}).(graphEditFence)
	checkHeads := guarded && len(fence.newLinkHeads) == 2
	if guarded && !checkHeads {
		current, err := b.editorGenerationLocked(ctx)
		if err != nil {
			return GraphReceipt{}, err
		}
		if current != fence.generation {
			return GraphReceipt{}, ErrGraphReadChanged
		}
		actor.Now = time.Now().UTC()
		if fence.expired(actor.Now) {
			return GraphReceipt{}, ErrGraphNotFound
		}
	}

	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		return GraphReceipt{}, err
	}
	defer tx.Rollback()
	if checkHeads {
		actor.Now = time.Now().UTC()
		if fence.expired(actor.Now) {
			return GraphReceipt{}, ErrGraphNotFound
		}
		for _, want := range fence.newLinkHeads {
			rows, err := b.queryMemoryEditorHeads(ctx, tx, actor.Now, editorHeadSQL+` AND l.id=?2`, want.LineageID)
			if err != nil {
				return GraphReceipt{}, err
			}
			if len(rows) != 1 || !reflect.DeepEqual(rows[0], want) {
				return GraphReceipt{}, ErrGraphReadChanged
			}
		}
	}
	e := sqliteGraphExecutor{ctx: ctx, tx: tx, actor: actor, backend: b}
	if err := e.apply(change, queue); err != nil {
		return GraphReceipt{}, err
	}
	if err := e.commit(); err != nil {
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
	syncForget syncForget
	backend    *SQLiteBackend
	ctx        context.Context
	tx         *sql.Tx
	actor      GraphActor
	receipt    GraphReceipt
	witnesses  []graphAdmission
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
			var blocked bool
			if err := e.row(sqliteWorkBlocked, workRefsJSON(w.Refs)).Scan(&blocked); err != nil {
				return err
			}
			if blocked {
				return ErrGraphNotFound
			}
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
	if e.backend != nil && e.backend.graphCommits.enabled() {
		if kind == "link" {
			var denied bool
			if err := e.row("SELECT EXISTS(SELECT 1 FROM memory_graph_denials WHERE kind='assertion' AND id=?)", id).Scan(&denied); err != nil || denied {
				return
			}
		}
		e.witnesses = captureAdmission(e.witnesses, kind, before, e.admissionLookup)
		e.witnesses = captureAdmission(e.witnesses, kind, after, e.admissionLookup)
	}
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
	for _, v := range graphEvidenceEntries(p, sourceIDs...) {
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

func graphEvidenceEntries(p GraphProvenance, sourceIDs ...string) []GraphEvidence {
	evidence := make(map[GraphEvidence]struct{}, len(p.Evidence)+len(sourceIDs))
	// Explicit entries are already normalized and sorted. Append implicit
	// sources deterministically, without duplicating a provenance entry.
	entries := append([]GraphEvidence(nil), p.Evidence...)
	for _, id := range sourceIDs {
		entries = append(entries, GraphEvidence{RecordID: id, Role: EvidenceSource})
	}
	var out []GraphEvidence
	for _, v := range entries {
		if _, seen := evidence[v]; seen {
			continue
		}
		evidence[v] = struct{}{}
		out = append(out, v)
	}
	return out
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
	v.PartitionKey = l.PartitionKey
	v.validFrom, v.validUntil = r.ValidFrom, r.ValidUntil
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
	if !canWriteGraphLink(e.actor, l, r) {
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
	if err := e.row(`SELECT EXISTS(SELECT 1 FROM memory_graph_denials WHERE kind='assertion' AND id=?1 UNION ALL
	SELECT 1 FROM memory_graph_scoped_denials WHERE partition_key=?2 AND kind='assertion' AND id=?1)`, l.LinkID, l.PartitionKey).Scan(&denied); err != nil {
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
		if err := validateGraphLinkAdvance(l, r, previous, e.actor); err != nil {
			return err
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
	if err := validateGraphLinkEvidence(l, r, func(id string) (graphRecordRef, error) { return e.record(id, false) }); err != nil {
		return err
	}
	if linkErr != nil {
		blocked, err := e.syncSuppressesLocalLink(l, r)
		if err != nil || blocked {
			return err
		}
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
	head, err := scanGraphLinkRevision(e.row(selectGraphLinkRevision, l.HeadRevisionID))
	if err != nil {
		return err
	}
	if !canWriteGraphLink(e.actor, l, head) {
		return ErrGraphForbidden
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

// MapSyncObject persists both directions before a caller publishes a reference.
func (b *SQLiteBackend) MapSyncObject(ctx context.Context, q SyncObjectRequest) (SyncObject, error) {
	if !q.valid() {
		return SyncObject{}, fmt.Errorf("invalid memory object mapping")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		return SyncObject{}, err
	}
	defer tx.Rollback()
	if q.ObjectID != "" {
		var denied bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM memory_graph_denials WHERE kind='replica_object' AND id=?)`, syncLocalID(q.Space.key(), "deny", q.ObjectID)).Scan(&denied); err != nil {
			return SyncObject{}, err
		}
		if denied {
			return SyncObject{}, ErrSyncIneligible
		}
	}
	query := `SELECT object_id,local_id,coalesce(address,''),coalesce(workspace_id,''),revoked FROM memory_graph_sync_objects WHERE space=? AND kind=? AND `
	key := q.ObjectID
	if q.LocalID != "" {
		query += "local_id=? AND revoked=0"
		key = q.LocalID
	} else {
		query += "object_id=?"
	}
	m := SyncObject{Space: q.Space.key(), Kind: q.Kind}
	err = tx.QueryRowContext(ctx, query, m.Space, m.Kind, key).Scan(&m.ObjectID, &m.LocalID, &m.Address, &m.WorkspaceID, &m.Revoked)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return SyncObject{}, err
	}
	next, err := q.resolve(m)
	if err != nil {
		return SyncObject{}, err
	}
	if m == next {
		return m, nil
	}
	if m.ObjectID == "" {
		_, err = tx.ExecContext(ctx, `INSERT INTO memory_graph_sync_objects(space,kind,object_id,local_id,address,workspace_id) VALUES (?,?,?,?,nullif(?,''),nullif(?,''))`, next.Space, next.Kind, next.ObjectID, next.LocalID, next.Address, next.WorkspaceID)
	} else {
		_, err = tx.ExecContext(ctx, `UPDATE memory_graph_sync_objects SET address=nullif(?,''),workspace_id=nullif(?,'') WHERE space=? AND kind=? AND object_id=?`, next.Address, next.WorkspaceID, next.Space, next.Kind, next.ObjectID)
	}
	if err != nil {
		return SyncObject{}, err
	}
	if err := tx.Commit(); err != nil {
		return SyncObject{}, err
	}
	return next, nil
}

func (b *SQLiteBackend) lookupSyncObject(ctx context.Context, q SyncObjectRequest) (SyncObject, bool, error) {
	query := `SELECT object_id,local_id,coalesce(address,''),coalesce(workspace_id,''),revoked FROM memory_graph_sync_objects WHERE space=? AND kind=? AND `
	key := q.ObjectID
	if q.LocalID != "" {
		query += "local_id=? AND revoked=0"
		key = q.LocalID
	} else {
		query += "object_id=?"
	}
	m := SyncObject{Space: q.Space.key(), Kind: q.Kind}
	err := b.db.QueryRowContext(ctx, query, m.Space, m.Kind, key).Scan(&m.ObjectID, &m.LocalID, &m.Address, &m.WorkspaceID, &m.Revoked)
	if errors.Is(err, sql.ErrNoRows) {
		return SyncObject{}, false, nil
	}
	return m, err == nil, err
}

func (b *SQLiteBackend) lookupSyncPublication(ctx context.Context, space, id string) (syncPublication, bool, error) {
	p := syncPublication{Space: space, OperationID: id}
	var raw []byte
	err := b.db.QueryRowContext(ctx, `SELECT digest,event_json FROM memory_graph_sync_publications WHERE space=? AND operation_id=?`, space, id).Scan(&p.Digest, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return syncPublication{}, false, nil
	}
	if err != nil {
		return syncPublication{}, false, err
	}
	if err := json.Unmarshal(raw, &p.Event); err != nil || !p.valid() {
		return syncPublication{}, false, errors.New("invalid stored memory publication")
	}
	return p, true, nil
}

func (b *SQLiteBackend) rememberSyncPublication(ctx context.Context, p syncPublication) (syncPublication, error) {
	raw, err := json.Marshal(p.Event)
	if err != nil {
		return syncPublication{}, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, err := b.db.ExecContext(ctx, `INSERT INTO memory_graph_sync_publications(space,operation_id,digest,event_json) VALUES (?,?,?,?) ON CONFLICT(space,operation_id) DO NOTHING`, p.Space, p.OperationID, p.Digest, string(raw)); err != nil {
		return syncPublication{}, err
	}
	stored, ok, err := b.lookupSyncPublication(ctx, p.Space, p.OperationID)
	if err != nil {
		return syncPublication{}, err
	}
	if !ok || stored.Digest != p.Digest {
		return syncPublication{}, errors.New("conflicting immutable memory operation")
	}
	return stored, nil
}

func (e *sqliteGraphExecutor) admissionLookup(id string, lineage bool) (MemoryRecord, bool) {
	if lineage {
		if err := e.row("SELECT head_record_id FROM memory_lineages WHERE id=? AND retired_at IS NULL", id).Scan(&id); err != nil {
			return MemoryRecord{}, false
		}
	}
	r, ok, err := e.backend.readMemoryRecordWhere(e.ctx, e.tx, id, " AND NOT "+memoryRecordForgottenHistorySQL)
	if err != nil || !ok {
		return MemoryRecord{}, false
	}
	var current string
	if err := e.row("SELECT head_record_id FROM memory_lineages WHERE id=? AND retired_at IS NULL", r.LineageID).Scan(&current); err != nil || current != r.ID {
		return MemoryRecord{}, false
	}
	blocked, err := sqliteMemoryBlocked(e.tx, r.Source.SessionID, r.ID)
	return r, err == nil && !blocked
}

func (e *sqliteGraphExecutor) commit() error {
	publisher := e.backend.syncPublisher
	var published bool
	if publisher != nil {
		var err error
		published, err = publisher.sqliteCommit(e)
		if err != nil {
			return err
		}
	}
	if err := e.stageDetachedRevocations(publisher); err != nil {
		return err
	}
	publish := e.backend.graphCommits.stamp(e.witnesses)
	if err := e.tx.Commit(); err != nil {
		return err
	}
	e.backend.mu.afterCommit(publish)
	e.backend.maintenanceWakeup.notifyEnrichment()
	if published && !e.syncForget.localOnly {
		e.backend.mu.afterCommit(publisher.wake)
	}
	return nil
}
