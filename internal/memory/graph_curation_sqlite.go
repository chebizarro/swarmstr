package memory

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

// Both the record and lineage seams matter: depending on the writer the
// first record can precede or follow its head pointer. Old subjects must also
// be queued on relabel or retirement. Triggers coalesce within the transaction
// and across commits until the worker consumes the subject. The job rescans
// admitted heads, not the triggering record; it must also run after erasure.
func configureCurationTriggers(ctx context.Context, tx *sql.Tx, disabled bool) error {
	if _, err := tx.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS memory_records_curation_subject ON memory_records(partition_key,subject,id)`); err != nil {
		return err
	}
	const enqueue = `INSERT INTO memory_graph_work(kind,work_key,payload_json,due_at)
 SELECT 'curation',json_array(r.partition_key,r.subject),json_object('Partition',r.partition_key,'Subject',r.subject),1
 FROM memory_records r WHERE r.partition_key NOT IN ('','mg1:["quarantine"]') AND r.subject<>'' AND `
	const coalesce = ` ON CONFLICT(kind,work_key) DO NOTHING; `
	const current = ` AND EXISTS (SELECT 1 FROM memory_lineages l WHERE l.id=r.lineage_id AND l.head_record_id=r.id AND l.retired_at IS NULL)`
	// Before-update uses the old subject even when this UPDATE moves partitions.
	for _, t := range []struct{ name, event, where string }{
		{"record_insert", "AFTER INSERT ON memory_records", "r.id=NEW.id" + current},
		{"record_before_update", `BEFORE UPDATE OF subject,partition_key,text,deleted_at,valid_from,valid_until,external_tool_taint,network_taint ON memory_records WHEN
   OLD.subject IS NOT NEW.subject OR OLD.partition_key IS NOT NEW.partition_key OR OLD.text IS NOT NEW.text OR OLD.deleted_at IS NOT NEW.deleted_at OR
   OLD.valid_from IS NOT NEW.valid_from OR OLD.valid_until IS NOT NEW.valid_until OR OLD.external_tool_taint IS NOT NEW.external_tool_taint OR OLD.network_taint IS NOT NEW.network_taint`, "r.id=OLD.id" + current},
		{"record_after_update", `AFTER UPDATE OF subject,partition_key ON memory_records WHEN OLD.subject IS NOT NEW.subject OR OLD.partition_key IS NOT NEW.partition_key`, "r.id=NEW.id" + current},
		{"record_delete", "BEFORE DELETE ON memory_records", "r.id=OLD.id" + current},
		{"lineage_insert", "AFTER INSERT ON memory_lineages", "r.id=NEW.head_record_id"},
		{"lineage_update", `AFTER UPDATE OF head_record_id,retired_at ON memory_lineages WHEN OLD.head_record_id IS NOT NEW.head_record_id OR OLD.retired_at IS NOT NEW.retired_at`, "r.id IN (OLD.head_record_id,NEW.head_record_id)"},
		{"lineage_delete", "BEFORE DELETE ON memory_lineages", "r.id=OLD.head_record_id"},
	} {
		statement := `CREATE TRIGGER IF NOT EXISTS mg52_` + t.name + ` ` + t.event + ` BEGIN ` + enqueue + t.where + coalesce + ` END`
		if disabled {
			// Existing authorities already have the enqueue triggers. Leave
			// their durable work rows alone while disabling the producers.
			statement = `DROP TRIGGER IF EXISTS mg52_` + t.name
		}
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return err
		}
	}
	return nil
}

func (b *SQLiteBackend) graphCurationDisabled() bool { return b.recovery.CurationDisabled }

func (b *SQLiteBackend) curationWakeup() <-chan struct{} {
	b.maintenanceWakeup.channel()
	return b.maintenanceWakeup.curation
}

func sqliteCurationDiagnostics(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}) (d GraphCurationDiagnostics, err error) {
	var raw string
	err = q.QueryRowContext(ctx, `SELECT payload_json FROM memory_graph_work WHERE kind='curation' AND work_key='diagnostics'`).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return d, nil
	}
	if err == nil {
		err = json.Unmarshal([]byte(raw), &d)
	}
	return
}

func (b *SQLiteBackend) curate(ctx context.Context, now time.Time, pair []string) (bool, int, error) {
	if b.graphCurationDisabled() {
		return false, 0, nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	// database/sql can claim a canceled transaction for asynchronous
	// rollback. In that case tx.Rollback returns ErrTxDone before the
	// driver finishes; closing the reserved connection waits for it.
	conn, err := b.db.Conn(ctx)
	if err != nil {
		return false, 0, err
	}
	defer conn.Close()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return false, 0, err
	}
	defer tx.Rollback()
	var subject curationSubject
	var workKey string
	query := memoryRecordSelectSQL("") + ` FROM memory_records r JOIN memory_lineages l ON l.id=r.lineage_id AND l.head_record_id=r.id AND l.partition_key=r.partition_key
 WHERE l.retired_at IS NULL AND r.deleted_at IS NULL AND r.partition_key NOT IN ('','mg1:["quarantine"]')` + enrichmentSQLAdmitted
	args := []any{now.UTC().Format(time.RFC3339)}
	if pair == nil {
		var payload string
		err = tx.QueryRowContext(ctx, `SELECT work_key,payload_json FROM memory_graph_work WHERE kind='curation' AND work_key<>'diagnostics' ORDER BY due_at,work_key LIMIT 1`).Scan(&workKey, &payload)
		if errors.Is(err, sql.ErrNoRows) {
			return false, 0, nil
		}
		if err != nil {
			return false, 0, err
		}
		if err = json.Unmarshal([]byte(payload), &subject); err != nil {
			return false, 0, err
		}
		query += ` AND r.partition_key=?2 AND r.subject=?3 ORDER BY r.id LIMIT ?4`
		args = append(args, subject.Partition, subject.Subject, curationRecordLimit+1)
	} else {
		query += ` AND r.id IN (?2,?3) ORDER BY r.id`
		args = append(args, pair[0], pair[1])
	}
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return false, 0, err
	}
	records, _ := b.scanMemoryRecordRows(rows)
	if err = errors.Join(rows.Err(), rows.Close()); err != nil {
		return false, 0, err
	}
	if pair != nil {
		if len(records) != 2 || records[0].PartitionKey != records[1].PartitionKey || records[0].Subject != records[1].Subject {
			return false, 0, nil
		}
		subject.Partition = records[0].PartitionKey
	}
	e := sqliteGraphExecutor{ctx: ctx, tx: tx, backend: b, actor: GraphActor{ID: curationActor, PartitionKey: subject.Partition, Now: now}}
	truncated, dropped, err := runCuration(records, now, func(p PutGraphLink) error {
		var known bool
		if err := e.row(`SELECT EXISTS(SELECT 1 FROM memory_graph_links WHERE link_id=?1 UNION ALL
   SELECT 1 FROM memory_graph_denials WHERE kind='assertion' AND id=?1 UNION ALL
	SELECT 1 FROM memory_graph_scoped_denials WHERE partition_key=?2 AND kind='assertion' AND id=?1 UNION ALL
	SELECT 1 FROM memory_graph_links l JOIN memory_graph_link_revisions r ON r.revision_id=l.head_revision_id
	WHERE l.partition_key=?2 AND l.kind='contradicts' AND l.src_lineage_id=?3 AND l.dst_lineage_id=?4
		AND l.producer=?5 AND r.state='removed')`, p.Link.LinkID, subject.Partition, p.Link.SrcLineageID, p.Link.DstLineageID, curationActor).Scan(&known); err != nil || known {
			return err
		}
		change, err := normalizeGraphChange(p, e.actor)
		if err != nil {
			return err
		}
		return e.apply(change, nil)
	})
	if err != nil {
		return false, 0, err
	}
	if pair == nil {
		if _, err := tx.ExecContext(ctx, `DELETE FROM memory_graph_work WHERE kind='curation' AND work_key=?`, workKey); err != nil {
			return false, 0, err
		}
	}
	d, err := sqliteCurationDiagnostics(ctx, tx)
	if err != nil {
		return false, 0, err
	}
	d.add(truncated, dropped)
	if _, err = tx.ExecContext(ctx, `INSERT INTO memory_graph_work(kind,work_key,payload_json,due_at) VALUES('curation','diagnostics',?,1)
  ON CONFLICT(kind,work_key) DO UPDATE SET payload_json=excluded.payload_json`, recordJSON(d)); err != nil {
		return false, 0, err
	}
	if err = e.commit(); err != nil {
		return false, 0, err
	}
	if len(e.receipt.Changed) > 0 {
		b.clearCacheLocked()
		b.maintenanceWakeup.Notify()
	}
	return true, len(e.receipt.Changed), nil
}
