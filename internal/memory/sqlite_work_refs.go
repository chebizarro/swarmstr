package memory

import (
	"context"
	"database/sql"
	"encoding/json"
)

const sqliteWorkRefColumns = `CHECK(json_valid(refs_json) AND json_type(refs_json)='array')`

// Explicit refs live with their work row. The transactional triggers keep the
// reverse indexes in sync even on direct SQL producers and worker completion.
func migrateSQLiteWorkRefs(ctx context.Context, tx *sql.Tx) error {
	var migrated bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pragma_table_info('memory_graph_work') WHERE name='refs_json')`).Scan(&migrated); err != nil {
		return err
	}
	if !migrated {
		for _, table := range []string{"memory_graph_work", "memory_graph_sync_signer"} {
			if _, err := tx.ExecContext(ctx, `ALTER TABLE `+table+` ADD COLUMN refs_json TEXT NOT NULL DEFAULT '[]' `+sqliteWorkRefColumns); err != nil {
				return err
			}
		}
	}
	for _, q := range []struct{ table, index, first, second string }{
		{"memory_graph_work", "memory_graph_work_refs", "kind", "work_key"},
		{"memory_graph_sync_signer", "memory_graph_signer_refs", "space", "id"},
	} {
		if err := installWorkRefIndex(ctx, tx, q.table, q.index, q.first, q.second); err != nil {
			return err
		}
	}
	if migrated {
		return nil
	}
	// Reinstall existing producer triggers, but do not turn on workers that were
	// not configured. Subsequent opens need neither DDL nor payload decoding.
	for _, producer := range []struct {
		names   []string
		install func(context.Context, *sql.Tx) error
	}{
		{[]string{"mg23_projection_insert", "mg23_projection_retire", "mg23_projection_delete"}, installSQLiteProjectionWorkTriggers},
		{[]string{"mg51_record_insert", "mg51_head_insert", "mg51_head_update"}, installSQLiteEnrichmentTriggers},
	} {
		var existed bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='trigger' AND name=?)`, producer.names[0]).Scan(&existed); err != nil {
			return err
		}
		if existed {
			for _, name := range producer.names {
				if _, err := tx.ExecContext(ctx, "DROP TRIGGER IF EXISTS "+name); err != nil {
					return err
				}
			}
			if err := producer.install(ctx, tx); err != nil {
				return err
			}
		}
	}
	return backfillSQLiteWorkRefs(ctx, tx)
}

func installWorkRefIndex(ctx context.Context, tx *sql.Tx, table, index, first, second string) error {
	cols := first + "," + second
	var complete bool
	if err := tx.QueryRowContext(ctx, `SELECT count(*)=5 FROM sqlite_schema WHERE name IN(?1,?1||'_reverse',?1||'_insert',?1||'_update',?1||'_delete')`, index).Scan(&complete); err != nil || complete {
		return err
	}
	qualify := func(prefix string) string { return prefix + "." + first + "," + prefix + "." + second }
	remove := `DELETE FROM ` + index + ` WHERE (` + cols + `)=(` + qualify("OLD") + `); `
	fields := `json_extract(value,'$.kind'),json_extract(value,'$.id')`
	insert := `INSERT INTO ` + index + ` SELECT DISTINCT ` + qualify("NEW") + `,` + fields + ` FROM json_each(NEW.refs_json); `
	for _, ddl := range []string{
		`CREATE TABLE IF NOT EXISTS ` + index + ` (` + first + ` TEXT NOT NULL,` + second + ` TEXT NOT NULL,ref_kind TEXT NOT NULL CHECK(ref_kind IN ('record','lineage','link','link_revision','mention','assignment','entity','entity_decision','session','replica_object','sync_event')),ref_id TEXT NOT NULL CHECK(length(ref_id)>0),PRIMARY KEY(` + cols + `,ref_kind,ref_id)) WITHOUT ROWID`,
		`CREATE INDEX IF NOT EXISTS ` + index + `_reverse ON ` + index + `(ref_kind,ref_id,` + cols + `)`,
		`CREATE TRIGGER IF NOT EXISTS ` + index + `_insert AFTER INSERT ON ` + table + ` BEGIN ` + insert + ` END`,
		`CREATE TRIGGER IF NOT EXISTS ` + index + `_update AFTER UPDATE OF refs_json ON ` + table + ` WHEN OLD.refs_json<>NEW.refs_json BEGIN ` + remove + insert + ` END`,
		`CREATE TRIGGER IF NOT EXISTS ` + index + `_delete AFTER DELETE ON ` + table + ` BEGIN ` + remove + ` END`,
		// If a missing trigger left drift, rebuild from authoritative refs, never
		// the payload. On first migration these arrays are empty until backfill.
		`DELETE FROM ` + index,
		`INSERT INTO ` + index + ` SELECT DISTINCT ` + qualify("w") + `,` + fields + ` FROM ` + table + ` w CROSS JOIN json_each(w.refs_json)`,
	} {
		if _, err := tx.ExecContext(ctx, ddl); err != nil {
			return err
		}
	}
	return nil
}

func backfillSQLiteWorkRefs(ctx context.Context, tx *sql.Tx) error {
	catalog := map[string][]GraphWorkRef{}
	refs, err := readSQLiteWorkRefSet(ctx, tx, `SELECT 'record',id FROM memory_records UNION ALL SELECT 'lineage',id FROM memory_lineages
 UNION ALL SELECT 'session',source_session_id FROM memory_records WHERE source_session_id<>''
 UNION ALL SELECT 'link',link_id FROM memory_graph_links UNION ALL SELECT 'link_revision',revision_id FROM memory_graph_link_revisions
 UNION ALL SELECT 'mention',id FROM memory_graph_mentions UNION ALL SELECT 'assignment',revision_id FROM memory_graph_assignments
 UNION ALL SELECT 'entity',id FROM memory_graph_entities UNION ALL SELECT 'entity_decision',id FROM memory_graph_decisions`)
	if err != nil {
		return err
	}
	for r := range refs {
		catalog[r.ID] = append(catalog[r.ID], r)
	}
	works, err := syncReadRows(ctx, tx, "", `SELECT kind,work_key,payload_json FROM memory_graph_work WHERE ?=''`, func(row graphRow) (w GraphWork, err error) {
		var body string
		err = row.Scan(&w.Kind, &w.Key, &body)
		w.Payload = []byte(body)
		return
	})
	if err != nil {
		return err
	}
	for _, w := range works {
		if refs := legacyWorkRefs(w, catalog); len(refs) > 0 {
			if _, err := tx.ExecContext(ctx, `UPDATE memory_graph_work SET refs_json=? WHERE kind=? AND work_key=?`, workRefsJSON(refs), w.Kind, w.Key); err != nil {
				return err
			}
		}
	}
	jobs, err := syncReadRows(ctx, tx, "", `SELECT work_json FROM memory_graph_sync_signer WHERE ?=''`, func(row graphRow) (w syncSignerWork, err error) {
		var raw []byte
		if err = row.Scan(&raw); err == nil {
			err = json.Unmarshal(raw, &w)
		}
		return
	})
	if err != nil {
		return err
	}
	for _, w := range jobs {
		refs := w.dependencyRefs(nil)
		// Existing jobs used typed receipt changes. Recover their transitive local
		// dependencies from the authoritative graph rather than arbitrary strings.
		deps, err := readSQLiteWorkRefSet(ctx, tx, sqliteSignerLegacyDependencies, workRefsJSON(refs))
		if err != nil {
			return err
		}
		for r := range deps {
			refs = append(refs, r)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE memory_graph_sync_signer SET refs_json=? WHERE space=? AND id=?`, workRefsJSON(sortWorkRefs(refs)), w.Space, w.ID); err != nil {
			return err
		}
	}
	return nil
}

const sqliteTypedWorkInput = `SELECT json_extract(value,'$.kind') AS kind,json_extract(value,'$.id') AS id FROM json_each(?1)`
const sqliteWorkBlocked = `WITH refs(kind,id) AS (` + sqliteTypedWorkInput + `)
 SELECT EXISTS(SELECT 1 FROM refs i WHERE
  (i.kind='record' AND (EXISTS(SELECT 1 FROM forgotten_records WHERE id=i.id) OR EXISTS(SELECT 1 FROM memory_records WHERE id=i.id AND deleted_at IS NOT NULL))) OR
  (i.kind='session' AND EXISTS(SELECT 1 FROM forgotten_sessions WHERE session_id=i.id)) OR
  (i.kind='lineage' AND EXISTS(SELECT 1 FROM memory_lineages WHERE id=i.id AND retired_at IS NOT NULL)) OR
  EXISTS(SELECT 1 FROM memory_graph_denials WHERE kind=CASE i.kind WHEN 'link' THEN 'assertion' ELSE i.kind END AND id=i.id) OR
  EXISTS(SELECT 1 FROM memory_graph_erasure_edges WHERE kind='work' AND src=i.id AND dst IN(i.id,'ref:'||i.kind)))`

func readSQLiteWorkRefSet(ctx context.Context, tx *sql.Tx, query string, args ...any) (map[GraphWorkRef]bool, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	refs := map[GraphWorkRef]bool{}
	for rows.Next() {
		var r GraphWorkRef
		if err := rows.Scan(&r.Kind, &r.ID); err != nil {
			return nil, err
		}
		if r.valid() {
			refs[r] = true
		}
	}
	return refs, rows.Err()
}

func dropSQLiteWorkRefs(ctx context.Context, tx *sql.Tx, refs map[GraphWorkRef]bool) error {
	if len(refs) == 0 {
		return nil
	}
	list := make([]GraphWorkRef, 0, len(refs))
	for r := range refs {
		list = append(list, r)
	}
	raw := workRefsJSON(list)
	for _, stmt := range []string{
		`DELETE FROM memory_graph_work WHERE (kind,work_key) IN (
   SELECT w.kind,w.work_key FROM (` + sqliteTypedWorkInput + `) r CROSS JOIN memory_graph_work_refs w INDEXED BY memory_graph_work_refs_reverse
   WHERE w.ref_kind=r.kind AND w.ref_id=r.id AND NOT(w.kind='markdown' AND w.work_key GLOB 'forget-record:*'))`,
		`DELETE FROM memory_graph_sync_signer WHERE (space,id) IN (
   SELECT w.space,w.id FROM (` + sqliteTypedWorkInput + `) r CROSS JOIN memory_graph_signer_refs w INDEXED BY memory_graph_signer_refs_reverse
   WHERE w.ref_kind=r.kind AND w.ref_id=r.id)`,
	} {
		if _, err := tx.ExecContext(ctx, stmt, raw); err != nil {
			return err
		}
	}
	return nil
}

const sqliteSignerLegacyDependencies = `WITH refs(kind,id) AS (` + sqliteTypedWorkInput + `),
 revs(kind,id) AS (
  SELECT 'link',l.head_revision_id FROM memory_graph_links l JOIN refs r ON r.kind='link' AND r.id=l.link_id
  UNION SELECT 'assignment',m.head_assignment_id FROM memory_graph_mentions m JOIN refs r ON r.kind='mention' AND r.id=m.id
  UNION SELECT kind,id FROM refs WHERE kind IN('mention','assignment','entity','entity_decision')
 ) SELECT 'link_revision',id FROM revs WHERE kind='link' UNION
 SELECT 'assignment',id FROM revs WHERE kind='assignment' AND id IS NOT NULL UNION
 SELECT 'lineage',l.src_lineage_id FROM memory_graph_links l JOIN refs r ON r.kind='link' AND r.id=l.link_id UNION
 SELECT 'lineage',l.dst_lineage_id FROM memory_graph_links l JOIN refs r ON r.kind='link' AND r.id=l.link_id UNION
 SELECT 'record',e.record_id FROM memory_graph_evidence e JOIN revs r ON r.kind=e.object_kind AND r.id=e.revision_id UNION
 SELECT 'record',m.record_id FROM memory_graph_mentions m JOIN refs r ON r.kind='mention' AND r.id=m.id UNION
 SELECT 'record',l.head_record_id FROM memory_lineages l JOIN refs r ON r.kind='lineage' AND r.id=l.id WHERE l.head_record_id IS NOT NULL`

const sqliteForgottenVersionWorkRefs = `WITH head(id) AS (SELECT id FROM memory_lineages WHERE id=?2 AND head_record_id=?1),
 links(id) AS (
  SELECT link_id FROM memory_graph_links WHERE src_lineage_id IN(SELECT id FROM head) OR dst_lineage_id IN(SELECT id FROM head)
  UNION SELECT v.link_id FROM memory_graph_link_revisions v JOIN memory_graph_evidence e
   ON e.object_kind='link' AND e.revision_id=v.revision_id WHERE e.record_id=?1
 ), mentions(id) AS (
  SELECT id FROM memory_graph_mentions WHERE record_id=?1
 ), assignments(id) AS (
  SELECT revision_id FROM memory_graph_assignments WHERE mention_id IN(SELECT id FROM mentions)
  UNION SELECT revision_id FROM memory_graph_evidence WHERE record_id=?1 AND object_kind='assignment'
 )
 SELECT 'record',?1 UNION SELECT 'lineage',id FROM head UNION SELECT 'link',id FROM links
 UNION SELECT 'link_revision',revision_id FROM memory_graph_link_revisions WHERE link_id IN(SELECT id FROM links)
 UNION SELECT 'mention',id FROM mentions UNION SELECT 'assignment',id FROM assignments
 UNION SELECT 'entity_decision',decision_id FROM memory_graph_assignments WHERE revision_id IN(SELECT id FROM assignments) AND decision_id IS NOT NULL
 UNION SELECT object_kind,revision_id FROM memory_graph_evidence WHERE record_id=?1 AND object_kind<>'link'`
