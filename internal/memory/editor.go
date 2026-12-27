package memory

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"
)

// MemoryEditorStore supplies the existing W9.5 operations without exposing
// either authority's projection or the deferred graph query contract.
type MemoryEditorStore interface {
	MemoryEditorPage(context.Context, GraphRecordFilter) ([]MemoryRecord, error)
	MemoryEditorHead(context.Context, string) (MemoryRecord, bool, error)
}

const memoryEditorBatch = 128

type memoryEditorBatchReader interface {
	memoryEditorHeadBatch(context.Context, []string) ([]MemoryRecord, error)
}

func MemoryEditorAuthority(store Store) MemoryEditorStore {
	if _, ready := MemoryAuthorityReadiness(store); !ready {
		return nil
	}
	editor, _ := graphAuthority(store).(MemoryEditorStore)
	return editor
}

// graphEditorGeneration fences editor writes, never read cursor refusal.
// SQLite observes commits from a dedicated connection, including writes by
// producers which bypass graph mutation helpers.
func graphEditorGeneration(ctx context.Context, g GraphStore) (uint64, error) {
	switch a := g.(type) {
	case *SQLiteBackend:
		return a.editorGeneration(ctx)
	case *JSONGraph:
		if s := a.current.Load(); s != nil {
			return s.Generation, ctx.Err()
		}
	}
	return 0, &GraphUnavailableError{Operation: "MemoryEditorGeneration"}
}

func (b *SQLiteBackend) editorGeneration(ctx context.Context) (uint64, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.editorGenerationLocked(ctx)
}

func (b *SQLiteBackend) editorGenerationLocked(ctx context.Context) (uint64, error) {
	if b.db == nil {
		return 0, os.ErrClosed
	}
	if b.editorObserver == nil {
		conn, err := b.db.Conn(ctx)
		if err != nil {
			return 0, err
		}
		b.editorObserver = conn
		// data_version values from different connections are not comparable.
		b.editorGenerationStamp++
	}
	var observed uint64
	if err := b.editorObserver.QueryRowContext(ctx, "PRAGMA data_version").Scan(&observed); err != nil {
		if errors.Is(err, sql.ErrConnDone) {
			b.editorObserver = nil
		}
		return 0, err
	}
	if observed != b.editorDataVersion {
		b.editorDataVersion = observed
		b.editorGenerationStamp++
	}
	return b.editorGenerationStamp, nil
}

// MemoryRecordDurableFlag is the editable metadata bit, independent of pinning
// and implicit retention rules for file-backed records.
func MemoryRecordDurableFlag(r MemoryRecord) bool { return hasDurableMetadata(r) }

// BindMemoryRecordAgent stamps the daemon-resolved namespace on a new record.
func BindMemoryRecordAgent(r *MemoryRecord, agentID string) {
	r.Keywords = append(extractKeywords(r.Text), memoryScopeAgentKeyword+agentID)
}

const headJoinSQL = ` ON r.id=l.head_record_id AND r.lineage_id=l.id AND r.partition_key=l.partition_key`

const projectionHeadWhereSQL = ` WHERE l.retired_at IS NULL AND r.deleted_at IS NULL AND COALESCE(r.superseded_by,'')=''
	AND NOT ` + memoryRecordQuarantineSQL + `
	AND NOT EXISTS (SELECT 1 FROM memory_graph_denials WHERE (kind='record' AND id=r.id) OR (kind='lineage' AND id=l.id))
	AND NOT EXISTS (SELECT 1 FROM forgotten_records WHERE id=r.id)
	AND NOT EXISTS (SELECT 1 FROM forgotten_sessions WHERE session_id=r.source_session_id)`

const editorHeadWhereSQL = projectionHeadWhereSQL + ` AND COALESCE(r.valid_from,0)<=?1 AND (COALESCE(r.valid_until,0)=0 OR r.valid_until>?1)`
const projectionHeadSQL = ` FROM memory_lineages l JOIN memory_records r` + headJoinSQL + projectionHeadWhereSQL

// Keep lineage keyset order outermost. Otherwise SQLite can start from the
// active-record index and sort every surviving record again for each batch.
const editorHeadSQL = ` FROM memory_lineages l CROSS JOIN memory_records r` + headJoinSQL + editorHeadWhereSQL

// MemoryEditorPage returns a bounded batch of current candidate heads. Close
// the read before consulting authorization services; they may access storage.
func (b *SQLiteBackend) MemoryEditorPage(ctx context.Context, filter GraphRecordFilter) ([]MemoryRecord, error) {
	return b.memoryEditorPage(ctx, b.graphEditorDB(ctx), graphEditorTime(ctx), filter)
}

type editorQuerier interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func (b *SQLiteBackend) memoryEditorPage(ctx context.Context, db editorQuerier, now time.Time, filter GraphRecordFilter) ([]MemoryRecord, error) {
	if filter.headKeys {
		return queryGraphHeadKeys(ctx, db, now, filter.AfterLineageID, filter.Limit)
	}
	selector := func(values []string) string {
		if len(values) == 0 {
			return "[]"
		}
		raw, _ := json.Marshal(values) // A slice of strings always marshals.
		return string(raw)
	}
	const selectors = ` AND (?3='[]' OR r.scope IN (SELECT value FROM json_each(?3)))
		AND (?4='[]' OR r.type IN (SELECT value FROM json_each(?4)))
		AND NOT EXISTS (SELECT 1 FROM json_each(?5) wanted WHERE NOT EXISTS
			(SELECT 1 FROM json_each(CASE WHEN json_valid(r.tags) THEN r.tags ELSE '[]' END) stored WHERE stored.value=wanted.value))`
	args := []any{filter.AfterLineageID, selector(filter.Scopes), selector(filter.Types), selector(filter.Tags), filter.Limit}
	if filter.recent {
		// Drive the page from the timestamp index, not a scan/sort of all
		// active records. Seek to the inclusive timestamp, then break ties
		// on the same lineage key as the result order.
		const recentHeads = ` FROM memory_records r INDEXED BY idx_memory_records_updated CROSS JOIN memory_lineages l` + headJoinSQL + editorHeadWhereSQL
		query := recentHeads + selectors
		if filter.AfterLineageID != "" {
			query += ` AND r.updated_at<=?7 AND (r.updated_at<?7 OR l.id>?2)`
			args = append(args, filter.afterUpdatedAt.Unix())
		}
		return b.queryMemoryEditorHeads(ctx, db, now, query+` ORDER BY r.updated_at DESC, l.id LIMIT ?6`, args...)
	}
	query := editorHeadSQL + selectors + ` AND l.id>?2`
	if filter.beforeLineageID != "" {
		query += ` AND l.id<?7`
		args = append(args, filter.beforeLineageID)
	}
	return b.queryMemoryEditorHeads(ctx, db, now, query+` ORDER BY l.id LIMIT ?6`, args...)
}

func (b *SQLiteBackend) graphSelectorEnd(ctx context.Context) (string, error) {
	var before string
	err := b.graphEditorDB(ctx).QueryRowContext(ctx, `SELECT id FROM memory_lineages ORDER BY id LIMIT 1 OFFSET ?`, editorSelectorKeys).Scan(&before)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return before, err
}

func queryGraphHeadKeys(ctx context.Context, db editorQuerier, now time.Time, after string, limit int) ([]MemoryRecord, error) {
	const fields = `SELECT r.id,l.id,r.partition_key,COALESCE(r.agent_id,''),r.scope,COALESCE(r.keywords,'[]'),COALESCE(r.source_session_id,'')`
	rows, err := db.QueryContext(ctx, fields+editorHeadSQL+` AND l.id>?2 ORDER BY l.id LIMIT ?3`, now.Unix(), after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []MemoryRecord
	for rows.Next() {
		var r MemoryRecord
		var keywords string
		if err := rows.Scan(&r.ID, &r.LineageID, &r.PartitionKey, &r.AgentID, &r.Scope, &keywords, &r.Source.SessionID); err != nil {
			return nil, err
		}
		if r.AgentID == "" && keywords != "[]" {
			// Exact attribution takes precedence over legacy keywords.
			_ = json.Unmarshal([]byte(keywords), &r.Keywords)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (b *SQLiteBackend) MemoryEditorHead(ctx context.Context, lineage string) (MemoryRecord, bool, error) {
	records, err := b.memoryEditorHeads(ctx, ` AND l.id=?2`, lineage)
	if len(records) == 0 || err != nil {
		return MemoryRecord{}, false, err
	}
	return records[0], true, nil
}

func (b *SQLiteBackend) memoryEditorHeadBatch(ctx context.Context, lineages []string) ([]MemoryRecord, error) {
	ids, _ := json.Marshal(lineages) // A slice of strings always marshals.
	// Keep the bounded ID set outermost so each key probes the existing
	// lineage and head indexes rather than scanning active records.
	const batchHeads = ` FROM json_each(?2) k CROSS JOIN memory_lineages l ON l.id=k.value
		CROSS JOIN memory_records r` + headJoinSQL + editorHeadWhereSQL
	return b.queryMemoryEditorHeads(ctx, b.graphEditorDB(ctx), graphEditorTime(ctx), batchHeads, string(ids))
}

func (b *SQLiteBackend) memoryEditorHeads(ctx context.Context, suffix string, selectors ...any) ([]MemoryRecord, error) {
	return b.queryMemoryEditorHeads(ctx, b.graphEditorDB(ctx), graphEditorTime(ctx), editorHeadSQL+suffix, selectors...)
}

func (b *SQLiteBackend) queryMemoryEditorHeads(ctx context.Context, db editorQuerier, now time.Time, query string, selectors ...any) ([]MemoryRecord, error) {
	rows, err := db.QueryContext(ctx, memoryRecordSelectSQL("")+query, append([]any{now.Unix()}, selectors...)...)
	if err != nil {
		return nil, fmt.Errorf("memory editor heads: %w", err)
	}
	defer rows.Close()
	records, _ := b.scanMemoryRecordRows(rows)
	return records, rows.Err()
}

// VisitRecentMemoryHeads visits admitted heads from one authority read view.
// The SQLite read transaction is deferred (not IMMEDIATE) and WAL readers
// do not hold the write lock across authorization. JSON pins an immutable view.
func VisitRecentMemoryHeads(ctx context.Context, store Store, filter GraphRecordFilter, access MemoryAccess, visit func(MemoryRecord) bool) error {
	access = access.ForHistory(false)
	now := time.Now()
	var page func(GraphRecordFilter) ([]MemoryRecord, error)
	unavailable := &GraphUnavailableError{Operation: "VisitRecentMemoryHeads"}
	switch a := graphAuthority(store).(type) {
	case *SQLiteBackend:
		if a == nil {
			return unavailable
		}
		a.mu.Lock()
		db, ready := a.db, a.authorityLock != nil
		a.mu.Unlock()
		if db == nil || !ready {
			return unavailable
		}
		tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			return err
		}
		defer tx.Rollback()
		page = func(f GraphRecordFilter) ([]MemoryRecord, error) { return a.memoryEditorPage(ctx, tx, now, f) }
	case *JSONGraph:
		if a == nil {
			return unavailable
		}
		s := a.current.Load()
		if s == nil {
			return os.ErrClosed
		}
		page = func(f GraphRecordFilter) ([]MemoryRecord, error) { return s.memoryEditorPage(ctx, now, f) }
	default:
		return unavailable
	}
	filter.Limit, filter.recent = memoryEditorBatch, true
	for {
		rows, err := page(filter)
		if err != nil {
			return err
		}
		for _, r := range rows {
			if err := ctx.Err(); err != nil {
				return err
			}
			filter.AfterLineageID, filter.afterUpdatedAt = r.LineageID, r.UpdatedAt
			if !MemoryEditorBlocked(store, r) && access.allowsAt(ctx, r, now) && !visit(r) {
				return ctx.Err()
			}
		}
		if len(rows) < memoryEditorBatch {
			return ctx.Err()
		}
	}
}

// MemoryEditorBlocked includes HybridIndex's in-flight forget fence, which
// can take effect before the SQLite projection has consumed the tombstone.
func MemoryEditorBlocked(store Store, r MemoryRecord) bool {
	h, ok := store.(*HybridIndex)
	return ok && h.Index != nil && h.Index.blocked(r.Source.SessionID, r.ID)
}
