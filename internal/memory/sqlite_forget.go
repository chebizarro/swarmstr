package memory

import (
	"context"
	"fmt"
)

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
