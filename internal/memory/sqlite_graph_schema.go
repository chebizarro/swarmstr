package memory

import "context"

// ensureGraphSchema applies additive DDL and repairs legacy projection metadata.
// MG1.4 owns the graph backfill and the v2 stamp.
func (b *SQLiteBackend) ensureGraphSchema(ctx context.Context) error {
	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, col := range []string{"lineage_id", "partition_key"} {
		var exists bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM pragma_table_info('memory_records') WHERE name=?)", col).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			if _, err := tx.ExecContext(ctx, "ALTER TABLE memory_records ADD COLUMN "+col+" TEXT NOT NULL DEFAULT ''"); err != nil {
				return err
			}
		}
	}
	var hadSyncRefs bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name='memory_graph_sync_operation_refs')`).Scan(&hadSyncRefs); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, graphSchema); err != nil {
		return err
	}
	if !hadSyncRefs {
		if err := backfillSQLiteSyncRefs(ctx, tx); err != nil {
			return err
		}
	}
	if err := migrateSQLiteWorkRefs(ctx, tx); err != nil {
		return err
	}
	if err := configureCurationTriggers(ctx, tx, b.graphCurationDisabled()); err != nil {
		return err
	}
	var hasWorkspace bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pragma_table_info('memory_graph_sync_objects') WHERE name='workspace_id')`).Scan(&hasWorkspace); err != nil {
		return err
	}
	if !hasWorkspace {
		if _, err := tx.ExecContext(ctx, `ALTER TABLE memory_graph_sync_objects ADD COLUMN workspace_id TEXT`); err != nil {
			return err
		}
	}
	// Older promotions projected the pre-aggregation document. Repair the
	// derived chunk in place; never clear taint already present on either copy.
	if _, err := tx.ExecContext(ctx, `UPDATE chunks AS c SET
    external_tool_taint = c.external_tool_taint OR r.external_tool_taint,
    network_taint = c.network_taint OR r.network_taint,
    origin_class = 'untrusted'
  FROM memory_records AS r
  WHERE c.type = 'consolidated' AND c.source = 'promotion'
    AND r.id = c.id AND r.source_kind = 'promotion'
    AND (r.external_tool_taint OR r.network_taint)
    AND ((r.external_tool_taint AND NOT c.external_tool_taint)
      OR (r.network_taint AND NOT c.network_taint) OR c.origin_class <> 'untrusted')`); err != nil {
		return err
	}
	return tx.Commit()
}

const graphEntityKinds = "('person','organization','project','tool','place','concept','other')"
const graphProvenanceColumn = "provenance_json TEXT NOT NULL CHECK(json_valid(provenance_json) AND json_type(provenance_json)='object' AND coalesce(json_extract(provenance_json,'$.source_class') IN ('operator','agent','lineage','reflection','promotion','curation','model','legacy'),0))"
const memoryRecallChunksView = `
CREATE VIEW IF NOT EXISTS memory_recall_chunks AS
	SELECT c.* FROM chunks c WHERE NOT EXISTS (
	SELECT 1 FROM memory_records r WHERE r.id=c.id AND (` + memoryRecordQuarantineSQL + ` OR ` + memoryRecordRetiredHeadSQL + `)
	);
`
const graphSchema = `
CREATE INDEX IF NOT EXISTS memory_records_graph_lineage ON memory_records(lineage_id,id);
CREATE INDEX IF NOT EXISTS memory_records_graph_partition ON memory_records(partition_key,id);
` + memoryRecallChunksView + `
CREATE TABLE IF NOT EXISTS memory_legacy_assertion_quarantine (
	id TEXT PRIMARY KEY NOT NULL, kind TEXT NOT NULL, src_record_id TEXT NOT NULL, dst_record_id TEXT NOT NULL,
	origin TEXT NOT NULL, evidence_json TEXT NOT NULL CHECK(json_valid(evidence_json)), reason TEXT NOT NULL
) STRICT;
CREATE INDEX IF NOT EXISTS memory_legacy_assertion_src ON memory_legacy_assertion_quarantine(src_record_id);
CREATE INDEX IF NOT EXISTS memory_legacy_assertion_dst ON memory_legacy_assertion_quarantine(dst_record_id);
CREATE TABLE IF NOT EXISTS memory_graph_migration (
	version INTEGER PRIMARY KEY, report_json TEXT NOT NULL CHECK(json_valid(report_json))
) STRICT;
CREATE TABLE IF NOT EXISTS memory_lineages (
 id TEXT PRIMARY KEY NOT NULL, partition_key TEXT NOT NULL CHECK(partition_key<>''), head_record_id TEXT,
 pinned INTEGER NOT NULL DEFAULT 0 CHECK(pinned IN (0,1)), pinned_at INTEGER, pinned_by TEXT,
 created_at INTEGER NOT NULL, retired_at INTEGER
) STRICT;
CREATE INDEX IF NOT EXISTS memory_lineages_partition ON memory_lineages(partition_key,id);
CREATE TABLE IF NOT EXISTS memory_graph_links (
 link_id TEXT PRIMARY KEY NOT NULL, partition_key TEXT NOT NULL CHECK(partition_key<>''),
 kind TEXT NOT NULL CHECK(kind IN ('supersedes','derived_from','related_to','supports','refines','part_of','caused_by','contradicts')),
 src_lineage_id TEXT NOT NULL, dst_lineage_id TEXT NOT NULL, producer TEXT NOT NULL, assertion_key TEXT NOT NULL,
 head_revision_id TEXT NOT NULL,
 CHECK(src_lineage_id<>dst_lineage_id OR kind='supersedes'), CHECK(kind<>'contradicts' OR src_lineage_id<dst_lineage_id),
 UNIQUE(partition_key,kind,src_lineage_id,dst_lineage_id,producer,assertion_key)
) STRICT;
CREATE INDEX IF NOT EXISTS memory_graph_links_src ON memory_graph_links(src_lineage_id,kind,link_id);
CREATE INDEX IF NOT EXISTS memory_graph_links_dst ON memory_graph_links(dst_lineage_id,kind,link_id);
CREATE TABLE IF NOT EXISTS memory_graph_link_revisions (
 revision_id TEXT PRIMARY KEY NOT NULL, link_id TEXT NOT NULL, previous_revision_id TEXT,
 state TEXT NOT NULL CHECK(state IN ('proposed','active','rejected','removed')),
 confidence REAL NOT NULL CHECK(confidence BETWEEN 0 AND 1), created_at INTEGER NOT NULL,
 valid_from INTEGER, valid_until INTEGER, ` + graphProvenanceColumn + `,
 taint INTEGER NOT NULL CHECK(taint BETWEEN 0 AND 3),
 CHECK(valid_from IS NULL OR valid_until IS NULL OR valid_from<valid_until)
) STRICT;
CREATE INDEX IF NOT EXISTS memory_graph_link_revision_history ON memory_graph_link_revisions(link_id,created_at,revision_id);
-- Additive v2 index: SQLite backfills existing revision provenance on creation.
CREATE INDEX IF NOT EXISTS memory_graph_link_revision_suppression ON memory_graph_link_revisions(
	json_extract(provenance_json,'$.source_class'),json_extract(provenance_json,'$.assertion_key'),link_id,revision_id
) WHERE state<>'removed';
CREATE TABLE IF NOT EXISTS memory_graph_evidence (
 object_kind TEXT NOT NULL, revision_id TEXT NOT NULL, record_id TEXT NOT NULL,
 role TEXT NOT NULL CHECK(role IN ('source','target','support')), PRIMARY KEY(object_kind,revision_id,record_id,role)
) STRICT;
CREATE INDEX IF NOT EXISTS memory_graph_evidence_record ON memory_graph_evidence(record_id,object_kind,revision_id);
CREATE TABLE IF NOT EXISTS memory_graph_entities (
 id TEXT PRIMARY KEY NOT NULL, partition_key TEXT NOT NULL CHECK(partition_key<>''),
 kind TEXT NOT NULL CHECK(kind IN ` + graphEntityKinds + `), created_at INTEGER NOT NULL, ` + graphProvenanceColumn + `
) STRICT;
CREATE INDEX IF NOT EXISTS memory_graph_entities_partition ON memory_graph_entities(partition_key,kind,id);
CREATE TABLE IF NOT EXISTS memory_graph_mentions (
 id TEXT PRIMARY KEY NOT NULL, record_id TEXT NOT NULL, kind TEXT NOT NULL CHECK(kind IN ` + graphEntityKinds + `),
 label TEXT NOT NULL, normalized_label TEXT NOT NULL, byte_start INTEGER NOT NULL CHECK(byte_start>=0),
 byte_end INTEGER NOT NULL CHECK(byte_end>byte_start), confidence REAL NOT NULL CHECK(confidence BETWEEN 0 AND 1),
 ` + graphProvenanceColumn + `, head_assignment_id TEXT, UNIQUE(record_id,byte_start,byte_end,kind)
) STRICT;
CREATE TABLE IF NOT EXISTS memory_graph_assignments (
 revision_id TEXT PRIMARY KEY NOT NULL, mention_id TEXT NOT NULL, previous_revision_id TEXT,
 entity_id TEXT, decision_id TEXT, created_at INTEGER NOT NULL, ` + graphProvenanceColumn + `
) STRICT;
CREATE INDEX IF NOT EXISTS memory_graph_assignments_mention ON memory_graph_assignments(mention_id,revision_id);
CREATE INDEX IF NOT EXISTS memory_graph_assignments_entity ON memory_graph_assignments(entity_id,mention_id,revision_id);
CREATE INDEX IF NOT EXISTS memory_graph_assignments_decision ON memory_graph_assignments(decision_id,revision_id);
CREATE TABLE IF NOT EXISTS memory_graph_aliases (
 entity_id TEXT NOT NULL, mention_id TEXT NOT NULL, normalized_label TEXT NOT NULL, display_label TEXT NOT NULL,
 PRIMARY KEY(entity_id,mention_id,normalized_label)
) STRICT;
CREATE INDEX IF NOT EXISTS memory_graph_aliases_label ON memory_graph_aliases(normalized_label,entity_id,mention_id);
CREATE INDEX IF NOT EXISTS memory_graph_aliases_mention ON memory_graph_aliases(mention_id,entity_id);
CREATE TABLE IF NOT EXISTS memory_graph_decisions (
 id TEXT PRIMARY KEY NOT NULL, partition_key TEXT NOT NULL CHECK(partition_key<>''),
 operation TEXT NOT NULL CHECK(operation IN ('merge','split','undo')), inverse_of TEXT, created_at INTEGER NOT NULL,
 ` + graphProvenanceColumn + `,
 changes_json TEXT NOT NULL DEFAULT '[]' CHECK(json_valid(changes_json) AND json_type(changes_json)='array'),
 CHECK((operation='undo')=(inverse_of IS NOT NULL))
) STRICT;
CREATE TABLE IF NOT EXISTS memory_graph_work (
 kind TEXT NOT NULL CHECK(kind IN ('projection','markdown','enrichment','curation','signer')), work_key TEXT NOT NULL,
 payload_json TEXT NOT NULL CHECK(json_valid(payload_json)), attempts INTEGER NOT NULL DEFAULT 0 CHECK(attempts>=0),
 due_at INTEGER NOT NULL, last_error TEXT, PRIMARY KEY(kind,work_key)
) STRICT;
CREATE INDEX IF NOT EXISTS memory_graph_work_due ON memory_graph_work(kind,due_at,work_key);
CREATE TABLE IF NOT EXISTS memory_graph_denials (
 kind TEXT NOT NULL CHECK(kind IN ('record','lineage','assertion','replica_object')), id TEXT NOT NULL, created_at INTEGER NOT NULL,
 PRIMARY KEY(kind,id)
) STRICT;
CREATE TABLE IF NOT EXISTS memory_graph_scoped_denials (
	partition_key TEXT NOT NULL, kind TEXT NOT NULL CHECK(kind IN ('record','lineage','assertion','session','replica_object')),
	id TEXT NOT NULL, created_at INTEGER NOT NULL, PRIMARY KEY(partition_key,kind,id)
) STRICT;
CREATE TABLE IF NOT EXISTS memory_graph_sync_objects (
 space TEXT NOT NULL, kind TEXT NOT NULL, object_id TEXT NOT NULL, local_id TEXT, address TEXT, workspace_id TEXT,
 revoked INTEGER NOT NULL DEFAULT 0 CHECK(revoked IN (0,1)), PRIMARY KEY(space,kind,object_id)
) STRICT;
DROP INDEX IF EXISTS memory_graph_sync_objects_local;
CREATE UNIQUE INDEX IF NOT EXISTS memory_graph_sync_objects_active_local ON memory_graph_sync_objects(space,kind,local_id) WHERE local_id IS NOT NULL AND revoked=0;
CREATE TABLE IF NOT EXISTS memory_graph_sync_signer (
 space TEXT NOT NULL, id TEXT NOT NULL, queued_at INTEGER NOT NULL, work_json TEXT NOT NULL CHECK(json_valid(work_json)),
 PRIMARY KEY(space,id)
) STRICT;
CREATE TABLE IF NOT EXISTS memory_graph_sync_publications (
 space TEXT NOT NULL, operation_id TEXT NOT NULL, digest TEXT NOT NULL,
 event_json TEXT NOT NULL CHECK(json_valid(event_json) AND json_type(event_json)='object'),
 PRIMARY KEY(space,operation_id)
) STRICT;
CREATE TABLE IF NOT EXISTS memory_graph_sync_operations (
 space TEXT NOT NULL, operation_id TEXT NOT NULL, event_id TEXT NOT NULL, object_kind TEXT NOT NULL, object_id TEXT NOT NULL,
 predecessors_json TEXT NOT NULL DEFAULT '[]' CHECK(json_valid(predecessors_json) AND json_type(predecessors_json)='array'),
 envelope_json TEXT NOT NULL CHECK(json_valid(envelope_json) AND json_type(envelope_json)='object'),
 state TEXT NOT NULL CHECK(state IN ('pending','applied','revoked','conflict')), created_at INTEGER NOT NULL,
 PRIMARY KEY(space,operation_id)
) STRICT;
CREATE INDEX IF NOT EXISTS memory_graph_sync_operations_event ON memory_graph_sync_operations(space,event_id);
CREATE INDEX IF NOT EXISTS memory_graph_sync_operations_object ON memory_graph_sync_operations(space,object_kind,object_id,created_at,event_id);
CREATE TABLE IF NOT EXISTS memory_graph_sync_operation_refs (
 space TEXT NOT NULL, object_id TEXT NOT NULL, operation_id TEXT NOT NULL, PRIMARY KEY(space,object_id,operation_id)
) STRICT;
CREATE INDEX IF NOT EXISTS memory_graph_sync_refs_operation ON memory_graph_sync_operation_refs(space,operation_id);
CREATE TRIGGER IF NOT EXISTS memory_graph_sync_operation_deleted AFTER DELETE ON memory_graph_sync_operations BEGIN
 DELETE FROM memory_graph_sync_operation_refs WHERE space=OLD.space AND operation_id=OLD.operation_id;
END;
CREATE INDEX IF NOT EXISTS memory_graph_sync_objects_wire ON memory_graph_sync_objects(space,object_id);
CREATE TABLE IF NOT EXISTS memory_graph_sync_pending (
 space TEXT NOT NULL, missing_object_id TEXT NOT NULL, operation_id TEXT NOT NULL, PRIMARY KEY(space,missing_object_id,operation_id)
) STRICT;
-- The staging trigger also tests missing_object_id. Without a covering
-- operation index SQLite can choose the primary key and scan the whole space
-- once per inserted dependency.
CREATE INDEX IF NOT EXISTS memory_graph_sync_pending_by_operation ON memory_graph_sync_pending(space,operation_id,missing_object_id);
DROP INDEX IF EXISTS memory_graph_sync_pending_operation;
CREATE INDEX IF NOT EXISTS memory_graph_sync_head_lineage ON memory_graph_sync_operations(space,json_extract(envelope_json,'$.head_lineage')) WHERE json_extract(envelope_json,'$.head_lineage') IS NOT NULL;
CREATE INDEX IF NOT EXISTS memory_graph_sync_head_version ON memory_graph_sync_operations(space,json_extract(envelope_json,'$.head_version')) WHERE object_kind='head';
CREATE INDEX IF NOT EXISTS memory_graph_sync_mention ON memory_graph_sync_operations(space,json_extract(envelope_json,'$.mention_local_id')) WHERE object_kind='mention';
CREATE INDEX IF NOT EXISTS memory_graph_sync_object_reverse ON memory_graph_sync_objects(space,kind,local_id);
CREATE INDEX IF NOT EXISTS memory_graph_sync_object_local ON memory_graph_sync_objects(local_id);
CREATE INDEX IF NOT EXISTS memory_graph_sync_core_head ON memory_graph_sync_operations(space,state) WHERE object_kind='head' AND json_extract(envelope_json,'$.head_lineage') IS NULL;
CREATE TABLE IF NOT EXISTS memory_graph_sync_staging (
	space TEXT PRIMARY KEY NOT NULL, pending_count INTEGER NOT NULL CHECK(pending_count>=0)
) STRICT;
INSERT INTO memory_graph_sync_staging
	SELECT space, COUNT(DISTINCT operation_id) FROM memory_graph_sync_pending
	WHERE space NOT IN (SELECT space FROM memory_graph_sync_staging) GROUP BY space;
CREATE TRIGGER IF NOT EXISTS memory_graph_sync_pending_added AFTER INSERT ON memory_graph_sync_pending
	WHEN NOT EXISTS(SELECT 1 FROM memory_graph_sync_pending WHERE space=NEW.space AND operation_id=NEW.operation_id AND missing_object_id<>NEW.missing_object_id)
	BEGIN
	INSERT INTO memory_graph_sync_staging VALUES(NEW.space,1)
	ON CONFLICT(space) DO UPDATE SET pending_count=pending_count+1;
	END;
CREATE TRIGGER IF NOT EXISTS memory_graph_sync_pending_removed AFTER DELETE ON memory_graph_sync_pending
	WHEN NOT EXISTS(SELECT 1 FROM memory_graph_sync_pending WHERE space=OLD.space AND operation_id=OLD.operation_id)
	BEGIN
	UPDATE memory_graph_sync_staging SET pending_count=pending_count-1 WHERE space=OLD.space;
	END;
CREATE TABLE IF NOT EXISTS memory_graph_sync_events (
 space TEXT NOT NULL, event_id TEXT NOT NULL, event_kind INTEGER NOT NULL, created_at INTEGER NOT NULL,
 disposition TEXT NOT NULL CHECK(disposition IN ('sealed','unverified','applied','pending','replaced','invalid')),
 event_json TEXT CHECK(event_json IS NULL OR (json_valid(event_json) AND json_type(event_json)='object')),
 CHECK(disposition<>'invalid' OR event_json IS NULL), PRIMARY KEY(space,event_id)
) STRICT;
CREATE INDEX IF NOT EXISTS memory_graph_sync_events_kind ON memory_graph_sync_events(space,event_kind,created_at,event_id);
CREATE TABLE IF NOT EXISTS memory_graph_sync_outcomes (
 space TEXT NOT NULL, event_id TEXT NOT NULL, relay_url TEXT NOT NULL, accepted INTEGER NOT NULL CHECK(accepted IN (0,1)),
 reason TEXT, attempts INTEGER NOT NULL DEFAULT 0 CHECK(attempts>=0), due_at INTEGER, PRIMARY KEY(space,event_id,relay_url)
) STRICT;
CREATE TABLE IF NOT EXISTS memory_graph_sync_devices (
 device_id TEXT PRIMARY KEY NOT NULL, space TEXT NOT NULL, label TEXT NOT NULL, paired_at INTEGER NOT NULL
) STRICT;
`
