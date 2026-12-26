package memory

import (
	"context"
	"encoding/json"
	"time"
)

// These are trusted storage reads, not substitutes for authorized graph reads.
// Alias ordering is derived from the evidence version, never the assignment time.
func (b *SQLiteBackend) graphAliases(ctx context.Context, entityID string) ([]EntityAlias, error) {
	rows, err := b.db.QueryContext(ctx, `SELECT a.entity_id,a.mention_id,a.normalized_label,a.display_label
 FROM memory_graph_aliases a JOIN memory_graph_mentions m ON m.id=a.mention_id
	JOIN memory_records r ON r.id=m.record_id JOIN memory_lineages l ON l.id=r.lineage_id
	WHERE a.entity_id=? AND r.deleted_at IS NULL AND l.retired_at IS NULL
	AND NOT EXISTS (SELECT 1 FROM memory_graph_evidence e JOIN memory_records dep ON dep.id=e.record_id
	JOIN memory_lineages dl ON dl.id=dep.lineage_id WHERE e.object_kind='assignment' AND e.revision_id=m.head_assignment_id
	AND (dep.deleted_at IS NOT NULL OR dl.retired_at IS NOT NULL))
 ORDER BY r.created_at,a.mention_id,a.normalized_label`, graphID(entityID))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []EntityAlias
	for rows.Next() {
		var a EntityAlias
		if err := rows.Scan(&a.EntityID, &a.MentionID, &a.NormalizedLabel, &a.DisplayLabel); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// Keep the complete assertion out of history if any revision depends on
// forgotten evidence. The raw executor reads remain available for maintenance.
func (b *SQLiteBackend) graphVisibleLinkRevision(ctx context.Context, id string) (MemoryLinkRevision, error) {
	v, err := scanGraphLinkRevision(b.db.QueryRowContext(ctx, selectGraphLinkRevision+` AND link_id IN (
	SELECT l.link_id FROM memory_graph_links l JOIN memory_lineages src ON src.id=l.src_lineage_id
	JOIN memory_lineages dst ON dst.id=l.dst_lineage_id
	WHERE src.retired_at IS NULL AND dst.retired_at IS NULL
	AND NOT EXISTS (SELECT 1 FROM memory_graph_denials d WHERE d.kind='assertion' AND d.id=l.link_id)
	AND NOT EXISTS (SELECT 1 FROM memory_graph_link_revisions rev
	JOIN memory_graph_evidence e ON e.object_kind='link' AND e.revision_id=rev.revision_id
	LEFT JOIN memory_records r ON r.id=e.record_id LEFT JOIN memory_lineages dep ON dep.id=r.lineage_id
	WHERE rev.link_id=l.link_id AND (r.id IS NULL OR r.deleted_at IS NOT NULL OR dep.retired_at IS NOT NULL)))`, id))
	return v, graphMissing(err)
}

func (b *SQLiteBackend) graphDueWork(ctx context.Context, kind GraphWorkKind, now time.Time, limit int) ([]GraphWork, error) {
	if limit <= 0 {
		return nil, invalidGraph("work read requires a positive limit")
	}
	rows, err := b.db.QueryContext(ctx, `SELECT work_key,payload_json,due_at,attempts,coalesce(last_error,''),refs_json
 FROM memory_graph_work WHERE kind=? AND due_at<=? ORDER BY due_at,work_key LIMIT ?`, kind, now.UnixMilli(), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []GraphWork
	for rows.Next() {
		w := GraphWork{Kind: kind}
		var payload string
		var refs []byte
		var ms int64
		if err := rows.Scan(&w.Key, &payload, &ms, &w.Attempts, &w.LastError, &refs); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(refs, &w.Refs); err != nil {
			return nil, err
		}
		w.Payload = json.RawMessage(payload)
		w.DueAt = time.UnixMilli(ms).UTC()
		out = append(out, w)
	}
	return out, rows.Err()
}
