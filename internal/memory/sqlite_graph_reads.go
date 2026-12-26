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
 JOIN memory_records r ON r.id=m.record_id WHERE a.entity_id=?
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

func (b *SQLiteBackend) graphDueWork(ctx context.Context, kind GraphWorkKind, now time.Time, limit int) ([]GraphWork, error) {
	if limit <= 0 {
		return nil, invalidGraph("work read requires a positive limit")
	}
	rows, err := b.db.QueryContext(ctx, `SELECT work_key,payload_json,due_at,attempts,coalesce(last_error,'')
 FROM memory_graph_work WHERE kind=? AND due_at<=? ORDER BY due_at,work_key LIMIT ?`, kind, now.UnixMilli(), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []GraphWork
	for rows.Next() {
		w := GraphWork{Kind: kind}
		var payload string
		var ms int64
		if err := rows.Scan(&w.Key, &payload, &ms, &w.Attempts, &w.LastError); err != nil {
			return nil, err
		}
		w.Payload = json.RawMessage(payload)
		w.DueAt = time.UnixMilli(ms).UTC()
		out = append(out, w)
	}
	return out, rows.Err()
}
