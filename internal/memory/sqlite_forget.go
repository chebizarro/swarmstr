package memory

import (
	"context"
	"database/sql"
	"encoding/json"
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
		`INSERT OR IGNORE INTO memory_graph_denials SELECT 'assertion',link_id,?1 FROM memory_graph_links WHERE src_lineage_id IN (SELECT id FROM memory_graph_denials WHERE kind='lineage') OR dst_lineage_id IN (SELECT id FROM memory_graph_denials WHERE kind='lineage')`,
		`INSERT OR IGNORE INTO memory_graph_scoped_denials SELECT r.partition_key,'record',r.id,?1 FROM memory_records r JOIN forgotten_records f ON f.id=r.id WHERE r.partition_key<>'' AND r.partition_key<>'mg1:["quarantine"]'`,
		`INSERT OR IGNORE INTO memory_graph_scoped_denials SELECT r.partition_key,'session',f.session_id,?1 FROM memory_records r JOIN forgotten_sessions f ON f.session_id=r.source_session_id WHERE r.partition_key<>'' AND r.partition_key<>'mg1:["quarantine"]'`,
		`INSERT OR IGNORE INTO memory_graph_scoped_denials SELECT l.partition_key,'lineage',l.id,?1 FROM memory_lineages l JOIN forgotten_records f ON f.id=l.head_record_id WHERE l.partition_key<>'mg1:["quarantine"]'`,
		`INSERT OR IGNORE INTO memory_graph_scoped_denials SELECT l.partition_key,'assertion',l.link_id,?1 FROM memory_graph_links l JOIN memory_graph_denials d ON d.kind='assertion' AND d.id=l.link_id`,
		`UPDATE memory_lineages SET head_record_id=NULL,retired_at=COALESCE(retired_at,?1),pinned=0,pinned_at=NULL,pinned_by=NULL WHERE head_record_id IN (SELECT id FROM forgotten_records)`,
	} {
		if _, err := tx.ExecContext(ctx, stmt, now.UnixMilli()); err != nil {
			return err
		}
	}
	for _, stmt := range []string{
		`DELETE FROM memory_legacy_assertion_quarantine WHERE src_record_id IN (SELECT id FROM forgotten_records) OR dst_record_id IN (SELECT id FROM forgotten_records) OR EXISTS (SELECT 1 FROM json_tree(evidence_json) j JOIN forgotten_records f ON f.id=j.atom)`,
		`CREATE TEMP TABLE graph_forget_keys (kind TEXT, id TEXT, PRIMARY KEY(kind,id)) WITHOUT ROWID`,
		`INSERT OR IGNORE INTO graph_forget_keys SELECT 'record',id FROM forgotten_records UNION SELECT 'session',session_id FROM forgotten_sessions UNION SELECT kind,id FROM memory_graph_denials WHERE kind IN ('record','lineage','assertion') UNION SELECT CASE object_kind WHEN 'link' THEN 'link_revision' ELSE object_kind END,revision_id FROM memory_graph_evidence WHERE record_id IN (SELECT id FROM forgotten_records) UNION SELECT 'link_revision',revision_id FROM memory_graph_link_revisions WHERE link_id IN (SELECT id FROM memory_graph_denials WHERE kind='assertion') UNION SELECT 'mention',id FROM memory_graph_mentions WHERE record_id IN (SELECT id FROM forgotten_records)`,
		`INSERT OR IGNORE INTO graph_forget_keys WITH RECURSIVE erased_assignment(id) AS (
		 SELECT a.revision_id FROM memory_graph_assignments a JOIN memory_graph_mentions m ON m.id=a.mention_id
		 WHERE m.record_id IN (SELECT id FROM forgotten_records) OR m.id IN (SELECT id FROM graph_forget_keys WHERE kind='mention') OR a.entity_id IN (SELECT id FROM graph_forget_keys WHERE kind='entity') OR a.revision_id IN (SELECT id FROM graph_forget_keys WHERE kind='assignment')
		 UNION SELECT a.revision_id FROM memory_graph_assignments a JOIN erased_assignment p ON a.previous_revision_id=p.id
		) SELECT 'assignment',id FROM erased_assignment`,
		`INSERT OR IGNORE INTO graph_forget_keys WITH RECURSIVE erased_decision(id) AS (
		 SELECT d.id FROM memory_graph_decisions d WHERE d.id IN (SELECT id FROM graph_forget_keys WHERE kind='entity_decision') OR EXISTS (SELECT 1 FROM json_tree(d.changes_json) j JOIN graph_forget_keys k ON k.kind='assignment' AND k.id=j.atom)
		 UNION SELECT d.id FROM memory_graph_decisions d JOIN erased_decision p ON d.inverse_of=p.id
		) SELECT 'entity_decision',id FROM erased_decision`,
		`INSERT OR IGNORE INTO memory_graph_erasure_edges SELECT 'work',id,'ref:'||CASE kind WHEN 'assertion' THEN 'link' ELSE kind END FROM graph_forget_keys WHERE kind IN ('assertion','link_revision','mention','assignment','entity_decision','entity')`,
		`DELETE FROM memory_graph_work WHERE (kind,work_key) IN (
   SELECT w.kind,w.work_key FROM graph_forget_keys k CROSS JOIN memory_graph_work_refs w INDEXED BY memory_graph_work_refs_reverse
   WHERE w.ref_kind=CASE k.kind WHEN 'assertion' THEN 'link' ELSE k.kind END AND w.ref_id=k.id
   AND NOT(w.kind='markdown' AND w.work_key GLOB 'forget-record:*'))`,
		`DELETE FROM memory_graph_sync_signer WHERE (space,id) IN (
   SELECT w.space,w.id FROM graph_forget_keys k CROSS JOIN memory_graph_signer_refs w INDEXED BY memory_graph_signer_refs_reverse
   WHERE w.ref_kind=CASE k.kind WHEN 'assertion' THEN 'link' ELSE k.kind END AND w.ref_id=k.id)`,
		`DELETE FROM memory_graph_link_revisions WHERE link_id IN (SELECT l.link_id FROM memory_graph_links l WHERE l.src_lineage_id IN (SELECT id FROM memory_graph_denials WHERE kind='lineage') OR l.dst_lineage_id IN (SELECT id FROM memory_graph_denials WHERE kind='lineage') UNION SELECT v.link_id FROM memory_graph_link_revisions v JOIN memory_graph_evidence e ON e.object_kind='link' AND e.revision_id=v.revision_id JOIN forgotten_records f ON f.id=e.record_id)`,
		`DELETE FROM memory_graph_links WHERE head_revision_id NOT IN (SELECT revision_id FROM memory_graph_link_revisions)`,
		`DELETE FROM memory_graph_decisions WHERE id IN (SELECT id FROM graph_forget_keys WHERE kind='entity_decision')`,
		`DELETE FROM memory_graph_assignments WHERE revision_id IN (SELECT id FROM graph_forget_keys WHERE kind='assignment')`,
		`DELETE FROM memory_graph_aliases WHERE mention_id IN (SELECT id FROM graph_forget_keys WHERE kind='mention') OR entity_id IN (SELECT id FROM graph_forget_keys WHERE kind='entity') OR mention_id IN (SELECT id FROM memory_graph_mentions WHERE record_id IN (SELECT id FROM forgotten_records) OR head_assignment_id IN (SELECT id FROM graph_forget_keys WHERE kind='assignment'))`,
		`UPDATE memory_graph_mentions SET head_assignment_id=NULL WHERE head_assignment_id IN (SELECT id FROM graph_forget_keys WHERE kind='assignment')`,
		`DELETE FROM memory_graph_mentions WHERE record_id IN (SELECT id FROM forgotten_records) OR id IN (SELECT id FROM graph_forget_keys WHERE kind='mention')`,
		`DELETE FROM memory_graph_entities WHERE id IN (SELECT id FROM graph_forget_keys WHERE kind='entity')`,
		`DELETE FROM memory_graph_evidence WHERE record_id IN (SELECT id FROM forgotten_records)
		OR (object_kind='link' AND revision_id NOT IN (SELECT revision_id FROM memory_graph_link_revisions))
		OR (object_kind='mention' AND revision_id NOT IN (SELECT id FROM memory_graph_mentions))
		OR (object_kind='assignment' AND revision_id NOT IN (SELECT revision_id FROM memory_graph_assignments))
		OR (object_kind='entity_decision' AND revision_id NOT IN (SELECT id FROM memory_graph_decisions))
		OR (object_kind='entity' AND revision_id NOT IN (SELECT id FROM memory_graph_entities))`,
		`DROP TABLE graph_forget_keys`,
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
  CREATE TABLE IF NOT EXISTS memory_graph_erasure_edges (
	kind TEXT NOT NULL CHECK(kind IN ('session','record','work')),
    src TEXT NOT NULL, dst TEXT NOT NULL, PRIMARY KEY(kind,src,dst)
  ) WITHOUT ROWID;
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
		seedIDs := append([]string(nil), e.IDs...)
		for _, path := range e.Files {
			seedIDs = append(seedIDs, StableMemoryRecordID("session-summary", path))
		}
		session := e.SessionID
		if session == "" && len(e.Aliases) != 0 {
			session = e.Aliases[0]
		}
		aliases, err := json.Marshal(e.Aliases)
		if err != nil {
			return err
		}
		seeds, err := json.Marshal(seedIDs)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO memory_graph_erasure_edges WITH RECURSIVE sessions(id) AS (SELECT value FROM json_each(?2) WHERE value<>'' UNION SELECT ?3 WHERE ?3<>''), descendants(id) AS (
			 SELECT value FROM json_each(?1) WHERE value<>'' UNION
			 SELECT id FROM chunks WHERE session_id IN (SELECT id FROM sessions) UNION
			 SELECT id FROM memory_records WHERE source_session_id IN (SELECT id FROM sessions) UNION
			 SELECT record_id FROM memory_sources WHERE session_id IN (SELECT id FROM sessions) UNION
			 SELECT dst FROM memory_graph_erasure_edges WHERE kind='session' AND src IN (SELECT id FROM sessions) UNION
			 SELECT edge.dst FROM descendants d JOIN memory_graph_erasure_edges edge ON edge.kind='record' AND edge.src=d.id UNION
			 SELECT src.record_id FROM descendants d
			 JOIN memory_graph_evidence target ON target.record_id=d.id AND target.object_kind='link' AND target.role IN ('target','support')
			 JOIN memory_graph_link_revisions rev ON rev.revision_id=target.revision_id
			 JOIN memory_graph_links link ON link.link_id=rev.link_id AND link.kind='derived_from'
			 JOIN memory_graph_evidence src ON src.object_kind='link' AND src.revision_id=rev.revision_id AND src.role='source'
			 UNION SELECT sibling.id FROM descendants d JOIN memory_records r ON r.id=d.id AND r.lineage_id<>'' JOIN memory_records sibling ON sibling.lineage_id=r.lineage_id
			 UNION SELECT c.id FROM descendants d JOIN recall_tracking t ON t.memory_id=d.id JOIN chunks c ON c.id=t.promoted_to AND c.source='promotion'
		) SELECT 'session',?3,id FROM descendants`, string(seeds), string(aliases), session); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO forgotten_records SELECT dst FROM memory_graph_erasure_edges WHERE kind='session' AND src=?`, session); err != nil {
			return err
		}
		exec := sqliteGraphExecutor{ctx: ctx, tx: tx, backend: b, actor: GraphActor{Now: time.Now().UTC()}}
		{
			ids, err := syncReadRows(ctx, tx, session, `SELECT dst FROM memory_graph_erasure_edges WHERE kind='session' AND src=?`, func(row graphRow) (id string, err error) { err = row.Scan(&id); return })
			if err != nil {
				return err
			}
			exec.syncForget.records = make(map[string]bool, len(ids))
			for _, id := range ids {
				exec.syncForget.records[id] = true
			}
		}
		if b.graphCommits.enabled() {
			rows, err := tx.QueryContext(ctx, memoryRecordSelectSQL("0.0")+` FROM memory_records r
               WHERE r.id IN (SELECT id FROM forgotten_records) AND (r.superseded_by<>'' OR EXISTS(SELECT 1 FROM memory_lineages l WHERE l.id=r.lineage_id AND l.head_record_id=r.id AND l.retired_at IS NULL)) AND NOT `+memoryRecordForgottenHistorySQL)
			if err != nil {
				return err
			}
			records, _ := b.scanMemoryRecordRows(rows)
			rows.Close()
			for _, r := range records {
				exec.changed("record", r.ID, recordGraphVisibility(r), nil)
			}
		}
		if err := purgeSQLiteForgottenRows(ctx, tx, exec.actor.Now); err != nil {
			return err
		}
		if err := exec.commit(); err != nil {
			return err
		}
		b.clearCacheLocked()
		return nil
	})
}

func purgeSQLiteForgottenRows(ctx context.Context, tx *sql.Tx, now time.Time) error {
	if err := purgeDeniedGraphDependencies(ctx, tx, now); err != nil {
		return err
	}
	for _, stmt := range []string{
		`DELETE FROM embedding_cache WHERE hash IN (
      SELECT hash FROM chunks WHERE id IN (SELECT id FROM forgotten_records)
      UNION SELECT hash FROM memory_records WHERE id IN (SELECT id FROM forgotten_records))`,
		`DELETE FROM chunks WHERE id IN (SELECT id FROM forgotten_records)`,
		`DELETE FROM memory_records WHERE id IN (SELECT id FROM forgotten_records)`,
		`DELETE FROM memory_graph_work WHERE (kind,work_key) IN (SELECT w.kind,w.work_key FROM forgotten_records f CROSS JOIN memory_graph_work_refs w INDEXED BY memory_graph_work_refs_reverse WHERE w.ref_kind='record' AND w.ref_id=f.id AND w.kind='projection' AND w.work_key GLOB 'mg23:retire:*')`, // Trigger from physical removal; the forget intent owns this cleanup.
		`DELETE FROM memory_lineages AS l WHERE l.id IN (SELECT id FROM memory_graph_denials WHERE kind='lineage') AND NOT EXISTS (SELECT 1 FROM memory_records r WHERE r.lineage_id=l.id)`,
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
	return nil
}
