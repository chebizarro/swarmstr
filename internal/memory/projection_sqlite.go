package memory

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"
)

const sqliteProjectionKeys = `kind='projection' AND (work_key GLOB 'mg23:version:*' OR work_key GLOB 'mg23:retire:*')`

func (h *HybridIndex) seedSQLiteProjectionWork(ctx context.Context, b *SQLiteBackend) error {
	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := installSQLiteProjectionWorkTriggers(ctx, tx); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO memory_graph_work(kind,work_key,payload_json,due_at,refs_json)
  SELECT 'projection','mg23:version:'||id,'{}',unixepoch()*1000,json_array(json_object('kind','record','id',id)) FROM memory_records`); err != nil {
		return err
	}
	keys, _ := json.Marshal(h.Index.projectionIDs())
	if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO memory_graph_work(kind,work_key,payload_json,due_at,refs_json)
  SELECT 'projection','mg23:retire:'||value,'{}',unixepoch()*1000,json_array(json_object('kind','record','id',value)) FROM json_each(?) WHERE NOT EXISTS(SELECT 1 FROM memory_records WHERE id=value)`, string(keys)); err != nil {
		return err
	}
	return tx.Commit()
}

func (h *HybridIndex) drainSQLiteProjectionWork(ctx context.Context, b *SQLiteBackend, now time.Time) (time.Time, error) {
	rows, err := b.db.QueryContext(ctx, `SELECT work_key,attempts FROM memory_graph_work WHERE `+sqliteProjectionKeys+` AND due_at<=? ORDER BY due_at,work_key LIMIT 128`, now.UnixMilli())
	if err != nil {
		return time.Time{}, err
	}
	var work []GraphWork
	for rows.Next() {
		var w GraphWork
		if err = rows.Scan(&w.Key, &w.Attempts); err != nil {
			rows.Close()
			return time.Time{}, err
		}
		work = append(work, w)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return time.Time{}, err
	}
	if len(work) != 0 {
		err = h.applySQLiteProjection(ctx, b, work)
		tx, txErr := b.db.BeginTx(ctx, nil)
		if txErr != nil {
			return time.Time{}, txErr
		}
		defer tx.Rollback()
		for _, w := range work {
			if err != nil {
				retry := retryProjection(w, now)
				_, txErr = tx.ExecContext(ctx, `UPDATE memory_graph_work SET attempts=?,due_at=?,last_error=? WHERE kind='projection' AND work_key=?`, retry.Attempts, retry.DueAt.UnixMilli(), retry.LastError, w.Key)
			} else {
				_, txErr = tx.ExecContext(ctx, `DELETE FROM memory_graph_work WHERE kind='projection' AND work_key=?`, w.Key)
			}
			if txErr != nil {
				return time.Time{}, txErr
			}
		}
		if txErr = tx.Commit(); txErr != nil {
			return time.Time{}, txErr
		}
	}
	var due sql.NullInt64
	err = b.db.QueryRowContext(ctx, `SELECT min(due_at) FROM memory_graph_work WHERE `+sqliteProjectionKeys).Scan(&due)
	if !due.Valid || err != nil {
		return time.Time{}, err
	}
	return time.UnixMilli(due.Int64), nil
}

func (h *HybridIndex) applySQLiteProjection(ctx context.Context, b *SQLiteBackend, work []GraphWork) error {
	ids := make([]string, 0, len(work))
	for _, w := range work {
		ids = append(ids, projectionWorkID(w.Key))
	}
	keys, _ := json.Marshal(ids)
	h.mirrorMu.Lock()
	defer h.mirrorMu.Unlock()
	rows, err := b.db.QueryContext(ctx, memoryRecordSelectSQL("")+projectionHeadSQL+` AND r.id IN (SELECT value FROM json_each(?))`, string(keys))
	if err != nil {
		return err
	}
	records, _ := b.scanMemoryRecordRows(rows)
	rows.Close()
	if err = rows.Err(); err != nil {
		return err
	}
	live := make(map[string]IndexedMemory, len(records))
	for _, r := range records {
		live[r.ID] = indexedMemoryFromDoc(r.ToDoc())
	}
	h.Index.applyProjection(ids, live)
	return h.Index.Save()
}

func installSQLiteProjectionWorkTriggers(ctx context.Context, tx *sql.Tx) error {
	// The work shares the committing transaction even when a legacy producer
	// uses the executor directly. Do not queue text or copy visibility state.
	for _, ddl := range []string{
		`CREATE TRIGGER IF NOT EXISTS mg23_projection_insert AFTER INSERT ON memory_records BEGIN
   INSERT OR IGNORE INTO memory_graph_work(kind,work_key,payload_json,due_at,refs_json) VALUES ('projection','mg23:version:'||new.id,'{}',unixepoch()*1000,json_array(json_object('kind','record','id',new.id)));
   END`,
		`CREATE TRIGGER IF NOT EXISTS mg23_projection_retire AFTER UPDATE OF deleted_at,superseded_by ON memory_records
   WHEN old.deleted_at IS NOT new.deleted_at OR old.superseded_by IS NOT new.superseded_by BEGIN
   INSERT OR IGNORE INTO memory_graph_work(kind,work_key,payload_json,due_at,refs_json) VALUES ('projection','mg23:retire:'||new.id,'{}',unixepoch()*1000,json_array(json_object('kind','record','id',new.id)));
   END`,
		`CREATE TRIGGER IF NOT EXISTS mg23_projection_delete AFTER DELETE ON memory_records BEGIN
   INSERT OR IGNORE INTO memory_graph_work(kind,work_key,payload_json,due_at,refs_json) VALUES ('projection','mg23:retire:'||old.id,'{}',unixepoch()*1000,json_array(json_object('kind','record','id',old.id)));
   END`,
	} {
		if _, err := tx.ExecContext(ctx, ddl); err != nil {
			return err
		}
	}
	return nil
}
