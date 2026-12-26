package memory

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

type CompactionConfig struct {
	EpisodeTTLDays  int
	AfterWrites     int
	DailyHour       *int
	Now             time.Time
	Reason          string
	SkipDedupe      bool
	SkipExpireStale bool
}

type CompactionResult struct {
	Expired               int      `json:"expired"`
	Deduped               int      `json:"deduped"`
	Superseded            int      `json:"superseded"`
	StaleFlagged          int      `json:"stale_flagged,omitempty"`
	SupersessionFix       int      `json:"supersession_fix,omitempty"`
	OutboxCompacted       int      `json:"outbox_compacted,omitempty"`
	NostrProvenancePruned int      `json:"nostr_provenance_pruned,omitempty"`
	NostrConflictPruned   int      `json:"nostr_conflict_pruned,omitempty"`
	Vacuumed              bool     `json:"vacuumed,omitempty"`
	Warnings              []string `json:"warnings,omitempty"`
}

const (
	memoryNostrProvenanceRetention = 90 * 24 * time.Hour
	memoryNostrConflictRetention   = 90 * 24 * time.Hour
	memoryNostrConflictMaxRows     = 1000
	memorySQLiteVacuumInterval     = 7 * 24 * time.Hour
)

type MemoryEvalCase struct {
	ID              string   `json:"id"`
	Query           string   `json:"query"`
	ExpectedIDs     []string `json:"expected_memory_ids,omitempty"`
	ExpectedSubject string   `json:"expected_subject,omitempty"`
	ExpectedType    string   `json:"expected_type,omitempty"`
	Scope           string   `json:"scope,omitempty"`
	Notes           string   `json:"notes,omitempty"`
}

type MemoryEvalRun struct {
	CaseCount           int      `json:"case_count"`
	RecallAt5           float64  `json:"recall_at_5"`
	RecallAt10          float64  `json:"recall_at_10"`
	NoResultRate        float64  `json:"no_result_rate"`
	StaleHitRate        float64  `json:"stale_hit_rate"`
	SupersededHitRate   float64  `json:"superseded_hit_rate"`
	DuplicateRate       float64  `json:"duplicate_hit_rate"`
	TokenCost           int      `json:"token_cost"`
	P50LatencyMS        float64  `json:"p50_latency_ms"`
	P95LatencyMS        float64  `json:"p95_latency_ms"`
	P99LatencyMS        float64  `json:"p99_latency_ms"`
	ReflectionPrecision float64  `json:"reflection_precision"`
	PromotionAcceptance float64  `json:"promotion_acceptance"`
	FailedCaseIDs       []string `json:"failed_case_ids,omitempty"`
}

func (b *SQLiteBackend) ensureUnifiedSchema() error {
	if b == nil || b.db == nil {
		return fmt.Errorf("sqlite backend is closed")
	}
	schema := `
	CREATE TABLE IF NOT EXISTS memory_records (
		id TEXT PRIMARY KEY,
		type TEXT NOT NULL,
		scope TEXT NOT NULL,
		subject TEXT,
		text TEXT NOT NULL,
		summary TEXT,
		keywords TEXT,
		tags TEXT,
		confidence REAL NOT NULL DEFAULT 0.5,
		salience REAL NOT NULL DEFAULT 0.0,
		source_kind TEXT,
		source_ref TEXT,
		source_session_id TEXT,
		source_event_id TEXT,
		source_file_path TEXT,
		source_nostr_event_id TEXT,
		origin_class TEXT NOT NULL DEFAULT 'untrusted',
		session_kind TEXT NOT NULL DEFAULT 'interactive',
		external_tool_taint INTEGER NOT NULL DEFAULT 0,
		network_taint INTEGER NOT NULL DEFAULT 0,
		recalled_content INTEGER NOT NULL DEFAULT 0,
		created_at INTEGER NOT NULL,
		updated_at INTEGER NOT NULL,
		valid_from INTEGER,
		valid_until INTEGER,
		pinned INTEGER NOT NULL DEFAULT 0,
		supersedes TEXT,
		superseded_by TEXT,
		deleted_at INTEGER,
		embedding_model TEXT,
		embedding_version TEXT,
		metadata TEXT,
		hash TEXT
	);
	CREATE INDEX IF NOT EXISTS idx_memory_records_type ON memory_records(type);
	CREATE INDEX IF NOT EXISTS idx_memory_records_scope ON memory_records(scope);
	CREATE INDEX IF NOT EXISTS idx_memory_records_subject ON memory_records(subject);
	CREATE INDEX IF NOT EXISTS idx_memory_records_updated ON memory_records(updated_at);
	CREATE INDEX IF NOT EXISTS idx_memory_records_deleted ON memory_records(deleted_at);
	CREATE INDEX IF NOT EXISTS idx_memory_records_superseded ON memory_records(superseded_by);
	CREATE INDEX IF NOT EXISTS idx_memory_records_hash ON memory_records(hash);

	CREATE VIRTUAL TABLE IF NOT EXISTS memory_fts USING fts5(
		id UNINDEXED,
		type,
		scope,
		subject,
		summary,
		text,
		keywords,
		tags,
		content='memory_records',
		content_rowid='rowid',
		tokenize='unicode61 remove_diacritics 2'
	);
	CREATE TRIGGER IF NOT EXISTS memory_records_ai AFTER INSERT ON memory_records BEGIN
		INSERT INTO memory_fts(rowid, id, type, scope, subject, summary, text, keywords, tags)
		VALUES (new.rowid, new.id, new.type, new.scope, new.subject, new.summary, new.text, new.keywords, new.tags);
	END;
	CREATE TRIGGER IF NOT EXISTS memory_records_ad AFTER DELETE ON memory_records BEGIN
		INSERT INTO memory_fts(memory_fts, rowid, id, type, scope, subject, summary, text, keywords, tags)
		VALUES ('delete', old.rowid, old.id, old.type, old.scope, old.subject, old.summary, old.text, old.keywords, old.tags);
	END;
	CREATE TRIGGER IF NOT EXISTS memory_records_au AFTER UPDATE ON memory_records BEGIN
		INSERT INTO memory_fts(memory_fts, rowid, id, type, scope, subject, summary, text, keywords, tags)
		VALUES ('delete', old.rowid, old.id, old.type, old.scope, old.subject, old.summary, old.text, old.keywords, old.tags);
		INSERT INTO memory_fts(rowid, id, type, scope, subject, summary, text, keywords, tags)
		VALUES (new.rowid, new.id, new.type, new.scope, new.subject, new.summary, new.text, new.keywords, new.tags);
	END;

	CREATE TABLE IF NOT EXISTS memory_sources (
		record_id TEXT NOT NULL,
		source_kind TEXT,
		source_ref TEXT,
		session_id TEXT,
		event_id TEXT,
		file_path TEXT,
		nostr_event_id TEXT,
		created_at INTEGER NOT NULL,
		PRIMARY KEY(record_id, source_kind, source_ref)
	);
	CREATE TABLE IF NOT EXISTS memory_sync_state (
		namespace TEXT PRIMARY KEY,
		last_event_id TEXT,
		last_created_at INTEGER,
		updated_at INTEGER NOT NULL
	);
	CREATE TABLE IF NOT EXISTS memory_eval_cases (
		id TEXT PRIMARY KEY,
		query TEXT NOT NULL,
		expected_ids TEXT,
		expected_subject TEXT,
		expected_type TEXT,
		scope TEXT,
		notes TEXT
	);
	CREATE TABLE IF NOT EXISTS memory_eval_runs (
		id TEXT PRIMARY KEY,
		run_at INTEGER NOT NULL,
		metrics TEXT NOT NULL
	);
	CREATE TABLE IF NOT EXISTS memory_events_outbox (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		record_id TEXT NOT NULL,
		event_kind TEXT NOT NULL,
		payload TEXT NOT NULL,
		created_at INTEGER NOT NULL,
		attempts INTEGER NOT NULL DEFAULT 0,
		last_attempt_at INTEGER,
		next_attempt_at INTEGER,
		publish_failed INTEGER NOT NULL DEFAULT 0,
		failed_at INTEGER,
		last_error TEXT
	);
	CREATE INDEX IF NOT EXISTS idx_memory_outbox_retry ON memory_events_outbox(publish_failed, next_attempt_at, created_at);
	CREATE INDEX IF NOT EXISTS idx_memory_outbox_failed ON memory_events_outbox(publish_failed, failed_at);
	CREATE TABLE IF NOT EXISTS memory_embeddings (
		record_id TEXT NOT NULL,
		embedding_model TEXT NOT NULL,
		embedding_version TEXT NOT NULL,
		embedding TEXT NOT NULL,
		updated_at INTEGER NOT NULL,
		PRIMARY KEY(record_id, embedding_model, embedding_version)
	);
	CREATE TABLE IF NOT EXISTS memory_nostr_provenance (
		namespace TEXT NOT NULL,
		event_id TEXT NOT NULL,
		relay_url TEXT NOT NULL,
		pubkey TEXT NOT NULL,
		record_id TEXT,
		created_at INTEGER NOT NULL,
		ingested_at INTEGER NOT NULL,
		PRIMARY KEY(namespace, event_id, relay_url)
	);
	CREATE INDEX IF NOT EXISTS idx_memory_nostr_provenance_record ON memory_nostr_provenance(record_id);
	CREATE TABLE IF NOT EXISTS reindex_status (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		record_id TEXT,
		started_at INTEGER NOT NULL,
		completed_at INTEGER,
		status TEXT NOT NULL DEFAULT 'started'
	);
	CREATE INDEX IF NOT EXISTS idx_reindex_status_started_at ON reindex_status(started_at);
	CREATE TABLE IF NOT EXISTS memory_maintenance_state (
		key TEXT PRIMARY KEY,
		value TEXT NOT NULL,
		updated_at INTEGER NOT NULL
	);
	CREATE TABLE IF NOT EXISTS memory_health_scores (
		checked_at INTEGER PRIMARY KEY,
		health_score REAL NOT NULL,
		status TEXT NOT NULL,
		issue_count INTEGER NOT NULL DEFAULT 0
	);
	`
	if _, err := b.db.Exec(schema); err != nil {
		return err
	}
	if err := ensureMemoryOutboxColumns(b.db); err != nil {
		return err
	}
	return ensureMemoryRecordProvenanceColumns(b.db)
}

func ensureMemoryRecordProvenanceColumns(db *sql.DB) error {
	columns, err := sqliteTableColumns(db, "memory_records")
	if err != nil {
		return err
	}
	alter := map[string]string{
		"origin_class":        `ALTER TABLE memory_records ADD COLUMN origin_class TEXT NOT NULL DEFAULT 'untrusted'`,
		"session_kind":        `ALTER TABLE memory_records ADD COLUMN session_kind TEXT NOT NULL DEFAULT 'interactive'`,
		"external_tool_taint": `ALTER TABLE memory_records ADD COLUMN external_tool_taint INTEGER NOT NULL DEFAULT 0`,
		"network_taint":       `ALTER TABLE memory_records ADD COLUMN network_taint INTEGER NOT NULL DEFAULT 0`,
		"recalled_content":    `ALTER TABLE memory_records ADD COLUMN recalled_content INTEGER NOT NULL DEFAULT 0`,
	}
	for column, stmt := range alter {
		if !columns[column] {
			if _, err := db.Exec(stmt); err != nil {
				return err
			}
		}
	}
	return nil
}

func (b *SQLiteBackend) BackfillUnifiedFromChunks(ctx context.Context) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if err := b.ensureUnifiedSchema(); err != nil {
		return 0, err
	}
	rows, err := b.db.Query(`
		SELECT id, session_id, role, topic, text, keywords, unix,
		type, goal_id, task_id, run_id, episode_kind,
		confidence, source, reviewed_at, reviewed_by, expires_at,
		mem_status, superseded_by, invalidated_at, invalidated_by, invalidate_reason,
		origin_class, session_kind, external_tool_taint, network_taint, recalled_content
		FROM chunks
		WHERE id NOT IN (SELECT id FROM memory_records)
		ORDER BY unix ASC
	`)
	if err != nil {
		return 0, err
	}
	mems := b.scanRowsNoRank(rows)
	if err := rows.Close(); err != nil {
		return 0, err
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	records := make([]MemoryRecord, 0, len(mems))
	for _, mem := range mems {
		rec, err := NormalizeMemoryRecord(MemoryRecordFromIndexed(mem))
		if err != nil {
			return 0, fmt.Errorf("normalize backfill record %q: %w", mem.MemoryID, err)
		}
		records = append(records, rec)
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	added := 0
	for _, rec := range records {
		var exists int
		if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM memory_records WHERE id = ?)`, rec.ID).Scan(&exists); err != nil {
			return 0, err
		}
		if exists != 0 {
			continue
		}
		changed, err := b.writeMemoryRecordWithExecutor(tx, rec)
		if err != nil {
			return 0, fmt.Errorf("backfill record %q: %w", rec.ID, err)
		}
		if changed {
			added++
		}
	}
	if err := bumpMemoryWriteCounters(tx, added); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	if added > 0 {
		b.clearCacheLocked()
		b.maintenanceWakeup.Notify()
	}
	return added, nil
}

func (b *SQLiteBackend) WriteMemoryRecord(ctx context.Context, rec MemoryRecord) error {
	if actor, ok := memoryWriteActor(ctx); ok {
		_, err := b.ApplyGraphMutation(ctx, GraphMutation{Change: CreateGraphRecord{Record: rec}}, actor)
		return err
	}
	if hasMemoryWriteActor(ctx) || rec.LineageID != "" || rec.PartitionKey != "" {
		return ErrGraphForbidden
	}
	start := time.Now()
	if err := b.ensureUnifiedSchema(); err != nil {
		recordMemoryTelemetry("write", start, map[string]any{"ok": false, "error": err.Error()})
		return err
	}
	rec, err := NormalizeMemoryRecord(rec)
	if err != nil {
		recordMemoryTelemetry("write", start, map[string]any{"ok": false, "error": err.Error()})
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if blocked, err := sqliteMemoryBlocked(b.db, rec.Source.SessionID, rec.ID); err != nil {
		return err
	} else if blocked {
		return ErrSessionForgotten
	}
	err = b.writeMemoryRecordLocked(ctx, rec)
	recordMemoryTelemetry("write", start, map[string]any{"ok": err == nil, "type": rec.Type, "scope": rec.Scope})
	return err
}

func (b *SQLiteBackend) writeMemoryRecordLocked(ctx context.Context, rec MemoryRecord) error {
	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	changed, err := b.writeMemoryRecordWithExecutor(tx, rec)
	if err != nil || !changed {
		return err
	}
	if err := bumpMemoryWriteCounters(tx, 1); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	b.clearCacheLocked()
	b.maintenanceWakeup.Notify()
	return nil
}

func (b *SQLiteBackend) writeMemoryRecordWithExecutor(exec sqliteReadWriter, rec MemoryRecord) (bool, error) {
	var existingOrigin, existingSession, existingLineage string
	var existingExternal, existingNetwork, existingRecalled int
	err := exec.QueryRow(`SELECT origin_class, session_kind, external_tool_taint, network_taint, recalled_content, lineage_id FROM memory_records WHERE id = ?`, rec.ID).
		Scan(&existingOrigin, &existingSession, &existingExternal, &existingNetwork, &existingRecalled, &existingLineage)
	if err != nil && err != sql.ErrNoRows {
		return false, err
	}
	if err == nil && existingLineage != rec.LineageID {
		return false, ErrGraphConflict
	}
	if err == nil && (existingOrigin != string(rec.OriginClass) || existingSession != string(rec.SessionKind) ||
		existingExternal != boolInt(rec.Taint.ExternalTool) || existingNetwork != boolInt(rec.Taint.Network) || existingRecalled != boolInt(rec.RecalledContent)) {
		return false, fmt.Errorf("memory record %q provenance is immutable", rec.ID)
	}
	const columns = `
			id, type, scope, subject, text, summary, keywords, tags,
			confidence, salience, source_kind, source_ref, source_session_id,
			source_event_id, source_file_path, source_nostr_event_id,
			origin_class, session_kind, external_tool_taint, network_taint, recalled_content,
			created_at, updated_at, valid_from, valid_until, pinned,
			supersedes, superseded_by, deleted_at, embedding_model,
			embedding_version, metadata, hash, lineage_id, partition_key`
	values := []any{rec.ID, rec.Type, rec.Scope, rec.Subject, rec.Text, rec.Summary, recordJSON(rec.Keywords), recordJSON(rec.Tags),
		rec.Confidence, rec.Salience, rec.Source.Kind, rec.Source.Ref, rec.Source.SessionID, rec.Source.EventID, rec.Source.FilePath, rec.Source.NostrEventID,
		string(rec.OriginClass), string(rec.SessionKind), boolInt(rec.Taint.ExternalTool), boolInt(rec.Taint.Network), boolInt(rec.RecalledContent),
		rec.CreatedAt.Unix(), rec.UpdatedAt.Unix(), rec.ValidFrom.Unix(), nullableUnix(rec.ValidUntil), boolInt(rec.Pinned),
		recordJSON(rec.Supersedes), rec.SupersededBy, nullableUnix(rec.DeletedAt), rec.EmbeddingModel, rec.EmbeddingVersion, recordJSON(rec.Metadata), contentHash(rec.Text), rec.LineageID, rec.PartitionKey}
	args := append(append([]any{}, values...), rec.ID)
	args = append(args, values...)
	params := placeholders(len(values))
	insert := `INSERT OR REPLACE`
	if rec.LineageID != "" {
		insert = `INSERT`
	}
	res, err := exec.Exec(insert+` INTO memory_records (`+columns+`) SELECT `+params+
		` WHERE NOT EXISTS (SELECT 1 FROM memory_records WHERE id = ? AND (`+columns+`) IS (`+params+`))`, args...)
	if err != nil {
		return false, err
	}
	changed, err := res.RowsAffected()
	if err != nil || changed == 0 {
		return false, err
	}
	if _, err := exec.Exec(`INSERT OR REPLACE INTO memory_sources (record_id, source_kind, source_ref, session_id, event_id, file_path, nostr_event_id, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		rec.ID, rec.Source.Kind, rec.Source.Ref, rec.Source.SessionID, rec.Source.EventID, rec.Source.FilePath, rec.Source.NostrEventID, rec.CreatedAt.Unix()); err != nil {
		return false, err
	}
	return true, nil
}

func (b *SQLiteBackend) QueryMemoryRecords(ctx context.Context, q MemoryQuery) ([]MemoryCard, error) {
	start := time.Now()
	explain, err := b.ExplainMemoryQuery(ctx, q)
	if err != nil {
		recordMemoryTelemetry("query", start, map[string]any{"ok": false, "error": err.Error()})
		return nil, err
	}
	tokenAlert := explain.TokenCost > memoryTokenAlertThreshold
	tokenTelemetry := recordMemoryTokenCost(q.SessionID, explain.TokenCost, q.TokenBudget)
	recordMemoryTelemetry("query", start, map[string]any{
		"ok":                                  true,
		"mode":                                explain.Mode,
		"intent":                              explain.Intent.Name,
		"count":                               len(explain.Results),
		"token_cost":                          explain.TokenCost,
		"token_budget":                        q.TokenBudget,
		"token_alert":                         tokenAlert,
		"token_cost_p50":                      tokenTelemetry.TokenCostP50,
		"token_cost_p95":                      tokenTelemetry.TokenCostP95,
		"token_cost_p99":                      tokenTelemetry.TokenCostP99,
		"session_token_budget_exceeded_count": tokenTelemetry.SessionTokenBudgetExceededCount,
	})
	rejected := make([]string, 0, len(explain.Excluded))
	for _, ex := range explain.Excluded {
		rejected = append(rejected, ex.ID)
	}
	selected := make([]string, 0, len(explain.Results))
	for _, c := range explain.Results {
		selected = append(selected, c.ID)
	}
	recordRetrievalTrace(MemoryRetrievalTrace{AtMS: time.Now().UTC().UnixMilli(), Query: explain.Query, Mode: explain.Mode, Intent: explain.Intent, LatencyMS: float64(time.Since(start).Microseconds()) / 1000, SelectedIDs: selected, RejectedIDs: rejected, CandidateSet: explain.CandidateSet})
	return explain.Results, nil
}

func (b *SQLiteBackend) queryMemoryRecordsLike(q MemoryQuery) ([]MemoryCard, error) {
	args := []any{}
	where := unifiedMetadataWhere(q, &args)
	for _, token := range tokenizeFTSQuery(q.Query) {
		where += " AND (r.text LIKE ? OR r.summary LIKE ? OR r.subject LIKE ?)"
		pattern := "%" + token + "%"
		args = append(args, pattern, pattern, pattern)
	}
	args = append(args, q.Limit)
	rows, err := b.db.Query(memoryRecordSelectSQL("")+`
		FROM memory_records r
		WHERE 1=1 `+where+`
		ORDER BY `+memoryRecordPinSQL+` DESC, r.updated_at DESC
		LIMIT ?
	`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	records, _ := b.scanMemoryRecordRows(rows)
	cards := make([]MemoryCard, 0, len(records))
	for _, rec := range records {
		cards = append(cards, MemoryCardFromRecord(rec, 0.45, q.IncludeSources))
	}
	return cards, nil
}

func (b *SQLiteBackend) GetMemoryRecord(ctx context.Context, id string) (MemoryRecord, bool, error) {
	_ = ctx
	if err := b.ensureUnifiedSchema(); err != nil {
		return MemoryRecord{}, false, err
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return MemoryRecord{}, false, nil
	}
	return b.readMemoryRecord(ctx, b.db, id)
}

type recordQueryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

const memoryRecordPinSQL = `COALESCE((SELECT l.pinned FROM memory_lineages l WHERE l.id=r.lineage_id AND l.partition_key=r.partition_key AND l.head_record_id=r.id),r.pinned)`

func (b *SQLiteBackend) readMemoryRecord(ctx context.Context, q recordQueryer, id string) (MemoryRecord, bool, error) {
	rows, err := q.QueryContext(ctx, memoryRecordSelectSQL("")+` FROM memory_records r WHERE r.id=?`, id)
	if err != nil {
		return MemoryRecord{}, false, err
	}
	defer rows.Close()
	records, _ := b.scanMemoryRecordRows(rows)
	if err := rows.Err(); err != nil {
		return MemoryRecord{}, false, err
	}
	if len(records) == 0 {
		return MemoryRecord{}, false, nil
	}
	return records[0], true, nil
}

func (b *SQLiteBackend) UpdateMemoryRecord(ctx context.Context, id string, patch map[string]any) (MemoryRecord, error) {
	actor, ok := memoryWriteActor(ctx)
	if !ok {
		return MemoryRecord{}, ErrGraphForbidden
	}
	if graphID(id) == "" {
		return MemoryRecord{}, invalidGraph("expected record ID required")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		return MemoryRecord{}, err
	}
	defer tx.Rollback()
	e := sqliteGraphExecutor{ctx: ctx, tx: tx, actor: actor, backend: b}
	record, err := e.reviseRecord(graphID(id), patch)
	if err != nil {
		return MemoryRecord{}, err
	}
	if err := tx.Commit(); err != nil {
		return MemoryRecord{}, err
	}
	if len(e.receipt.Changed) != 0 {
		b.clearCacheLocked()
		b.maintenanceWakeup.Notify()
	}
	return record, nil
}

func (b *SQLiteBackend) ForgetMemoryRecord(ctx context.Context, id string, mode string) (bool, error) {
	if actor, ok := memoryWriteActor(ctx); ok {
		r, err := b.ApplyGraphMutation(ctx, GraphMutation{Change: ForgetGraphRecord{RecordID: id, Mode: mode}}, actor)
		if err == ErrGraphNotFound {
			return false, nil
		}
		return len(r.Changed) != 0, err
	}
	if hasMemoryWriteActor(ctx) {
		return false, ErrGraphForbidden
	}
	rec, ok, err := b.GetMemoryRecord(ctx, id)
	if err != nil || !ok {
		return ok, err
	}
	if rec.PartitionKey != "" {
		return false, ErrGraphForbidden
	}
	now := time.Now().UTC()
	mode = strings.TrimSpace(strings.ToLower(mode))
	if mode == "" {
		mode = "soft_delete"
	}
	if mode == "local_only" {
		return b.Delete(id), nil
	}
	rec.DeletedAt = &now
	rec.UpdatedAt = now
	if rec.Metadata == nil {
		rec.Metadata = map[string]any{}
	}
	rec.Metadata["forget_mode"] = mode
	b.mu.Lock()
	defer b.mu.Unlock()
	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`UPDATE memory_records SET deleted_at = ?, updated_at = ?, metadata = ? WHERE id = ? AND deleted_at IS NULL`, now.Unix(), now.Unix(), recordJSON(rec.Metadata), id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil || n == 0 {
		return false, err
	}
	if err := bumpMemoryWriteCounters(tx, 1); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	b.clearCacheLocked()
	b.maintenanceWakeup.Notify()
	return true, nil
}

// CompactMemoryRecords runs a compaction sweep under the store maintenance gate
// (swarmstr-r34j) so it cannot interleave with promotion / migration / repair
// and race relational invariants across memory_records / memory_fts /
// memory_embeddings / legacy chunks.
func (b *SQLiteBackend) CompactMemoryRecords(ctx context.Context, cfg CompactionConfig) (CompactionResult, error) {
	if err := ctx.Err(); err != nil {
		return CompactionResult{}, err
	}
	var result CompactionResult
	var compactErr error
	gateErr := b.WithMaintenanceLock(func() error {
		result, compactErr = b.compactMemoryRecords(ctx, cfg)
		return compactErr
	})
	if compactErr != nil {
		return result, compactErr
	}
	if gateErr != nil {
		return CompactionResult{}, gateErr
	}
	return result, nil
}

// compactMemoryRecords is the ungated core of CompactMemoryRecords (it acquires
// b.mu). The maintenance gate is held by the caller: either the public
// CompactMemoryRecords wrapper, or RepairMemoryHealth, which calls this directly
// so it does not re-enter the non-reentrant maintenanceMu (swarmstr-r34j).
func (b *SQLiteBackend) compactMemoryRecords(ctx context.Context, cfg CompactionConfig) (CompactionResult, error) {
	start := time.Now()
	if err := b.ensureUnifiedSchema(); err != nil {
		recordMemoryTelemetry("compaction", start, map[string]any{"ok": false, "error": err.Error()})
		return CompactionResult{}, err
	}
	if cfg.Now.IsZero() {
		cfg.Now = time.Now().UTC()
	}
	if cfg.EpisodeTTLDays <= 0 {
		cfg.EpisodeTTLDays = 30
	}
	episodeCutoff := cfg.Now.Add(-time.Duration(cfg.EpisodeTTLDays) * 24 * time.Hour)
	cutoff := episodeCutoff.Unix()
	b.mu.Lock()
	defer b.mu.Unlock()
	var result CompactionResult
	if !cfg.SkipExpireStale {
		res, err := b.db.Exec(`UPDATE memory_records AS r SET valid_until = COALESCE(valid_until, ?), updated_at = CASE WHEN lineage_id='' THEN ? ELSE updated_at END WHERE `+memoryRecordPinSQL+` = 0 AND deleted_at IS NULL AND COALESCE(superseded_by, '') = '' AND type = ? AND updated_at < ?`, cutoff, cfg.Now.Unix(), MemoryRecordTypeEpisode, cutoff)
		if err != nil {
			return result, err
		}
		if n, nerr := res.RowsAffected(); nerr == nil {
			result.Expired = int(n)
		}
	}

	records, err := loadAllMemoryRecords(b.db)
	if err != nil {
		return result, err
	}

	if !cfg.SkipDedupe {
		clusters := detectDuplicateClusters(records)
		protectedTargets := pinnedDurableSupersessionTargets(records)
		for _, cluster := range clusters {
			for _, rec := range cluster.Members {
				if rec.ID == cluster.KeepID || rec.Pinned || isDurableRecord(rec) || protectedTargets[rec.ID] {
					continue
				}
				if rec.PartitionKey != "" {
					err := b.retireDuplicateGraphRecord(ctx, cluster.KeepID, rec, cfg.Now)
					if err != nil {
						result.Warnings = append(result.Warnings, fmt.Sprintf("dedupe retire %s: %v", rec.ID, err))
					} else {
						result.Deduped++
						result.Superseded++
					}
					continue
				}
				upd, err := b.db.Exec(`UPDATE memory_records SET superseded_by = ?, updated_at = ? WHERE id = ? AND COALESCE(superseded_by, '') = '' AND deleted_at IS NULL`, cluster.KeepID, cfg.Now.Unix(), rec.ID)
				if err != nil {
					result.Warnings = append(result.Warnings, fmt.Sprintf("dedupe supersede %s: %v", rec.ID, err))
					continue
				}
				if n, nerr := upd.RowsAffected(); nerr == nil && n > 0 {
					result.Deduped += int(n)
					result.Superseded += int(n)
				}
			}
		}
	}

	all, err := loadAllMemoryRecords(b.db)
	if err != nil {
		return result, err
	}
	{
		byID := make(map[string]MemoryRecord, len(all))
		for _, rec := range all {
			byID[rec.ID] = rec
		}
		for _, rec := range all {
			if rec.SupersededBy == "" || rec.LineageID != "" {
				continue
			}
			target, ok := byID[rec.SupersededBy]
			if !ok || target.DeletedAt != nil {
				upd, err := b.db.Exec(`UPDATE memory_records SET superseded_by = '', updated_at = ? WHERE id = ?`, cfg.Now.Unix(), rec.ID)
				if err != nil {
					result.Warnings = append(result.Warnings, fmt.Sprintf("repair dangling supersession %s: %v", rec.ID, err))
					continue
				}
				if n, nerr := upd.RowsAffected(); nerr == nil && n > 0 {
					result.SupersessionFix += int(n)
				}
			}
		}

		fixed, warnings := repairSupersessionCycles(b.db, all, cfg.Now)
		result.SupersessionFix += fixed
		result.Warnings = append(result.Warnings, warnings...)
	}

	if !cfg.SkipExpireStale {
		latest, err := loadAllMemoryRecords(b.db)
		if err != nil {
			return result, err
		}
		for _, rec := range latest {
			reason := staleReason(rec, cfg.Now, episodeCutoff)
			changed, err := applyStaleFlag(b.db, rec, cfg.Now, reason)
			if err != nil {
				return result, err
			}
			if changed {
				result.StaleFlagged++
			}
		}
	}
	n, err := compactMemoryOutboxLocked(b.db, cfg.Now)
	if err != nil {
		return result, err
	}
	result.OutboxCompacted = n
	provenancePruned, conflictPruned, err := b.compactMemoryNostrRetentionLocked(cfg.Now)
	if err != nil {
		result.Warnings = append(result.Warnings, fmt.Sprintf("nostr retention: %v", err))
	} else {
		result.NostrProvenancePruned = provenancePruned
		result.NostrConflictPruned = conflictPruned
	}
	vacuumed, err := b.vacuumMemorySQLiteIfDueLocked(cfg.Now)
	if err != nil {
		result.Warnings = append(result.Warnings, fmt.Sprintf("vacuum: %v", err))
	} else {
		result.Vacuumed = vacuumed
	}

	b.clearCacheLocked()
	if len(result.Warnings) > 0 {
		return result, fmt.Errorf("memory compaction incomplete: %s", strings.Join(result.Warnings, "; "))
	}
	if err := b.recordMemoryCompactedLocked(cfg); err != nil {
		return result, err
	}
	recordMemoryTelemetry("compaction", start, map[string]any{"ok": true, "expired": result.Expired, "deduped": result.Deduped, "superseded": result.Superseded, "stale": result.StaleFlagged, "repair": result.SupersessionFix, "outbox_compacted": result.OutboxCompacted, "nostr_provenance_pruned": result.NostrProvenancePruned, "nostr_conflict_pruned": result.NostrConflictPruned, "vacuumed": result.Vacuumed, "reason": cfg.Reason})
	return result, nil
}

func (b *SQLiteBackend) compactMemoryNostrRetentionLocked(now time.Time) (int, int, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	provenanceCutoff := now.Add(-memoryNostrProvenanceRetention).Unix()
	res, err := b.db.Exec(`DELETE FROM memory_nostr_provenance WHERE ingested_at < ?`, provenanceCutoff)
	if err != nil {
		return 0, 0, err
	}
	provenancePruned64, _ := res.RowsAffected()

	if err := b.ensureReflectionSchema(); err != nil {
		return int(provenancePruned64), 0, err
	}
	conflictCutoff := now.Add(-memoryNostrConflictRetention).Unix()
	res, err = b.db.Exec(`
		DELETE FROM memory_reflection_candidates
		WHERE metadata LIKE '%"nostr_conflict":true%'
		AND status NOT IN (?, ?)
		AND updated_at < ?
	`, ReflectionCandidateStatusPending, ReflectionCandidateStatusApplying, conflictCutoff)
	if err != nil {
		return int(provenancePruned64), 0, err
	}
	conflictPruned64, _ := res.RowsAffected()
	res, err = b.db.Exec(`
		DELETE FROM memory_reflection_candidates
		WHERE id IN (
			SELECT id FROM memory_reflection_candidates
			WHERE metadata LIKE '%"nostr_conflict":true%'
			ORDER BY updated_at ASC, created_at ASC
			LIMIT max((SELECT COUNT(*) FROM memory_reflection_candidates WHERE metadata LIKE '%"nostr_conflict":true%') - ?, 0)
		)
	`, memoryNostrConflictMaxRows)
	if err != nil {
		return int(provenancePruned64), int(conflictPruned64), err
	}
	boundedPruned64, _ := res.RowsAffected()
	return int(provenancePruned64), int(conflictPruned64 + boundedPruned64), nil
}

func (b *SQLiteBackend) vacuumMemorySQLiteIfDueLocked(now time.Time) (bool, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	last := unixTimeFromMaintenance(b.db, "last_vacuum_at")
	if !last.IsZero() && now.Sub(last) < memorySQLiteVacuumInterval {
		return false, nil
	}
	if _, err := b.db.Exec(`VACUUM`); err != nil {
		return false, err
	}
	maintenanceSet(b.db, "last_vacuum_at", fmt.Sprintf("%d", now.Unix()), now)
	return true, nil
}

func (b *SQLiteBackend) MemoryCompactionState(ctx context.Context) (MemoryCompactionState, error) {
	if err := b.ensureUnifiedSchema(); err != nil {
		return MemoryCompactionState{}, err
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	var state MemoryCompactionState
	if err := b.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM memory_records`).Scan(&state.RecordCount); err != nil {
		return state, err
	}
	state.WritesSinceCompact = maintenanceInt(b.db, "writes_since_compact")
	state.LastCompactedAt = unixTimeFromMaintenance(b.db, "last_compacted_at")
	state.LastWriteAt = unixTimeFromMaintenance(b.db, "last_write_at")
	state.DirtySince = unixTimeFromMaintenance(b.db, "dirty_since")
	state.LastDailyCompactDate = maintenanceString(b.db, "last_daily_compact_date")
	return state, nil
}

func bumpMemoryWriteCounters(tx *sql.Tx, count int) error {
	if count <= 0 {
		return nil
	}
	now := time.Now().Unix()
	_, err := tx.Exec(`INSERT INTO memory_maintenance_state(key, value, updated_at)
		VALUES ('writes_since_compact', ?, ?), ('last_write_at', ?, ?), ('dirty_since', ?, ?)
		ON CONFLICT(key) DO UPDATE SET value = CASE
			WHEN excluded.key = 'writes_since_compact' THEN CAST(value AS INTEGER) + CAST(excluded.value AS INTEGER)
			WHEN excluded.key = 'dirty_since' AND CAST(value AS INTEGER) > 0 THEN value
			ELSE excluded.value END, updated_at = excluded.updated_at`, count, now, now, now, now, now)
	return err
}

func (b *SQLiteBackend) recordMemoryCompactedLocked(cfg CompactionConfig) error {
	// b.mu excludes record writers throughout the sweep and acknowledgement.
	// Persist the whole watermark transition in one SQL statement.
	now := cfg.Now.Unix()
	daily := dailyCompactionDate(cfg)
	_, err := b.db.Exec(`INSERT INTO memory_maintenance_state(key, value, updated_at)
		VALUES ('writes_since_compact', '0', ?), ('dirty_since', '0', ?), ('last_compacted_at', ?, ?),
		('last_compact_reason', ?, ?), ('last_daily_compact_date', ?, ?)
		ON CONFLICT(key) DO UPDATE SET value = CASE
			WHEN excluded.key = 'last_daily_compact_date' AND excluded.value = '' THEN value
			ELSE excluded.value END, updated_at = excluded.updated_at`, now, now, now, now, cfg.Reason, now, daily, now)
	return err
}

func maintenanceSet(db *sql.DB, key, value string, now time.Time) {
	if db == nil || strings.TrimSpace(key) == "" {
		return
	}
	_, _ = db.Exec(`INSERT INTO memory_maintenance_state(key, value, updated_at) VALUES (?, ?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`, key, value, now.Unix())
}

func maintenanceString(db *sql.DB, key string) string {
	if db == nil || strings.TrimSpace(key) == "" {
		return ""
	}
	var value string
	if err := db.QueryRow(`SELECT value FROM memory_maintenance_state WHERE key = ?`, key).Scan(&value); err != nil {
		return ""
	}
	return value
}

func maintenanceInt(db *sql.DB, key string) int {
	var out int
	_, _ = fmt.Sscanf(maintenanceString(db, key), "%d", &out)
	return out
}

func unixTimeFromMaintenance(db *sql.DB, key string) time.Time {
	var unix int64
	_, _ = fmt.Sscanf(maintenanceString(db, key), "%d", &unix)
	if unix <= 0 {
		return time.Time{}
	}
	return time.Unix(unix, 0).UTC()
}

func normalizeMemoryQuery(q MemoryQuery) MemoryQuery {
	q.Query = strings.TrimSpace(q.Query)
	q.Mode = strings.TrimSpace(strings.ToLower(q.Mode))
	if q.Mode == "" {
		q.Mode = "fast"
	}
	if q.Limit <= 0 {
		q.Limit = 8
	}
	if q.Limit > 50 {
		q.Limit = 50
	}
	q.Scopes = normalizeStringSlice(q.Scopes)
	q.Types = normalizeStringSlice(q.Types)
	for i := range q.Types {
		q.Types[i] = NormalizeMemoryRecordType(q.Types[i])
	}
	q.Tags = normalizeStringSlice(q.Tags)
	return q
}

func unifiedMetadataWhere(q MemoryQuery, args *[]any) string {
	parts := []string{}
	now := time.Now().UTC().Unix()
	if q.Mode != "audit" {
		parts = append(parts, "r.deleted_at IS NULL")
		parts = append(parts, "(r.superseded_by IS NULL OR r.superseded_by = '')")
		parts = append(parts, "(r.valid_until IS NULL OR r.valid_until = 0 OR r.valid_until > ?)")
		*args = append(*args, now)
	}
	if len(q.Scopes) > 0 {
		parts = append(parts, "r.scope IN ("+placeholders(len(q.Scopes))+")")
		for _, s := range q.Scopes {
			*args = append(*args, s)
		}
	}
	if q.SessionID != "" {
		parts = append(parts, "(r.scope NOT IN ('session','local') OR r.source_session_id = ?)")
		*args = append(*args, q.SessionID)
	}
	if len(q.Types) > 0 {
		parts = append(parts, "r.type IN ("+placeholders(len(q.Types))+")")
		for _, t := range q.Types {
			*args = append(*args, t)
		}
	}
	for _, tag := range q.Tags {
		parts = append(parts, "(r.tags LIKE ? OR r.keywords LIKE ?)")
		pattern := `%"` + strings.ReplaceAll(tag, `"`, `""`) + `"%`
		*args = append(*args, pattern, pattern)
	}
	if len(parts) == 0 {
		return ""
	}
	return " AND " + strings.Join(parts, " AND ")
}

func (b *SQLiteBackend) scanMemoryRecordRows(rows *sql.Rows) ([]MemoryRecord, []float64) {
	var records []MemoryRecord
	var ranks []float64
	for rows.Next() {
		var rec MemoryRecord
		var keywords, tags, supersedes, metadata sql.NullString
		var validFrom, validUntil, deletedAt sql.NullInt64
		var pinned, externalToolTaint, networkTaint, recalledContent int
		var rank float64
		var createdAt, updatedAt int64
		err := rows.Scan(&rec.ID, &rec.Type, &rec.Scope, &rec.Subject, &rec.Text, &rec.Summary, &keywords, &tags,
			&rec.Confidence, &rec.Salience, &rec.Source.Kind, &rec.Source.Ref, &rec.Source.SessionID, &rec.Source.EventID, &rec.Source.FilePath, &rec.Source.NostrEventID,
			&rec.OriginClass, &rec.SessionKind, &externalToolTaint, &networkTaint, &recalledContent,
			&createdAt, &updatedAt, &validFrom, &validUntil, &pinned, &supersedes, &rec.SupersededBy, &deletedAt, &rec.EmbeddingModel, &rec.EmbeddingVersion, &metadata, &rec.LineageID, &rec.PartitionKey, &rank)
		if err != nil {
			continue
		}
		rec.CreatedAt = time.Unix(createdAt, 0).UTC()
		rec.UpdatedAt = time.Unix(updatedAt, 0).UTC()
		if validFrom.Valid && validFrom.Int64 > 0 {
			rec.ValidFrom = time.Unix(validFrom.Int64, 0).UTC()
		}
		if validUntil.Valid && validUntil.Int64 > 0 {
			v := time.Unix(validUntil.Int64, 0).UTC()
			rec.ValidUntil = &v
		}
		if deletedAt.Valid && deletedAt.Int64 > 0 {
			d := time.Unix(deletedAt.Int64, 0).UTC()
			rec.DeletedAt = &d
		}
		rec.Pinned = pinned != 0
		rec.Taint.ExternalTool = externalToolTaint != 0
		rec.Taint.Network = networkTaint != 0
		rec.RecalledContent = recalledContent != 0
		_ = json.Unmarshal([]byte(keywords.String), &rec.Keywords)
		_ = json.Unmarshal([]byte(tags.String), &rec.Tags)
		_ = json.Unmarshal([]byte(supersedes.String), &rec.Supersedes)
		_ = json.Unmarshal([]byte(metadata.String), &rec.Metadata)
		records = append(records, rec)
		ranks = append(ranks, rank)
	}
	return records, ranks
}

func applyRecordPatch(rec *MemoryRecord, patch map[string]any) {
	for k, v := range patch {
		switch strings.ToLower(strings.TrimSpace(k)) {
		case "text":
			if s, ok := v.(string); ok {
				rec.Text = s
			}
		case "summary":
			if s, ok := v.(string); ok {
				rec.Summary = s
			}
		case "type":
			if s, ok := v.(string); ok {
				rec.Type = NormalizeMemoryRecordType(s)
			}
		case "scope":
			if s, ok := v.(string); ok {
				rec.Scope = NormalizeMemoryRecordScope(s)
			}
		case "subject":
			if s, ok := v.(string); ok {
				rec.Subject = normalizeSubject(s)
			}
		case "tags":
			rec.Tags = anyStringSlice(v)
		case "pinned":
			if b, ok := v.(bool); ok {
				rec.Pinned = b
			}
		case "confidence":
			if f, ok := anyFloat(v); ok {
				rec.Confidence = f
			}
		}
	}
}

func anyStringSlice(v any) []string {
	switch t := v.(type) {
	case []string:
		return normalizeStringSlice(t)
	case []any:
		out := make([]string, 0, len(t))
		for _, item := range t {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return normalizeStringSlice(out)
	case string:
		return normalizeStringSlice(strings.Split(t, ","))
	default:
		return nil
	}
}

func anyFloat(v any) (float64, bool) {
	switch t := v.(type) {
	case float64:
		return t, true
	case float32:
		return float64(t), true
	case int:
		return float64(t), true
	case int64:
		return float64(t), true
	default:
		return 0, false
	}
}

func nullableUnix(t *time.Time) any {
	if t == nil || t.IsZero() {
		return nil
	}
	return t.UTC().Unix()
}

func boolInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

func placeholders(n int) string {
	if n <= 0 {
		return ""
	}
	parts := make([]string, n)
	for i := range parts {
		parts[i] = "?"
	}
	return strings.Join(parts, ",")
}

func normalizedTextHash(text string) string {
	return contentHash(strings.ToLower(strings.Join(strings.Fields(text), " ")))
}
