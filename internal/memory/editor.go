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

func MemoryEditorAuthority(store Store) MemoryEditorStore {
	if _, ready := MemoryAuthorityReadiness(store); !ready {
		return nil
	}
	editor, _ := graphAuthority(store).(MemoryEditorStore)
	return editor
}

// MemoryEditorGeneration is an internal fence, never a wire cursor field.
// SQLite observes commits from a connection that never writes, so it catches
// every commit, including older producers which bypass graph mutation helpers.
func MemoryEditorGeneration(ctx context.Context, store Store) (uint64, error) {
	switch a := graphAuthority(store).(type) {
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

const projectionHeadSQL = ` FROM memory_lineages l JOIN memory_records r
	ON r.id=l.head_record_id AND r.lineage_id=l.id AND r.partition_key=l.partition_key
	WHERE l.retired_at IS NULL AND r.deleted_at IS NULL AND COALESCE(r.superseded_by,'')=''
	AND NOT ` + memoryRecordQuarantineSQL + `
	AND NOT EXISTS (SELECT 1 FROM memory_graph_denials WHERE (kind='record' AND id=r.id) OR (kind='lineage' AND id=l.id))
	AND NOT EXISTS (SELECT 1 FROM forgotten_records WHERE id=r.id)
	AND NOT EXISTS (SELECT 1 FROM forgotten_sessions WHERE session_id=r.source_session_id)`

const editorHeadSQL = projectionHeadSQL + ` AND COALESCE(r.valid_from,0)<=?1 AND (COALESCE(r.valid_until,0)=0 OR r.valid_until>?1)`

// MemoryEditorPage returns a bounded batch of current candidate heads. Close
// the read before consulting authorization services; they may access storage.
func (b *SQLiteBackend) MemoryEditorPage(ctx context.Context, filter GraphRecordFilter) ([]MemoryRecord, error) {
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
			(SELECT 1 FROM json_each(r.tags) stored WHERE stored.value=wanted.value))`
	args := []any{filter.AfterLineageID, selector(filter.Scopes), selector(filter.Types), selector(filter.Tags), filter.Limit}
	if filter.recent {
		return b.memoryEditorHeads(ctx, selectors+` AND (?2='' OR r.updated_at<?7 OR (r.updated_at=?7 AND l.id>?2))
			ORDER BY r.updated_at DESC, l.id LIMIT ?6`, append(args, filter.afterUpdatedAt.Unix())...)
	}
	return b.memoryEditorHeads(ctx, selectors+` AND l.id>?2 ORDER BY l.id LIMIT ?6`, args...)
}

func (b *SQLiteBackend) MemoryEditorHead(ctx context.Context, lineage string) (MemoryRecord, bool, error) {
	records, err := b.memoryEditorHeads(ctx, ` AND l.id=?2`, lineage)
	if len(records) == 0 || err != nil {
		return MemoryRecord{}, false, err
	}
	return records[0], true, nil
}

func (b *SQLiteBackend) memoryEditorHeads(ctx context.Context, suffix string, selectors ...any) ([]MemoryRecord, error) {
	rows, err := b.db.QueryContext(ctx, memoryRecordSelectSQL("")+editorHeadSQL+suffix, append([]any{time.Now().Unix()}, selectors...)...)
	if err != nil {
		return nil, fmt.Errorf("memory editor heads: %w", err)
	}
	defer rows.Close()
	records, _ := b.scanMemoryRecordRows(rows)
	return records, rows.Err()
}

// MemoryEditorBlocked includes HybridIndex's in-flight forget fence, which
// can take effect before the SQLite projection has consumed the tombstone.
func MemoryEditorBlocked(store Store, r MemoryRecord) bool {
	h, ok := store.(*HybridIndex)
	return ok && h.Index != nil && h.Index.blocked(r.Source.SessionID, r.ID)
}
