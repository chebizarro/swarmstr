package memory

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"reflect"
	"time"

	cascadia "git.sharegap.net/cascadia/cascadia-go"
)

func syncScanEvent(row graphRow) (v SyncStoredEvent, err error) {
	var raw []byte
	err = row.Scan(&v.Space, &v.ID, &v.Kind, &v.At, &v.State, &raw)
	if err == nil && raw != nil {
		err = json.Unmarshal(raw, &v.Event)
	}
	return
}

const syncSelectEvents = `SELECT space,event_id,event_kind,created_at,disposition,event_json FROM memory_graph_sync_events WHERE space=? ORDER BY event_id`

func syncReadRows[T any](ctx context.Context, db interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, space, query string, scan func(graphRow) (T, error)) ([]T, error) {
	rows, err := db.QueryContext(ctx, query, space)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []T
	for rows.Next() {
		v, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func sqliteSyncLedger(ctx context.Context, db interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, space MemorySpace, s *jsonGraphSnapshot) error {
	key := space.key()
	var err error
	s.SyncSignerWork, err = readSQLiteSignerWork(ctx, db, space)
	if err != nil {
		return err
	}
	s.SyncEvents, err = syncReadRows(ctx, db, key, syncSelectEvents, syncScanEvent)
	if err != nil {
		return err
	}
	s.SyncOperations, err = syncReadRows(ctx, db, key, `SELECT envelope_json FROM memory_graph_sync_operations WHERE space=?`, func(row graphRow) (v syncStoredOperation, err error) {
		var raw []byte
		err = row.Scan(&raw)
		if err == nil {
			err = json.Unmarshal(raw, &v)
		}
		return
	})
	if err != nil {
		return err
	}
	s.SyncPending, err = syncReadRows(ctx, db, key, `SELECT space,missing_object_id,operation_id FROM memory_graph_sync_pending WHERE space=?`, func(row graphRow) (v syncPendingDependency, err error) {
		err = row.Scan(&v.Space, &v.Missing, &v.ID)
		return
	})
	if err != nil {
		return err
	}
	s.SyncObjects, err = syncReadRows(ctx, db, key, `SELECT space,kind,object_id,coalesce(local_id,''),coalesce(address,''),coalesce(workspace_id,''),revoked FROM memory_graph_sync_objects WHERE space=?`, func(row graphRow) (v SyncObject, err error) {
		err = row.Scan(&v.Space, &v.Kind, &v.ObjectID, &v.LocalID, &v.Address, &v.WorkspaceID, &v.Revoked)
		return
	})
	return err
}
func (b *SQLiteBackend) syncTransaction(ctx context.Context, space MemorySpace, fn func(*syncReplica) error) error {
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
	old, err := b.durableSnapshot(ctx, tx)
	if err != nil {
		return err
	}
	rows, err := syncReadRows(ctx, tx, space.key(), `SELECT id FROM forgotten_records WHERE ?<>''`, func(row graphRow) (v string, err error) { err = row.Scan(&v); return })
	if err != nil {
		return err
	}
	for _, id := range rows {
		old.denials[[2]string{"record", id}] = true
	}
	if err := sqliteSyncLedger(ctx, tx, space, old); err != nil {
		return err
	}
	s := old.copy()
	r := newSyncReplica(space, s)
	if err := fn(r); err != nil {
		return err
	}
	if err := dropSQLiteWorkRefs(ctx, tx, s.revokedWorkRefs); err != nil {
		return err
	}
	graph := !reflect.DeepEqual(old, s)
	if !graph && syncLedgerUnchanged(old, r) {
		return nil
	}
	if err := writeSQLiteSignerWork(ctx, tx, old.SyncSignerWork, s.SyncSignerWork); err != nil {
		return err
	}
	if err := writeSQLiteSyncLedger(ctx, tx, newSyncReplica(space, old), r); err != nil {
		return err
	}
	if graph {
		r.materialize()
		if err := s.validate(); err != nil {
			return err
		}
		if err := b.writeSyncGraph(ctx, tx, old, s); err != nil {
			return err
		}
	}
	var publish func()
	if graph && b.graphCommits.enabled() {
		publish = b.graphCommits.stamp(jsonCommitAdmissions(old, s, nil))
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

func writeSQLiteSyncLedger(ctx context.Context, tx *sql.Tx, old, r *syncReplica) error {
	e := sqliteGraphExecutor{ctx: ctx, tx: tx}
	space := r.space.key()
	for id, v := range r.events {
		if reflect.DeepEqual(old.events[id], v) {
			continue
		}
		var raw any
		if v.Event != nil {
			raw = string(mustSyncJSON(v.Event))
		} else if v.Kind == cascadia.NIP78_APP_DATA_REGULAR && old.events[id].Event != nil {
			// The operation ID remains in the ledger for dedupe; do not keep
			// a second copy of the revoked ciphertext in the signing cache.
			if err := e.exec(`DELETE FROM memory_graph_sync_publications WHERE space=? AND operation_id IN (SELECT operation_id FROM memory_graph_sync_operations WHERE space=? AND event_id=?)`, space, space, id); err != nil {
				return err
			}
		}
		if err := e.exec(`INSERT INTO memory_graph_sync_events VALUES(?,?,?,?,?,?) ON CONFLICT(space,event_id) DO UPDATE SET disposition=excluded.disposition,event_json=excluded.event_json`, space, id, v.Kind, v.At, v.State, raw); err != nil {
			return err
		}
	}
	for id := range old.ops {
		if _, ok := r.ops[id]; !ok {
			if err := e.exec(`DELETE FROM memory_graph_sync_operations WHERE space=? AND operation_id=?`, space, id); err != nil {
				return err
			}
		}
	}
	for id, v := range r.ops {
		if reflect.DeepEqual(old.ops[id], v) {
			continue
		}
		p := v.Op.Predecessors
		if p == nil {
			p = []string{}
		}
		kind, object := v.Op.Kind, v.Op.ObjectID
		if v.Head != nil {
			kind = "head"
			object = v.Head.Address
		}
		if err := e.exec(`INSERT INTO memory_graph_sync_operations VALUES(?,?,?,?,?,?,?,?,?) ON CONFLICT(space,operation_id) DO UPDATE SET envelope_json=excluded.envelope_json,state=excluded.state`, space, id, v.Order.ID.Hex(), kind, object, string(mustSyncJSON(p)), string(mustSyncJSON(v)), v.State, int64(v.Order.At)*1000); err != nil {
			return err
		}
	}
	for id, v := range r.ops {
		prior := old.ops[id]
		if prior.ID == "" || (prior.State != "revoked" && v.State == "revoked") || !reflect.DeepEqual(prior.ErasedRefs, v.ErasedRefs) {
			if err := e.writeSyncOperationRefs(v); err != nil {
				return err
			}
		}
	}
	for dep, ids := range old.pending {
		for id := range ids {
			if !r.pending[dep][id] {
				if err := e.exec(`DELETE FROM memory_graph_sync_pending WHERE space=? AND missing_object_id=? AND operation_id=?`, space, dep, id); err != nil {
					return err
				}
			}
		}
	}
	for dep, ids := range r.pending {
		for id := range ids {
			if !old.pending[dep][id] {
				if err := e.exec(`INSERT INTO memory_graph_sync_pending VALUES(?,?,?)`, space, dep, id); err != nil {
					return err
				}
			}
		}
	}
	// Free the unique active local mapping before installing a fresh UUID
	// for surviving evidence in the same transaction.
	for _, revoked := range []bool{true, false} {
		for ref, v := range r.objects {
			if v.Revoked != revoked || old.objects[ref] == v {
				continue
			}
			if err := e.exec(`INSERT INTO memory_graph_sync_objects(space,kind,object_id,local_id,address,workspace_id,revoked) VALUES(?,?,?,?,?,?,?) ON CONFLICT(space,kind,object_id) DO UPDATE SET address=excluded.address,workspace_id=excluded.workspace_id,revoked=excluded.revoked`, space, v.Kind, v.ObjectID, v.LocalID, graphNullID(v.Address), graphNullID(v.WorkspaceID), boolInt(v.Revoked)); err != nil {
				return err
			}
		}
	}
	return nil
}

func (e sqliteGraphExecutor) writeSyncOperationRefs(v syncStoredOperation) error {
	if err := e.exec(`DELETE FROM memory_graph_sync_operation_refs WHERE space=? AND operation_id=?`, v.Space, v.ID); err != nil {
		return err
	}
	if v.State != "revoked" {
		for _, id := range v.references() {
			if err := e.exec(`INSERT OR IGNORE INTO memory_graph_sync_operation_refs VALUES(?,?,?)`, v.Space, id, v.ID); err != nil {
				return err
			}
		}
	}
	return nil
}

func backfillSQLiteSyncRefs(ctx context.Context, tx *sql.Tx) error {
	e := sqliteGraphExecutor{ctx: ctx, tx: tx}
	var space, id string
	for {
		rows, err := tx.QueryContext(ctx, `SELECT envelope_json FROM memory_graph_sync_operations WHERE (space,operation_id)>(?,?) ORDER BY space,operation_id LIMIT 256`, space, id)
		if err != nil {
			return err
		}
		var batch []syncStoredOperation
		for rows.Next() {
			v, err := syncScanOperation(rows)
			if err != nil {
				rows.Close()
				return err
			}
			batch = append(batch, v)
		}
		rows.Close()
		if err = rows.Err(); err != nil {
			return err
		}
		if len(batch) == 0 {
			return nil
		}
		for _, v := range batch {
			if v.Space == "" || v.ID == "" {
				return invalidGraph("missing sync operation identity")
			}
			if err = e.writeSyncOperationRefs(v); err != nil {
				return err
			}
			space, id = v.Space, v.ID
		}
	}
}

func (b *SQLiteBackend) writeSyncGraph(ctx context.Context, tx *sql.Tx, old, s *jsonGraphSnapshot, partial ...bool) error {
	e := sqliteGraphExecutor{ctx: ctx, tx: tx}
	d := newJSONGraphSnapshot()
	for id, l := range s.Lineages {
		v, ok := old.Lineages[id]
		if !ok {
			d.Lineages[id] = l
			continue
		}
		if !reflect.DeepEqual(v, l) {
			if err := e.exec(`UPDATE memory_lineages SET head_record_id=?,pinned=?,pinned_at=?,pinned_by=?,created_at=?,retired_at=? WHERE id=?`, graphNullID(l.HeadRecordID), boolInt(l.Pinned), graphNullMS(l.PinnedAt), graphNullID(l.PinnedBy), l.CreatedAt.UnixMilli(), graphNullMS(l.RetiredAt), id); err != nil {
				return err
			}
		}
	}
	for id, r := range s.Records {
		v, ok := old.Records[id]
		if !ok {
			d.Records[id] = r
			continue
		}
		if !reflect.DeepEqual(v, r) {
			if err := e.exec(`UPDATE memory_records SET superseded_by=?,deleted_at=?,created_at=?,updated_at=?,source_nostr_event_id=? WHERE id=?`, r.SupersededBy, nullableUnix(r.DeletedAt), r.CreatedAt.Unix(), r.UpdatedAt.Unix(), r.Source.NostrEventID, id); err != nil {
				return err
			}
		}
	}
	for id, v := range s.Links {
		if prior, ok := old.Links[id]; !ok {
			d.Links[id] = v
		} else if prior.HeadRevisionID != v.HeadRevisionID {
			if err := e.exec(`UPDATE memory_graph_links SET head_revision_id=? WHERE link_id=?`, v.HeadRevisionID, id); err != nil {
				return err
			}
		}
	}
	for id, v := range s.LinkRevisions {
		if _, ok := old.LinkRevisions[id]; !ok {
			d.LinkRevisions[id] = v
		}
	}
	for id, v := range s.Entities {
		if prior, ok := old.Entities[id]; !ok {
			d.Entities[id] = v
		} else if !reflect.DeepEqual(prior, v) {
			if err := e.exec(`UPDATE memory_graph_entities SET created_at=?,provenance_json=? WHERE id=?`, v.CreatedAt.UnixMilli(), graphBody(v.Provenance), id); err != nil {
				return err
			}
		}
	}
	for id, v := range s.Mentions {
		if prior, ok := old.Mentions[id]; !ok {
			d.Mentions[id] = v
		} else if !reflect.DeepEqual(prior, v) {
			if err := e.exec(`UPDATE memory_graph_mentions SET head_assignment_id=?,confidence=?,provenance_json=? WHERE id=?`, graphNullID(v.HeadAssignmentID), v.Confidence, graphBody(v.Provenance), id); err != nil {
				return err
			}
		}
	}
	for id, v := range s.Assignments {
		if _, ok := old.Assignments[id]; !ok {
			d.Assignments[id] = v
		}
	}
	for id, v := range s.Decisions {
		if _, ok := old.Decisions[id]; !ok {
			d.Decisions[id] = v
		}
	}
	before := map[jsonGraphEvidence]bool{}
	after := map[jsonGraphEvidence]bool{}
	for _, v := range old.Evidence {
		before[v] = true
	}
	for _, v := range s.Evidence {
		after[v] = true
		if !before[v] {
			d.Evidence = append(d.Evidence, v)
		}
	}
	for _, v := range old.Evidence {
		if !after[v] {
			if err := e.exec(`DELETE FROM memory_graph_evidence WHERE object_kind=? AND revision_id=? AND record_id=? AND role=?`, v.ObjectKind, v.RevisionID, v.RecordID, v.Role); err != nil {
				return err
			}
		}
	}
	for _, v := range s.Denials {
		if !old.denials[[2]string{v.Kind, v.ID}] {
			if err := e.exec(`INSERT INTO memory_graph_denials VALUES(?,?,?)`, v.Kind, v.ID, v.CreatedAt.UnixMilli()); err != nil {
				return err
			}
		}
	}
	if err := b.writeDurableDelta(ctx, tx, d, d); err != nil {
		return err
	}
	if len(partial) != 0 && partial[0] {
		return e.refreshSyncAliases(old, s)
	}
	// Aliases are a derived index, not an independent graph authority.
	if !reflect.DeepEqual(old.Mentions, s.Mentions) || !reflect.DeepEqual(old.Records, s.Records) || !reflect.DeepEqual(old.Lineages, s.Lineages) {
		if err := e.exec(`DELETE FROM memory_graph_aliases`); err != nil {
			return err
		}
		for _, aliases := range s.aliases {
			for _, a := range aliases {
				if err := e.exec(`INSERT INTO memory_graph_aliases VALUES(?,?,?,?)`, a.EntityID, a.MentionID, a.NormalizedLabel, a.DisplayLabel); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func (b *SQLiteBackend) SyncEvents(ctx context.Context, space MemorySpace) ([]SyncStoredEvent, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.db == nil {
		return nil, os.ErrClosed
	}
	if !space.valid() {
		return nil, ErrSyncIneligible
	}
	return syncReadRows(ctx, b.db, space.key(), syncSelectEvents, syncScanEvent)
}
func (b *SQLiteBackend) SyncReplicaStatus(ctx context.Context, space MemorySpace) (SyncReplicaStatus, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.db == nil {
		return SyncReplicaStatus{}, os.ErrClosed
	}
	if !space.valid() {
		return SyncReplicaStatus{}, ErrSyncIneligible
	}
	var s SyncReplicaStatus
	err := b.db.QueryRowContext(ctx, `SELECT
	coalesce((SELECT pending_count FROM memory_graph_sync_staging WHERE space=?1),0),
	(SELECT COUNT(DISTINCT operation_id) FROM memory_graph_sync_pending WHERE space=?1 AND missing_object_id LIKE 'workspace:%'),
	(SELECT COUNT(*) FROM memory_graph_sync_events WHERE space=?1 AND disposition='unverified'),
	(SELECT COUNT(*) FROM memory_graph_sync_events WHERE space=?1 AND disposition='sealed'),
 (SELECT COUNT(*) FROM memory_graph_sync_signer WHERE space=?1 AND json_extract(work_json,'$.event_id') IS NULL)`, space.key()).Scan(&s.Pending, &s.UnboundWorkspace, &s.Unverified, &s.Sealed, &s.Signer)
	s.Incomplete = s.Pending >= syncPendingLimit
	return s, err
}
func (b *SQLiteBackend) SyncOutcomes(ctx context.Context, space MemorySpace) ([]SyncRelayOutcome, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.db == nil {
		return nil, os.ErrClosed
	}
	if !space.valid() {
		return nil, ErrSyncIneligible
	}
	return syncReadRows(ctx, b.db, space.key(), `SELECT space,event_id,relay_url,accepted,coalesce(reason,''),attempts,due_at FROM memory_graph_sync_outcomes WHERE space=? ORDER BY event_id,relay_url`, func(row graphRow) (v SyncRelayOutcome, err error) {
		var due sql.NullInt64
		err = row.Scan(&v.Space, &v.EventID, &v.RelayURL, &v.Accepted, &v.Reason, &v.Attempts, &due)
		v.DueAt = graphFromNullMS(due)
		return
	})
}
func (b *SQLiteBackend) SyncDevices(ctx context.Context, space MemorySpace) ([]SyncDevice, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.db == nil {
		return nil, os.ErrClosed
	}
	if !space.valid() {
		return nil, ErrSyncIneligible
	}
	return syncReadRows(ctx, b.db, space.key(), `SELECT device_id,space,label,paired_at FROM memory_graph_sync_devices WHERE space=? ORDER BY device_id`, func(row graphRow) (v SyncDevice, err error) {
		var at int64
		err = row.Scan(&v.ID, &v.Space, &v.Label, &at)
		v.PairedAt = time.UnixMilli(at).UTC()
		return
	})
}
func (b *SQLiteBackend) RecordSyncOutcome(ctx context.Context, space MemorySpace, v SyncRelayOutcome) error {
	v.Space = space.key()
	if !space.valid() || !validSyncOutcome(v) {
		return ErrSyncIneligible
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.db == nil {
		return os.ErrClosed
	}
	if b.authorityLock == nil {
		return &GraphUnavailableError{"read-only authority"}
	}
	_, err := b.db.ExecContext(ctx, `INSERT INTO memory_graph_sync_outcomes VALUES(?,?,?,?,?,?,?) ON CONFLICT(space,event_id,relay_url) DO UPDATE SET accepted=excluded.accepted,reason=excluded.reason,attempts=excluded.attempts,due_at=excluded.due_at`, v.Space, v.EventID, v.RelayURL, boolInt(v.Accepted), graphNullID(v.Reason), v.Attempts, graphNullMS(v.DueAt))
	return err
}
func (b *SQLiteBackend) RecordSyncDevice(ctx context.Context, space MemorySpace, v SyncDevice) error {
	v.Space = space.key()
	if !space.valid() || !validSyncDevice(v) {
		return ErrSyncIneligible
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.db == nil {
		return os.ErrClosed
	}
	if b.authorityLock == nil {
		return &GraphUnavailableError{"read-only authority"}
	}
	res, err := b.db.ExecContext(ctx, `INSERT INTO memory_graph_sync_devices VALUES(?,?,?,?) ON CONFLICT(device_id) DO UPDATE SET label=excluded.label,paired_at=excluded.paired_at WHERE space=excluded.space`, v.ID, v.Space, v.Label, v.PairedAt.UnixMilli())
	return graphOneRow(res, err)
}

func (b *SQLiteBackend) syncLookupEvent(ctx context.Context, space MemorySpace, id string) (string, bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.db == nil {
		return "", false, os.ErrClosed
	}
	var state string
	err := b.db.QueryRowContext(ctx, `SELECT disposition FROM memory_graph_sync_events WHERE space=? AND event_id=?`, space.key(), id).Scan(&state)
	if err == sql.ErrNoRows {
		return "", false, nil
	}
	return state, err == nil, err
}
