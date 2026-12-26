// Package memory — Memory promotion (dreaming) for consolidating short-term memories.
//
// This module implements memory consolidation that promotes frequently-recalled
// short-term memories to long-term storage. Inspired by human sleep consolidation,
// memories that meet certain thresholds (recall count, unique queries, relevance
// score) are promoted and optionally summarized.
//
// The promotion process:
//  1. Track recalls during Search/SearchSession operations
//  2. Periodically scan for promotion candidates
//  3. Group related memories by topic/embedding similarity
//  4. Generate consolidated summaries (optional, requires LLM)
//  5. Write promoted memories to persistent topic files
package memory

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// PromotionConfig configures memory promotion behavior.
type PromotionConfig struct {
	// Enabled toggles memory promotion (default: true).
	Enabled bool `json:"enabled"`

	// MinRecallCount is the minimum number of recalls before promotion (default: 3).
	MinRecallCount int `json:"min_recall_count"`

	// MinUniqueQueries is the minimum number of distinct queries (default: 2).
	MinUniqueQueries int `json:"min_unique_queries"`

	// MinScore is the minimum average relevance score (default: 0.75).
	MinScore float64 `json:"min_score"`

	// RecencyHalfLife is the number of days for recency decay (default: 14).
	// Older memories need higher recall counts to compensate.
	RecencyHalfLife int `json:"recency_half_life"`

	// MaxBatchSize limits how many memories to promote per sweep (default: 100).
	MaxBatchSize int `json:"max_batch_size"`

	// PromotedTopic is the default topic for promoted memories (default: "consolidated").
	PromotedTopic string `json:"promoted_topic"`

	// EnableSummary enables LLM-based summary generation for promoted memories.
	EnableSummary bool `json:"enable_summary"`

	// SummaryModel is the LLM model to use for summaries (default: "").
	SummaryModel string `json:"summary_model,omitempty"`

	// MemoryFileBudgetChars caps auto-promoted memory file sections. User-authored
	// content outside auto-promotion markers is preserved. Default: 10000.
	MemoryFileBudgetChars int `json:"memory_file_budget_chars,omitempty"`

	// PromotionFilePath optionally points at a MEMORY.md-style file where
	// promoted memories are appended as auto-promoted sections and compacted to
	// MemoryFileBudgetChars.
	PromotionFilePath string `json:"promotion_file_path,omitempty"`

	// DreamingPhases enables light/REM phase reporting around promotion sweeps.
	DreamingPhases bool `json:"dreaming_phases,omitempty"`

	// DreamingNarratives enables deterministic narrative reports for phase runs.
	DreamingNarratives bool `json:"dreaming_narratives,omitempty"`
}

// DefaultPromotionConfig returns sensible defaults.
func DefaultPromotionConfig() PromotionConfig {
	return PromotionConfig{
		Enabled:               true,
		MinRecallCount:        3,
		MinUniqueQueries:      2,
		MinScore:              0.75,
		RecencyHalfLife:       14,
		MaxBatchSize:          100,
		PromotedTopic:         "consolidated",
		EnableSummary:         false,
		MemoryFileBudgetChars: DefaultPromotionFileBudgetChars,
		DreamingPhases:        false,
		DreamingNarratives:    false,
	}
}

// RecallRecord represents tracking data for a single memory.
type RecallRecord struct {
	MemoryID        string   `json:"memory_id"`
	RecallCount     int      `json:"recall_count"`
	UniqueQueries   int      `json:"unique_queries"`
	QueryHashes     []string `json:"query_hashes"`
	LastRecallUnix  int64    `json:"last_recall_unix"`
	FirstRecallUnix int64    `json:"first_recall_unix"`
	AvgScore        float64  `json:"avg_score"`
	PromotedAt      int64    `json:"promoted_at,omitempty"`
	PromotedTo      string   `json:"promoted_to,omitempty"`
}

// PromotionCandidate represents a memory eligible for promotion.
type PromotionCandidate struct {
	Memory       IndexedMemory
	RecallRecord RecallRecord
	Score        float64 // Computed promotion score
}

// PromotionResult represents the outcome of a promotion sweep.
type PromotionResult struct {
	Candidates  int      `json:"candidates"`
	Promoted    int      `json:"promoted"`
	Skipped     int      `json:"skipped"`
	Errors      int      `json:"errors"`
	PromotedIDs []string `json:"promoted_ids,omitempty"`
	StartTime   int64    `json:"start_time"`
	EndTime     int64    `json:"end_time"`
	DurationMs  int64    `json:"duration_ms"`
}

// ── Recall Tracker ──────────────────────────────────────────────────────────

// RecallTracker tracks memory recalls for promotion analysis.
type RecallTracker struct {
	db  *sql.DB
	mu  sync.Mutex
	cfg PromotionConfig

	// Batch tracking for efficiency
	pending map[string]*recallUpdate
}

type recallUpdate struct {
	memoryID  string
	queryHash string
	score     float64
	timestamp int64
}

// NewRecallTracker creates a new recall tracker.
func NewRecallTracker(db *sql.DB, cfg PromotionConfig) *RecallTracker {
	return &RecallTracker{
		db:      db,
		cfg:     cfg,
		pending: make(map[string]*recallUpdate),
	}
}

// TrackRecall records a memory recall event.
func (t *RecallTracker) TrackRecall(memoryID, query string, score float64) {
	if !t.cfg.Enabled || memoryID == "" {
		return
	}

	queryHash := hashQuery(query)
	now := time.Now().Unix()

	t.mu.Lock()
	key := memoryID + ":" + queryHash
	t.pending[key] = &recallUpdate{
		memoryID:  memoryID,
		queryHash: queryHash,
		score:     score,
		timestamp: now,
	}
	t.mu.Unlock()
}

// TrackRecalls records multiple recall events (batch operation).
func (t *RecallTracker) TrackRecalls(results []IndexedMemory, query string) {
	if !t.cfg.Enabled || len(results) == 0 {
		return
	}

	queryHash := hashQuery(query)
	now := time.Now().Unix()

	t.mu.Lock()
	for i, r := range results {
		// Score decays with position (top result = 1.0, decay per position)
		positionScore := 1.0 / float64(i+1)
		key := r.MemoryID + ":" + queryHash
		t.pending[key] = &recallUpdate{
			memoryID:  r.MemoryID,
			queryHash: queryHash,
			score:     positionScore,
			timestamp: now,
		}
	}
	t.mu.Unlock()
}

// Flush writes pending recall updates to the database.
func (t *RecallTracker) Flush() error {
	t.mu.Lock()
	if len(t.pending) == 0 {
		t.mu.Unlock()
		return nil
	}

	updates := make([]*recallUpdate, 0, len(t.pending))
	for _, u := range t.pending {
		updates = append(updates, u)
	}
	t.pending = make(map[string]*recallUpdate)
	t.mu.Unlock()

	// Group by memory ID
	byMemory := make(map[string][]*recallUpdate)
	for _, u := range updates {
		byMemory[u.memoryID] = append(byMemory[u.memoryID], u)
	}

	// Update each memory's recall tracking
	for memoryID, recalls := range byMemory {
		if err := t.updateRecallRecord(memoryID, recalls); err != nil {
			// Log error but continue with other updates
			continue
		}
	}

	return nil
}

// updateRecallRecord updates the recall tracking for a single memory.
func (t *RecallTracker) updateRecallRecord(memoryID string, recalls []*recallUpdate) error {
	// Get existing record
	var record RecallRecord
	var queryHashesJSON sql.NullString

	err := t.db.QueryRow(`
		SELECT memory_id, recall_count, unique_queries, query_hashes,
		       last_recall_unix, first_recall_unix, avg_score, promoted_at, promoted_to
		FROM recall_tracking
		WHERE memory_id = ?
	`, memoryID).Scan(
		&record.MemoryID, &record.RecallCount, &record.UniqueQueries, &queryHashesJSON,
		&record.LastRecallUnix, &record.FirstRecallUnix, &record.AvgScore,
		&record.PromotedAt, &record.PromotedTo,
	)

	isNew := err == sql.ErrNoRows
	if err != nil && !isNew {
		return fmt.Errorf("query recall record: %w", err)
	}

	// Parse existing query hashes
	existingHashes := make(map[string]struct{})
	if queryHashesJSON.Valid && queryHashesJSON.String != "" {
		var hashes []string
		if json.Unmarshal([]byte(queryHashesJSON.String), &hashes) == nil {
			for _, h := range hashes {
				existingHashes[h] = struct{}{}
			}
		}
	}

	// Process new recalls
	var totalScore float64
	var latestTimestamp int64
	var earliestTimestamp int64 = record.FirstRecallUnix

	for _, r := range recalls {
		record.RecallCount++
		totalScore += r.score

		if _, exists := existingHashes[r.queryHash]; !exists {
			existingHashes[r.queryHash] = struct{}{}
			record.UniqueQueries++
		}

		if r.timestamp > latestTimestamp {
			latestTimestamp = r.timestamp
		}
		if earliestTimestamp == 0 || r.timestamp < earliestTimestamp {
			earliestTimestamp = r.timestamp
		}
	}

	record.MemoryID = memoryID
	record.LastRecallUnix = latestTimestamp
	record.FirstRecallUnix = earliestTimestamp

	// Compute running average score
	if record.RecallCount > 0 {
		// Weighted average: 70% existing avg, 30% new recalls
		newAvg := totalScore / float64(len(recalls))
		if isNew || record.AvgScore == 0 {
			record.AvgScore = newAvg
		} else {
			record.AvgScore = 0.7*record.AvgScore + 0.3*newAvg
		}
	}

	// Serialize query hashes
	hashes := make([]string, 0, len(existingHashes))
	for h := range existingHashes {
		hashes = append(hashes, h)
	}
	hashesJSON, _ := json.Marshal(hashes)

	// Upsert record
	_, err = t.db.Exec(`
		INSERT INTO recall_tracking (
			memory_id, recall_count, unique_queries, query_hashes,
			last_recall_unix, first_recall_unix, avg_score
		) VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(memory_id) DO UPDATE SET
			recall_count = excluded.recall_count,
			unique_queries = excluded.unique_queries,
			query_hashes = excluded.query_hashes,
			last_recall_unix = excluded.last_recall_unix,
			first_recall_unix = COALESCE(recall_tracking.first_recall_unix, excluded.first_recall_unix),
			avg_score = excluded.avg_score
	`, record.MemoryID, record.RecallCount, record.UniqueQueries, string(hashesJSON),
		record.LastRecallUnix, record.FirstRecallUnix, record.AvgScore)

	return err
}

// GetRecallRecord retrieves the recall tracking for a memory.
func (t *RecallTracker) GetRecallRecord(memoryID string) (*RecallRecord, error) {
	var record RecallRecord
	var queryHashesJSON, promotedTo sql.NullString
	var promotedAt sql.NullInt64

	err := t.db.QueryRow(`
		SELECT memory_id, recall_count, unique_queries, query_hashes,
		       last_recall_unix, first_recall_unix, avg_score, promoted_at, promoted_to
		FROM recall_tracking
		WHERE memory_id = ?
	`, memoryID).Scan(
		&record.MemoryID, &record.RecallCount, &record.UniqueQueries, &queryHashesJSON,
		&record.LastRecallUnix, &record.FirstRecallUnix, &record.AvgScore,
		&promotedAt, &promotedTo,
	)

	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	if queryHashesJSON.Valid {
		json.Unmarshal([]byte(queryHashesJSON.String), &record.QueryHashes)
	}
	if promotedAt.Valid {
		record.PromotedAt = promotedAt.Int64
	}
	if promotedTo.Valid {
		record.PromotedTo = promotedTo.String
	}

	return &record, nil
}

// ── Promotion Manager ───────────────────────────────────────────────────────

// PromotionManager handles memory promotion sweeps.
type PromotionManager struct {
	db      *sql.DB
	backend *SQLiteBackend
	cfg     PromotionConfig
	tracker *RecallTracker
	mu      sync.Mutex
	now     func() time.Time

	// Optional callback for generating summaries
	summarizer func(memories []IndexedMemory) (string, error)
}

// NewPromotionManager creates a new promotion manager.
func NewPromotionManager(backend *SQLiteBackend, cfg PromotionConfig) *PromotionManager {
	return &PromotionManager{
		db:      backend.db,
		backend: backend,
		cfg:     cfg,
		tracker: NewRecallTracker(backend.db, cfg),
		now:     time.Now,
	}
}

// SetSummarizer sets the callback for generating memory summaries.
func (m *PromotionManager) SetSummarizer(fn func([]IndexedMemory) (string, error)) {
	m.summarizer = fn
}

// Tracker returns the recall tracker for use during search.
func (m *PromotionManager) Tracker() *RecallTracker {
	return m.tracker
}

// FindCandidates finds memories eligible for promotion.
func (m *PromotionManager) FindCandidates() ([]PromotionCandidate, error) {
	if !m.cfg.Enabled {
		return nil, nil
	}

	// Query recall tracking for candidates meeting thresholds
	rows, err := m.db.Query(`
		SELECT rt.memory_id, rt.recall_count, rt.unique_queries, rt.query_hashes,
		       rt.last_recall_unix, rt.first_recall_unix, rt.avg_score
		FROM recall_tracking rt
		WHERE rt.promoted_at IS NULL
		  AND rt.recall_count >= ?
		  AND rt.unique_queries >= ?
		  AND rt.avg_score >= ?
		ORDER BY rt.recall_count DESC, rt.avg_score DESC, rt.memory_id ASC
		LIMIT ?
	`, m.cfg.MinRecallCount, m.cfg.MinUniqueQueries, m.cfg.MinScore, m.cfg.MaxBatchSize)

	if err != nil {
		return nil, fmt.Errorf("query candidates: %w", err)
	}
	defer rows.Close()

	var candidates []PromotionCandidate
	now := m.now().Unix()
	halfLifeSeconds := int64(m.cfg.RecencyHalfLife * 24 * 60 * 60)

	for rows.Next() {
		var record RecallRecord
		var queryHashesJSON sql.NullString

		err := rows.Scan(
			&record.MemoryID, &record.RecallCount, &record.UniqueQueries, &queryHashesJSON,
			&record.LastRecallUnix, &record.FirstRecallUnix, &record.AvgScore,
		)
		if err != nil {
			continue
		}

		if queryHashesJSON.Valid {
			json.Unmarshal([]byte(queryHashesJSON.String), &record.QueryHashes)
		}

		// Fetch the actual memory
		memory, err := m.fetchMemory(record.MemoryID)
		if err != nil || memory == nil {
			continue
		}

		// Re-check the immutable provenance boundary after loading the candidate.
		if !IsIndexedMemoryPromotionEligible(*memory) {
			continue
		}

		// Compute promotion score with recency decay
		age := now - record.LastRecallUnix
		recencyFactor := 1.0
		if halfLifeSeconds > 0 && age > 0 {
			recencyFactor = 1.0 / (1.0 + float64(age)/float64(halfLifeSeconds))
		}

		score := float64(record.RecallCount) * record.AvgScore * recencyFactor

		candidates = append(candidates, PromotionCandidate{
			Memory:       *memory,
			RecallRecord: record,
			Score:        score,
		})
	}

	// Sort by promotion score descending
	sort.SliceStable(candidates, func(i, j int) bool {
		return candidates[i].Score > candidates[j].Score
	})

	return candidates, nil
}

// fetchMemory retrieves a memory by ID.
func (m *PromotionManager) fetchMemory(memoryID string) (*IndexedMemory, error) {
	var mem IndexedMemory
	var keywords sql.NullString

	err := m.db.QueryRow(`
		SELECT id, session_id, role, topic, text, keywords, unix,
		       type, goal_id, task_id, run_id, episode_kind,
		       confidence, source, reviewed_at, reviewed_by, expires_at,
		       mem_status, superseded_by, invalidated_at, invalidated_by, invalidate_reason,
		       origin_class, session_kind, external_tool_taint, network_taint, recalled_content
		FROM memory_recall_chunks
		WHERE id = ?
	`, memoryID).Scan(
		&mem.MemoryID, &mem.SessionID, &mem.Role, &mem.Topic, &mem.Text, &keywords, &mem.Unix,
		&mem.Type, &mem.GoalID, &mem.TaskID, &mem.RunID, &mem.EpisodeKind,
		&mem.Confidence, &mem.Source, &mem.ReviewedAt, &mem.ReviewedBy, &mem.ExpiresAt,
		&mem.MemStatus, &mem.SupersededBy, &mem.InvalidatedAt, &mem.InvalidatedBy, &mem.InvalidateReason,
		&mem.OriginClass, &mem.SessionKind, &mem.ExternalToolTaint, &mem.NetworkTaint, &mem.RecalledContent,
	)

	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	if keywords.Valid {
		json.Unmarshal([]byte(keywords.String), &mem.Keywords)
	}

	return &mem, nil
}

// runUnderMaintenanceGate runs fn while holding the store-level maintenance gate
// (level 1 in the lock order maintenanceMu → PromotionManager.mu → b.mu). A
// production manager (NewPromotionManager) always has a backend; the nil-backend
// fallback exists only for manually constructed test managers. Callers MUST NOT
// already hold maintenanceMu — it is non-reentrant.
func (m *PromotionManager) runUnderMaintenanceGate(fn func() error) error {
	if m != nil && m.backend != nil {
		return m.backend.WithMaintenanceLock(fn)
	}
	return fn()
}

// Promote runs a promotion sweep, promoting eligible memories. It is a store
// mutating maintenance op, so it runs under the maintenance gate (swarmstr-r34j)
// before acquiring PromotionManager.mu, respecting the documented lock order.
func (m *PromotionManager) Promote() (*PromotionResult, error) {
	var result *PromotionResult
	var sweepErr error
	gateErr := m.runUnderMaintenanceGate(func() error {
		result, sweepErr = m.promoteSweep()
		return sweepErr
	})
	if sweepErr != nil {
		return result, sweepErr
	}
	return result, gateErr
}

// promoteSweep performs the promotion sweep. The caller (Promote) already holds
// the maintenance gate; promoteSweep acquires PromotionManager.mu.
func (m *PromotionManager) promoteSweep() (*PromotionResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	result := &PromotionResult{
		StartTime: time.Now().Unix(),
	}

	if !m.cfg.Enabled {
		result.EndTime = time.Now().Unix()
		return result, nil
	}

	// Flush any pending recalls first
	if err := m.tracker.Flush(); err != nil {
		// Log but continue
	}

	// Find candidates
	candidates, err := m.FindCandidates()
	if err != nil {
		result.EndTime = time.Now().Unix()
		result.DurationMs = (result.EndTime - result.StartTime) * 1000
		return result, err
	}

	result.Candidates = len(candidates)

	batches, lookupErrors := m.promotionBatches(candidates, false)
	result.Errors += lookupErrors
	now := m.now().Unix()
	for _, batch := range batches {
		// promoteGroup returns the IDs it actually committed (each revalidated
		// and claimed atomically), so a group-level file-write error still
		// contributes its committed promotions.
		promotedIDs, err := m.promoteGroup(batch.topic, batch.candidates, now)
		result.Promoted += len(promotedIDs)
		result.PromotedIDs = append(result.PromotedIDs, promotedIDs...)
		if err != nil {
			result.Errors++
			continue
		}
	}

	result.Skipped = result.Candidates - result.Promoted
	result.EndTime = time.Now().Unix()
	result.DurationMs = (result.EndTime - result.StartTime) * 1000

	return result, nil
}

type promotionBatch struct {
	topic, partition string
	candidates       []PromotionCandidate
}

// promotionBatches groups already-capped candidates using the authoritative
// partition, not legacy topic/scope labels. Preserve candidate rank within each
// batch and visit batches in topic/partition order.
func (m *PromotionManager) promotionBatches(candidates []PromotionCandidate, allowUnbound bool) ([]promotionBatch, int) {
	type key struct{ topic, partition string }
	byKey := make(map[key][]PromotionCandidate)
	lookupErrors := 0
	for _, candidate := range candidates {
		topic := candidate.Memory.Topic
		if topic == "" {
			topic = m.cfg.PromotedTopic
		}
		partition, err := m.promotionPartition(candidate.Memory.MemoryID)
		if err != nil {
			lookupErrors++
			continue
		}
		if partition == QuarantinePartitionKey || (partition == "" && !allowUnbound) {
			continue
		}
		k := key{topic, partition}
		byKey[k] = append(byKey[k], candidate)
	}
	batches := make([]promotionBatch, 0, len(byKey))
	for k, group := range byKey {
		batches = append(batches, promotionBatch{topic: k.topic, partition: k.partition, candidates: group})
	}
	sort.Slice(batches, func(i, j int) bool {
		if batches[i].topic != batches[j].topic {
			return batches[i].topic < batches[j].topic
		}
		return batches[i].partition < batches[j].partition
	})
	return batches, lookupErrors
}

func (m *PromotionManager) promotionPartition(id string) (string, error) {
	var partition string
	err := m.db.QueryRow(`SELECT COALESCE((SELECT partition_key FROM memory_records WHERE id=?),'')`, id).Scan(&partition)
	return partition, err
}

// promoteGroup promotes a group atomically. Claims, topic changes, and any
// consolidated row/projection commit in one SQLite transaction. The caller holds
// the maintenance gate and PromotionManager.mu; this method acquires b.mu last.
// A promotion-file mirror error is still best-effort and occurs after commit.
func (m *PromotionManager) promoteGroup(topic string, candidates []PromotionCandidate, timestamp int64) ([]string, error) {
	if len(candidates) == 0 {
		return nil, nil
	}

	partition := ""
	for i, c := range candidates {
		sourcePartition, err := m.promotionPartition(c.Memory.MemoryID)
		if err != nil {
			return nil, err
		}
		if i == 0 {
			partition = sourcePartition
		} else if partition != sourcePartition {
			// Do not expose a mixed group to a summarizer or a flat file.
			return nil, nil
		}
	}
	if m.cfg.EnableSummary && m.summarizer != nil && len(candidates) > 1 {
		// Admit the entire batch before exposing any input to the summarizer.
		// The commit rechecks admission under the write lock.
		tx, err := m.db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
		if err != nil {
			return nil, err
		}
		_, sources, err := m.loadSummarySources(tx, candidates, timestamp)
		_ = tx.Rollback()
		if err != nil || len(sources) == 0 {
			return nil, err
		}
		memories := make([]IndexedMemory, len(sources))
		for i, source := range sources {
			memories[i] = indexedMemoryFromDoc(source.ToDoc())
		}
		summary, err := m.summarizer(memories)
		if err == nil && summary != "" {
			promotedIDs, err := m.promoteSummarizedGroup(topic, summary, candidates, timestamp)
			if err != nil {
				return nil, err
			}
			if len(promotedIDs) > 0 && partition == "" {
				if err := m.appendPromotionFile(topic, fmt.Sprintf("Consolidated %s", topic), summary, timestamp); err != nil {
					return promotedIDs, err
				}
			}
			return promotedIDs, nil
		}
	}

	promotedIDs, promotedCandidates, err := m.promoteIndividualGroup(topic, candidates, timestamp)
	if err != nil {
		return nil, err
	}
	if len(promotedCandidates) > 0 && partition == "" {
		body := formatPromotedMemoryFileBody(promotedCandidates)
		if err := m.appendPromotionFile(topic, fmt.Sprintf("Promoted %s memories", topic), body, timestamp); err != nil {
			return promotedIDs, err
		}
	}
	return promotedIDs, nil
}

func (m *PromotionManager) promoteSummarizedGroup(topic, summary string, candidates []PromotionCandidate, timestamp int64) ([]string, error) {
	consolidatedID := GenerateMemoryID()
	consolidatedMem := IndexedMemory{
		MemoryID: consolidatedID, Topic: topic, Text: summary, Unix: timestamp,
		Type: "consolidated", Confidence: averageConfidence(candidates), Source: "promotion",
		OriginClass: string(MemoryOriginAgent), SessionKind: string(MemorySessionInteractive),
	}

	m.backend.mu.Lock()
	defer m.backend.mu.Unlock()
	tx, err := m.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	e, sources, err := m.loadSummarySources(tx, candidates, timestamp)
	if err != nil || len(sources) == 0 {
		return nil, err
	}

	promotedIDs := make([]string, 0, len(candidates))
	for _, source := range sources {
		claimed, err := markPromotedWithExecutor(tx, source.ID, consolidatedID, timestamp)
		if err != nil {
			return nil, err
		}
		if !claimed {
			// The summary was computed over the whole batch. Committing a
			// subset would leave its other inputs without evidence or guards.
			return nil, nil
		}
		promotedIDs = append(promotedIDs, source.ID)
	}
	doc := memoryDocFromIndexed(consolidatedMem)
	rec := MemoryRecordFromDoc(doc)
	rec.Scope = sources[0].Scope
	for _, source := range sources {
		rec.Taint.ExternalTool = rec.Taint.ExternalTool || source.Taint.ExternalTool
		rec.Taint.Network = rec.Taint.Network || source.Taint.Network
	}
	rec, err = normalizeNewGraphRecord(rec, e.actor)
	if err != nil {
		return nil, err
	}
	if err := e.createRecord(rec); err != nil {
		return nil, err
	}
	next, err := e.loadRecord(rec.ID)
	if err != nil {
		return nil, err
	}
	for _, source := range sources {
		if err := e.derivedFrom(next, source, GraphSourcePromotion); err != nil {
			return nil, err
		}
	}
	// Project the finalized record, including aggregate taint and its
	// normalized origin, but retain the legacy chunk type and topic label.
	projection := next.ToDoc()
	projection.Type, projection.Topic = doc.Type, doc.Topic
	if _, err := insertMemoryChunkWithExecutor(tx, projection); err != nil {
		return nil, err
	}
	if err := e.commit(); err != nil {
		return nil, err
	}

	m.backend.maintenanceWakeup.Notify()
	m.backend.clearCacheLocked()
	return promotedIDs, nil
}

// loadSummarySources resolves candidate IDs against one authority snapshot. A
// mixed-partition batch is skipped, as it is at the outer batching boundary.
func (m *PromotionManager) loadSummarySources(tx *sql.Tx, candidates []PromotionCandidate, timestamp int64) (sqliteGraphExecutor, []MemoryRecord, error) {
	ctx := context.Background()
	e := sqliteGraphExecutor{backend: m.backend, ctx: ctx, tx: tx,
		actor: GraphActor{ID: "system:promotion", Now: time.Unix(timestamp, 0).UTC()}}
	sources := make([]MemoryRecord, 0, len(candidates))
	for _, c := range candidates {
		r, found, err := m.backend.readMemoryRecord(ctx, tx, c.Memory.MemoryID)
		if err != nil {
			return e, nil, err
		}
		if !found || r.PartitionKey == "" || r.PartitionKey == QuarantinePartitionKey {
			return e, nil, ErrGraphForbidden
		}
		if len(sources) == 0 {
			e.actor.PartitionKey, e.actor.AgentID, e.actor.SessionID = r.PartitionKey, r.AgentID, r.Source.SessionID
		} else if r.PartitionKey != e.actor.PartitionKey {
			return e, nil, nil
		}
		sources = append(sources, r)
	}
	for _, r := range sources {
		if !admittedProducerSource(e.actor, r) {
			return e, nil, ErrGraphForbidden
		}
		if _, err := e.record(r.ID, true); err != nil {
			return e, nil, err
		}
		blocked, err := sqliteMemoryBlocked(tx, r.Source.SessionID, r.ID)
		if err != nil {
			return e, nil, err
		}
		if blocked {
			return e, nil, ErrGraphForbidden
		}
	}
	return e, sources, nil
}

func (m *PromotionManager) promoteIndividualGroup(topic string, candidates []PromotionCandidate, timestamp int64) ([]string, []PromotionCandidate, error) {
	m.backend.mu.Lock()
	defer m.backend.mu.Unlock()
	tx, err := m.db.Begin()
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()

	promotedIDs := make([]string, 0, len(candidates))
	promotedCandidates := make([]PromotionCandidate, 0, len(candidates))
	e := sqliteGraphExecutor{backend: m.backend, ctx: context.Background(), tx: tx, actor: GraphActor{ID: "system:promotion", Now: time.Unix(timestamp, 0).UTC()}}
	for _, c := range candidates {
		promotedTopic := topic
		if promotedTopic == "" {
			promotedTopic = m.cfg.PromotedTopic
		}
		claimed, err := markPromotedWithExecutor(tx, c.Memory.MemoryID, promotedTopic, timestamp)
		if err != nil {
			return nil, nil, err
		}
		if !claimed {
			continue
		}
		if c.Memory.Topic != promotedTopic {
			if _, err := tx.Exec(`UPDATE chunks SET topic = ? WHERE id = ?`, promotedTopic, c.Memory.MemoryID); err != nil {
				return nil, nil, err
			}
			ctx := context.Background()
			rec, found, err := m.backend.readMemoryRecord(ctx, tx, c.Memory.MemoryID)
			if err != nil {
				return nil, nil, err
			}
			if found && rec.PartitionKey != "" {
				e.actor.PartitionKey = rec.PartitionKey
				if _, err = e.reviseRecord(rec.ID, map[string]any{"subject": promotedTopic}); err != nil {
					return nil, nil, err
				}
			} else {
				return nil, nil, ErrGraphForbidden
			}
		}
		promotedIDs = append(promotedIDs, c.Memory.MemoryID)
		promotedCandidates = append(promotedCandidates, c)
	}
	if err := e.commit(); err != nil {
		return nil, nil, err
	}
	if len(promotedIDs) > 0 {
		m.backend.clearCacheLocked()
	}
	return promotedIDs, promotedCandidates, nil
}

func (m *PromotionManager) appendPromotionFile(topic, title, body string, timestamp int64) error {
	path := strings.TrimSpace(m.cfg.PromotionFilePath)
	if path == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	existing, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	body = strings.TrimSpace(body)
	if body == "" {
		return nil
	}
	if strings.TrimSpace(topic) != "" {
		body = "Topic: " + strings.TrimSpace(topic) + "\n\n" + body
	}
	section := FormatAutoPromotedSection(title, body, timestamp)
	content := strings.TrimRight(string(existing), "\n")
	if content != "" {
		content += "\n\n"
	}
	content += section + "\n"
	compacted, _ := CompactPromotionFile(content, m.cfg.MemoryFileBudgetChars)
	return os.WriteFile(path, []byte(compacted), 0o600)
}

func formatPromotedMemoryFileBody(candidates []PromotionCandidate) string {
	lines := make([]string, 0, len(candidates))
	for _, c := range candidates {
		text := strings.TrimSpace(c.Memory.Text)
		if text == "" {
			continue
		}
		lines = append(lines, "- "+text)
	}
	return strings.Join(lines, "\n")
}

// markPromotedWithExecutor atomically claims a source inside the caller's group
// transaction. A removed or already-promoted candidate is not claimable.
func markPromotedWithExecutor(exec sqliteReadWriter, memoryID, promotedTo string, timestamp int64) (bool, error) {
	res, err := exec.Exec(`
		UPDATE recall_tracking
		SET promoted_at = ?, promoted_to = ?
		WHERE memory_id = ? AND promoted_at IS NULL
		AND EXISTS (SELECT 1 FROM chunks WHERE id = recall_tracking.memory_id)
	`, timestamp, promotedTo, memoryID)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// GetPromotionStats returns statistics about memory promotion.
func (m *PromotionManager) GetPromotionStats() (map[string]any, error) {
	stats := make(map[string]any)

	// Total tracked memories
	var totalTracked int
	m.db.QueryRow(`SELECT COUNT(*) FROM recall_tracking`).Scan(&totalTracked)
	stats["total_tracked"] = totalTracked

	// Promoted memories
	var totalPromoted int
	m.db.QueryRow(`SELECT COUNT(*) FROM recall_tracking WHERE promoted_at IS NOT NULL`).Scan(&totalPromoted)
	stats["total_promoted"] = totalPromoted

	// Pending candidates (eligible but not yet promoted)
	var pendingCandidates int
	m.db.QueryRow(`
		SELECT COUNT(*) FROM recall_tracking
		WHERE promoted_at IS NULL
		  AND recall_count >= ?
		  AND unique_queries >= ?
		  AND avg_score >= ?
	`, m.cfg.MinRecallCount, m.cfg.MinUniqueQueries, m.cfg.MinScore).Scan(&pendingCandidates)
	stats["pending_candidates"] = pendingCandidates

	// Average recall count
	var avgRecallCount float64
	m.db.QueryRow(`SELECT AVG(recall_count) FROM recall_tracking WHERE recall_count > 0`).Scan(&avgRecallCount)
	stats["avg_recall_count"] = avgRecallCount

	// Average score
	var avgScore float64
	m.db.QueryRow(`SELECT AVG(avg_score) FROM recall_tracking WHERE avg_score > 0`).Scan(&avgScore)
	stats["avg_score"] = avgScore

	// Top recalled memories
	rows, err := m.db.Query(`
		SELECT memory_id, recall_count, unique_queries, avg_score
		FROM recall_tracking
		WHERE promoted_at IS NULL
		ORDER BY recall_count DESC
		LIMIT 5
	`)
	if err == nil {
		defer rows.Close()
		var topRecalled []map[string]any
		for rows.Next() {
			var memID string
			var recallCount, uniqueQueries int
			var avgScore float64
			if err := rows.Scan(&memID, &recallCount, &uniqueQueries, &avgScore); err == nil {
				topRecalled = append(topRecalled, map[string]any{
					"memory_id":      memID,
					"recall_count":   recallCount,
					"unique_queries": uniqueQueries,
					"avg_score":      avgScore,
				})
			}
		}
		stats["top_recalled"] = topRecalled
	}

	return stats, nil
}

// ResetPromotionStatus clears the promotion status for all memories.
// Use with caution - primarily for testing.
func (m *PromotionManager) ResetPromotionStatus() error {
	return m.runUnderMaintenanceGate(m.resetPromotionStatus)
}

func (m *PromotionManager) resetPromotionStatus() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, err := m.db.Exec(`UPDATE recall_tracking SET promoted_at = NULL, promoted_to = NULL`)
	return err
}

// ── Helper Functions ────────────────────────────────────────────────────────

// hashQuery creates a short hash of a query for deduplication.
func hashQuery(query string) string {
	normalized := strings.ToLower(strings.TrimSpace(query))
	h := sha256.Sum256([]byte(normalized))
	return hex.EncodeToString(h[:8]) // Use first 8 bytes
}

// averageConfidence computes the average confidence of promotion candidates.
func averageConfidence(candidates []PromotionCandidate) float64 {
	if len(candidates) == 0 {
		return 0.5
	}

	var sum float64
	for _, c := range candidates {
		conf := c.Memory.Confidence
		if conf <= 0 {
			conf = 0.5
		}
		sum += conf
	}
	return sum / float64(len(candidates))
}

// ── SQLite Backend Integration ──────────────────────────────────────────────

// EnablePromotion adds promotion tracking to a SQLiteBackend.
func (b *SQLiteBackend) EnablePromotion(cfg PromotionConfig) *PromotionManager {
	return NewPromotionManager(b, cfg)
}

// SearchWithTracking performs a search and tracks recalls for promotion.
func SearchWithTracking(backend *SQLiteBackend, manager *PromotionManager, query string, limit int) []IndexedMemory {
	results := backend.Search(query, limit)
	if manager != nil && len(results) > 0 {
		manager.Tracker().TrackRecalls(results, query)
	}
	return results
}

// SearchSessionWithTracking performs a session search and tracks recalls.
func SearchSessionWithTracking(backend *SQLiteBackend, manager *PromotionManager, sessionID, query string, limit int) []IndexedMemory {
	results := backend.SearchSession(sessionID, query, limit)
	if manager != nil && len(results) > 0 {
		manager.Tracker().TrackRecalls(results, query)
	}
	return results
}

// ── Cron Integration ────────────────────────────────────────────────────────

// PromotionJob represents a scheduled promotion job.
type PromotionJob struct {
	Manager  *PromotionManager
	Schedule string // Cron expression (e.g., "0 3 * * *")
	LastRun  int64
	Running  bool
	mu       sync.Mutex
}

// NewPromotionJob creates a new promotion job.
func NewPromotionJob(manager *PromotionManager, schedule string) *PromotionJob {
	return &PromotionJob{
		Manager:  manager,
		Schedule: schedule,
	}
}

// Run executes the promotion job. When DreamingPhases is enabled, the scheduled
// job runs the light/REM dreaming scheduler instead of a plain promotion sweep.
func (j *PromotionJob) Run() (*PromotionResult, error) {
	j.mu.Lock()
	if j.Running {
		j.mu.Unlock()
		return nil, fmt.Errorf("promotion job already running")
	}
	j.Running = true
	j.mu.Unlock()

	defer func() {
		j.mu.Lock()
		j.Running = false
		j.LastRun = time.Now().Unix()
		j.mu.Unlock()
	}()

	if j.Manager == nil {
		return &PromotionResult{StartTime: time.Now().Unix(), EndTime: time.Now().Unix()}, nil
	}
	if j.Manager.cfg.DreamingPhases {
		dreaming, err := RunDreamingPhases(j.Manager, DreamingConfig{Enabled: true, Narratives: j.Manager.cfg.DreamingNarratives}, nil)
		if err != nil {
			return nil, err
		}
		result := &PromotionResult{StartTime: time.Now().Unix(), EndTime: time.Now().Unix()}
		if dreaming != nil {
			for _, phase := range dreaming.Phases {
				result.Candidates += phase.Candidates
			}
			result.Promoted = dreaming.Promoted
			result.DurationMs = dreaming.DurationMS
		}
		return result, nil
	}
	return j.Manager.Promote()
}

// IsRunning returns whether the job is currently running.
func (j *PromotionJob) IsRunning() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.Running
}
