package memory

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// purgeDeniedGraphDependencies runs behind the same denial fence as the
// existing record purge; graph data cannot outlive its forgotten evidence.
func purgeDeniedGraphDependencies(ctx context.Context, tx *sql.Tx, now time.Time) error {
	for _, stmt := range []string{
		`INSERT OR IGNORE INTO memory_graph_denials SELECT 'record',r.id,?1 FROM memory_records r JOIN forgotten_records f ON f.id=r.id WHERE r.lineage_id<>''`,
		`INSERT OR IGNORE INTO memory_graph_denials SELECT 'lineage',l.id,?1 FROM memory_lineages l JOIN forgotten_records f ON f.id=l.head_record_id`,
		`INSERT OR IGNORE INTO memory_graph_denials SELECT 'assertion',v.link_id,?1 FROM memory_graph_link_revisions v JOIN memory_graph_evidence e ON e.object_kind='link' AND e.revision_id=v.revision_id JOIN forgotten_records f ON f.id=e.record_id`,
		`UPDATE memory_lineages SET head_record_id=NULL,retired_at=COALESCE(retired_at,?1) WHERE head_record_id IN (SELECT id FROM forgotten_records)`,
	} {
		if _, err := tx.ExecContext(ctx, stmt, now.UnixMilli()); err != nil {
			return err
		}
	}
	for _, stmt := range []string{
		`DELETE FROM memory_legacy_assertion_quarantine WHERE src_record_id IN (SELECT id FROM forgotten_records) OR dst_record_id IN (SELECT id FROM forgotten_records)`,
		`DELETE FROM memory_graph_work WHERE work_key IN (SELECT id FROM forgotten_records UNION SELECT id FROM memory_graph_denials)`,
		`DELETE FROM memory_graph_link_revisions WHERE link_id IN (SELECT id FROM memory_graph_denials WHERE kind='assertion')`,
		`DELETE FROM memory_graph_links WHERE link_id IN (SELECT id FROM memory_graph_denials WHERE kind='assertion')`,
		`DELETE FROM memory_graph_decisions WHERE id IN (SELECT revision_id FROM memory_graph_evidence e JOIN forgotten_records f ON f.id=e.record_id WHERE e.object_kind='entity_decision')`,
		`DELETE FROM memory_graph_assignments WHERE mention_id IN (SELECT id FROM memory_graph_mentions WHERE record_id IN (SELECT id FROM forgotten_records))`,
		`DELETE FROM memory_graph_aliases WHERE mention_id IN (SELECT id FROM memory_graph_mentions WHERE record_id IN (SELECT id FROM forgotten_records))`,
		`DELETE FROM memory_graph_mentions WHERE record_id IN (SELECT id FROM forgotten_records)`,
		`DELETE FROM memory_graph_evidence WHERE record_id IN (SELECT id FROM forgotten_records)
		OR (object_kind='link' AND revision_id NOT IN (SELECT revision_id FROM memory_graph_link_revisions))
		OR (object_kind='mention' AND revision_id NOT IN (SELECT id FROM memory_graph_mentions))
		OR (object_kind='assignment' AND revision_id NOT IN (SELECT revision_id FROM memory_graph_assignments))
		OR (object_kind='entity_decision' AND revision_id NOT IN (SELECT id FROM memory_graph_decisions))`,
	} {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return err
		}
	}
	return nil
}

// SQL admission also protects direct SQL imports, repair and backfill, which do
// not all go through the Store interface.
func (b *SQLiteBackend) initForgetSchema() error {
	if _, err := b.db.Exec(`
  CREATE TABLE IF NOT EXISTS forgotten_sessions (session_id TEXT PRIMARY KEY);
  CREATE TABLE IF NOT EXISTS forgotten_records (id TEXT PRIMARY KEY);
 `); err != nil {
		return err
	}
	for _, table := range []struct{ name, session, id string }{
		{"chunks", "session_id", "id"},
		{"memory_records", "source_session_id", "id"},
		{"memory_sources", "session_id", "record_id"},
		{"memory_embeddings", "", "record_id"},
		{"memory_events_outbox", "", "record_id"},
		{"memory_nostr_provenance", "", "record_id"},
		{"reindex_status", "", "record_id"},
		{"recall_tracking", "", "memory_id"},
	} {
		predicate := "EXISTS (SELECT 1 FROM forgotten_records WHERE id = new." + table.id + ")"
		if table.session != "" {
			predicate += " OR EXISTS (SELECT 1 FROM forgotten_sessions WHERE session_id = new." + table.session + ")"
		}
		for _, op := range []string{"INSERT", "UPDATE"} {
			if _, err := b.db.Exec(fmt.Sprintf("CREATE TRIGGER IF NOT EXISTS forget_%s_%s BEFORE %s ON %s WHEN %s BEGIN SELECT RAISE(IGNORE); END", table.name, op, op, table.name, predicate)); err != nil {
				return err
			}
		}
	}
	return nil
}

func sqliteMemoryBlocked(exec sqliteReadWriter, session, id string) (bool, error) {
	var blocked bool
	err := exec.QueryRow(`SELECT EXISTS (SELECT 1 FROM forgotten_sessions WHERE session_id=?) OR EXISTS(SELECT 1 FROM forgotten_records WHERE id=?)`, session, id).Scan(&blocked)
	return blocked, err
}

func (b *SQLiteBackend) purgeForgotten(ctx context.Context, e forgetEntry) error {
	return b.WithMaintenanceLock(func() error {
		b.mu.Lock()
		defer b.mu.Unlock()
		tx, err := b.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		for _, alias := range e.Aliases {
			if alias == "" {
				continue
			}
			if _, err := tx.Exec(`INSERT OR IGNORE INTO forgotten_sessions VALUES (?)`, alias); err != nil {
				return err
			}
		}
		for _, id := range e.IDs {
			if _, err := tx.Exec(`INSERT OR IGNORE INTO forgotten_records VALUES (?)`, id); err != nil {
				return err
			}
		}
		for _, path := range e.Files {
			id := StableMemoryRecordID("session-summary", path)
			if _, err := tx.Exec(`INSERT OR IGNORE INTO forgotten_records VALUES (?)`, id); err != nil {
				return err
			}
		}
		for _, stmt := range []string{
			`INSERT OR IGNORE INTO forgotten_records SELECT id FROM chunks WHERE session_id IN (SELECT session_id FROM forgotten_sessions)`,
			`INSERT OR IGNORE INTO forgotten_records SELECT id FROM memory_records WHERE source_session_id IN (SELECT session_id FROM forgotten_sessions)`,
			`INSERT OR IGNORE INTO forgotten_records SELECT record_id FROM memory_sources WHERE session_id IN (SELECT session_id FROM forgotten_sessions)`,
			`INSERT OR IGNORE INTO forgotten_records WITH RECURSIVE descendants(id) AS (
      SELECT id FROM forgotten_records UNION
      SELECT c.id FROM descendants d JOIN recall_tracking t ON t.memory_id=d.id
        JOIN chunks c ON c.id=t.promoted_to AND c.source='promotion'
    ) SELECT id FROM descendants`,
			`INSERT OR IGNORE INTO forgotten_records WITH RECURSIVE descendants(id) AS (
			 SELECT id FROM forgotten_records UNION
			 SELECT src.record_id FROM descendants d
			 JOIN memory_graph_evidence target ON target.record_id=d.id AND target.object_kind='link' AND target.role='target'
			 JOIN memory_graph_link_revisions rev ON rev.revision_id=target.revision_id
			JOIN memory_graph_links link ON link.link_id=rev.link_id AND (link.kind='derived_from' OR (link.kind='supersedes' AND link.src_lineage_id=link.dst_lineage_id))
			 JOIN memory_graph_evidence src ON src.object_kind='link' AND src.revision_id=rev.revision_id AND src.role='source'
			) SELECT id FROM descendants`,
		} {
			if _, err := tx.ExecContext(ctx, stmt); err != nil {
				return err
			}
		}
		if err := purgeDeniedGraphDependencies(ctx, tx, time.Now().UTC()); err != nil {
			return err
		}
		for _, stmt := range []string{
			`DELETE FROM embedding_cache WHERE hash IN (
      SELECT hash FROM chunks WHERE id IN (SELECT id FROM forgotten_records)
      UNION SELECT hash FROM memory_records WHERE id IN (SELECT id FROM forgotten_records))`,
			`DELETE FROM chunks WHERE id IN (SELECT id FROM forgotten_records)`,
			`DELETE FROM memory_records WHERE id IN (SELECT id FROM forgotten_records)`,
			`DELETE FROM memory_sources WHERE record_id IN (SELECT id FROM forgotten_records)`,
			`DELETE FROM memory_embeddings WHERE record_id IN (SELECT id FROM forgotten_records)`,
			`DELETE FROM memory_events_outbox WHERE record_id IN (SELECT id FROM forgotten_records)`,
			`DELETE FROM memory_nostr_provenance WHERE record_id IN (SELECT id FROM forgotten_records)`,
			`DELETE FROM recall_tracking WHERE memory_id IN (SELECT id FROM forgotten_records)`,
			`DELETE FROM reindex_status WHERE record_id IN (SELECT id FROM forgotten_records)`,
		} {
			if _, err := tx.Exec(stmt); err != nil {
				return err
			}
		}
		for _, table := range []struct{ name, stmt string }{
			{"memory_reflection_candidates", `DELETE FROM memory_reflection_candidates WHERE source_session_id IN (SELECT session_id FROM forgotten_sessions) OR applied_record_id IN (SELECT id FROM forgotten_records)
      OR EXISTS (SELECT 1 FROM json_each(source_ids) j JOIN forgotten_records f ON f.id=j.value)
      OR EXISTS (SELECT 1 FROM json_each(target_ids) j JOIN forgotten_records f ON f.id=j.value)`},
			{"chunks_vec", `DELETE FROM chunks_vec WHERE memory_id IN (SELECT id FROM forgotten_records)`},
			{"dream_diary", `DELETE FROM memory_events_outbox WHERE record_id IN (SELECT d.id FROM dream_diary d WHERE EXISTS(SELECT 1 FROM json_each(d.candidate_ids) j JOIN forgotten_records f ON f.id=j.value) OR EXISTS(SELECT 1 FROM json_each(d.promoted_record_ids) j JOIN forgotten_records f ON f.id=j.value));
                    DELETE FROM dream_diary WHERE EXISTS(SELECT 1 FROM json_each(candidate_ids) j JOIN forgotten_records f ON f.id=j.value) OR EXISTS(SELECT 1 FROM json_each(promoted_record_ids) j JOIN forgotten_records f ON f.id=j.value)`},
			{"dream_diary_runs", `DELETE FROM dream_diary_runs WHERE EXISTS(SELECT 1 FROM json_tree(entries_json) j JOIN forgotten_records f ON f.id=j.atom)`},
		} {
			var exists bool
			if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name=?)`, table.name).Scan(&exists); err != nil {
				return err
			}
			if exists {
				if _, err := tx.Exec(table.stmt); err != nil {
					return err
				}
			}
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		b.clearCacheLocked()
		return nil
	})
}
