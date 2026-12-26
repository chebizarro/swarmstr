package memory

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"os"
	"sort"
	"strings"
	"time"
)

type duplicateCluster struct {
	KeepID  string
	Members []MemoryRecord
}

type supersessionHealth struct {
	MissingTargets []string
	Cycles         []string
	Conflicts      []string
	Repairs        int
}

// Portable compaction retires eligible heads in one snapshot. It never edits
// an immutable revision or touches the guard collections.
func (g *JSONGraph) CompactMemoryRecords(ctx context.Context, cfg CompactionConfig) (CompactionResult, error) {
	g.writer.Lock()
	defer g.writer.Unlock()
	s := g.current.Load()
	if s == nil {
		return CompactionResult{}, os.ErrClosed
	}
	if g.lock == nil {
		return CompactionResult{}, &GraphUnavailableError{"read-only authority"}
	}
	if err := ctx.Err(); err != nil {
		return CompactionResult{}, err
	}
	if cfg.Now.IsZero() {
		cfg.Now = time.Now().UTC()
	}
	if cfg.EpisodeTTLDays <= 0 {
		cfg.EpisodeTTLDays = 30
	}
	cutoff := cfg.Now.AddDate(0, 0, -cfg.EpisodeTTLDays)
	next := s.copy()
	var records []MemoryRecord
	var result CompactionResult
	retire := func(r MemoryRecord) {
		l := next.Lineages[r.LineageID]
		l.RetiredAt = graphOptionalTime(&cfg.Now)
		next.Lineages[l.ID] = l
		next.enqueueProjection(projectionRecordKey(r.ID, true), cfg.Now)
	}
	for id := range s.Records {
		if err := ctx.Err(); err != nil {
			return CompactionResult{}, err
		}
		r, _ := s.readRecord(id)
		if !s.recordReadable(r) || !s.activeRecord(r, cfg.Now) {
			continue
		}
		if !cfg.SkipExpireStale && !r.Pinned && r.Type == MemoryRecordTypeEpisode && r.UpdatedAt.Before(cutoff) {
			retire(r)
			result.Expired++
		} else {
			records = append(records, r)
		}
	}
	if !cfg.SkipDedupe {
		protected := pinnedDurableSupersessionTargets(records)
		for _, cluster := range detectDuplicateClusters(records) {
			keeper := next.Records[cluster.KeepID]
			e := jsonGraphExecutor{ctx: ctx, s: next, actor: compactionActor(keeper.PartitionKey, cfg.Now)}
			for _, r := range cluster.Members {
				if r.ID == cluster.KeepID || r.Pinned || isDurableRecord(r) || protected[r.ID] {
					continue
				}
				if err := e.putLink(graphSupersession(keeper, r, e.actor)); err != nil {
					return CompactionResult{}, err
				}
				retire(r)
				r.SupersededBy = keeper.ID
				next.Records[r.ID] = r
				result.Deduped++
				result.Superseded++
			}
		}
	}
	if result.Expired+result.Deduped == 0 {
		return result, nil
	}
	if s.Generation == math.MaxUint64 {
		return CompactionResult{}, errors.New("JSON graph generation exhausted")
	}
	next.Generation++
	if err := g.commit(ctx, next); err != nil {
		var uncertain *JSONGraphDurabilityError
		if errors.As(err, &uncertain) {
			return result, err
		}
		return CompactionResult{}, err
	}
	return result, nil
}

func loadAllMemoryRecords(db *sql.DB, candidatesOnly bool) ([]MemoryRecord, error) {
	where := ""
	if candidatesOnly {
		where = " WHERE NOT " + memoryRecordRetiredHeadSQL + " AND NOT " + memoryRecordQuarantineSQL + " AND NOT " + memoryRecordForgottenHistorySQL
	}
	rows, err := db.Query(memoryRecordSelectSQL("0.0") + " FROM memory_records r" + where + " ORDER BY r.updated_at DESC")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	b := &SQLiteBackend{}
	recs, _ := b.scanMemoryRecordRows(rows)
	return recs, nil
}

func detectDuplicateClusters(records []MemoryRecord) []duplicateCluster {
	type key struct{ partition, text string }
	groups := map[key][]MemoryRecord{}
	for _, rec := range records {
		if rec.DeletedAt != nil || rec.SupersededBy != "" {
			continue
		}
		norm := normalizeComparableText(rec.Text)
		if norm == "" {
			continue
		}
		group := key{rec.PartitionKey, norm}
		groups[group] = append(groups[group], rec)
	}
	clusters := make([]duplicateCluster, 0)
	for _, members := range groups {
		if len(members) < 2 {
			continue
		}
		keep := chooseClusterKeeper(members)
		clusters = append(clusters, duplicateCluster{KeepID: keep.ID, Members: members})
	}
	return clusters
}

func compactionActor(partition string, now time.Time) GraphActor {
	return GraphActor{ID: "system:compaction", PartitionKey: partition, Now: now}
}

// The caller holds the maintenance and write locks. A bound duplicate gets
// a retirement with evidence, not a raw backlink to a row in another partition.
func (b *SQLiteBackend) retireDuplicateGraphRecord(ctx context.Context, keeperID string, duplicate MemoryRecord, now time.Time) error {
	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	e := sqliteGraphExecutor{backend: b, ctx: ctx, tx: tx, actor: compactionActor(duplicate.PartitionKey, now)}
	keeper, err := e.loadRecord(keeperID)
	if err != nil {
		return err
	}
	if err := e.supersession(keeper, duplicate); err != nil {
		return err
	}
	if err := graphOneRow(tx.ExecContext(ctx, `UPDATE memory_lineages SET retired_at=? WHERE id=? AND head_record_id=? AND pinned=0 AND retired_at IS NULL`, now.UnixMilli(), duplicate.LineageID, duplicate.ID)); err != nil {
		return err
	}
	if err := graphOneRow(tx.ExecContext(ctx, `UPDATE memory_records SET superseded_by=? WHERE id=? AND deleted_at IS NULL AND superseded_by=''`, keeper.ID, duplicate.ID)); err != nil {
		return err
	}
	if err := e.exec(`DELETE FROM chunks WHERE id=?`, duplicate.ID); err != nil {
		return err
	}
	e.changed("record", duplicate.ID, e.recordVisibility(duplicate), nil)
	return e.commit()
}

func chooseClusterKeeper(records []MemoryRecord) MemoryRecord {
	sorted := append([]MemoryRecord(nil), records...)
	sort.SliceStable(sorted, func(i, j int) bool {
		a := sorted[i]
		b := sorted[j]
		if a.Pinned != b.Pinned {
			return a.Pinned
		}
		if isDurableRecord(a) != isDurableRecord(b) {
			return isDurableRecord(a)
		}
		if !a.UpdatedAt.Equal(b.UpdatedAt) {
			return a.UpdatedAt.After(b.UpdatedAt)
		}
		if a.Confidence != b.Confidence {
			return a.Confidence > b.Confidence
		}
		return a.ID < b.ID
	})
	return sorted[0]
}

func isDurableRecord(rec MemoryRecord) bool {
	if rec.Pinned || strings.TrimSpace(rec.Source.FilePath) != "" {
		return true
	}
	if rec.Metadata == nil {
		return false
	}
	v, ok := rec.Metadata["durable"]
	if !ok {
		return false
	}
	b, ok := v.(bool)
	return ok && b
}

func normalizeComparableText(text string) string {
	text = strings.ToLower(strings.TrimSpace(text))
	if text == "" {
		return ""
	}
	return strings.Join(strings.Fields(text), " ")
}

func applyStaleFlag(db *sql.DB, rec MemoryRecord, now time.Time, reason string) (bool, error) {
	if reason == "" || rec.PartitionKey != "" || rec.Pinned || isDurableRecord(rec) {
		return false, nil
	}
	meta := cloneMetadata(rec.Metadata)
	if meta == nil {
		meta = map[string]any{}
	}
	if v, ok := meta["stale"].(bool); ok && v {
		if s, ok := meta["stale_reason"].(string); ok && s == reason {
			return false, nil
		}
	}
	meta["stale"] = true
	meta["stale_reason"] = reason
	_, err := db.Exec(`UPDATE memory_records SET metadata = ?, updated_at = ? WHERE id = ?`, recordJSON(meta), now.Unix(), rec.ID)
	return err == nil, err
}

func staleReason(rec MemoryRecord, now time.Time, episodeCutoff time.Time) string {
	if rec.DeletedAt != nil || rec.SupersededBy != "" {
		return ""
	}
	if rec.ValidUntil != nil && !rec.ValidUntil.After(now) {
		return "expired"
	}
	if rec.Type == MemoryRecordTypeEpisode && rec.UpdatedAt.Before(episodeCutoff) {
		return "stale_episode"
	}
	return ""
}

func pinnedDurableSupersessionTargets(records []MemoryRecord) map[string]bool {
	out := map[string]bool{}
	for _, rec := range records {
		if !rec.Pinned && !isDurableRecord(rec) {
			continue
		}
		for _, id := range rec.Supersedes {
			id = strings.TrimSpace(id)
			if id != "" {
				out[id] = true
			}
		}
	}
	return out
}

func repairSupersessionCycles(db *sql.DB, records []MemoryRecord, now time.Time) (int, []string) {
	byID := make(map[string]MemoryRecord, len(records))
	for _, rec := range records {
		byID[rec.ID] = rec
	}
	visited := map[string]bool{}
	repaired := map[string]bool{}
	fixes := 0
	warnings := []string{}
	for _, start := range records {
		if visited[start.ID] || start.SupersededBy == "" {
			continue
		}
		pathIndex := map[string]int{}
		path := []MemoryRecord{}
		curID := start.ID
		for strings.TrimSpace(curID) != "" {
			if idx, ok := pathIndex[curID]; ok {
				cycle := path[idx:]
				if len(cycle) > 0 && !cycleAlreadyRepaired(cycle, repaired) {
					n, ws := repairSupersessionCycle(db, cycle, now)
					fixes += n
					warnings = append(warnings, ws...)
					for _, rec := range cycle {
						repaired[rec.ID] = true
					}
				}
				break
			}
			if visited[curID] {
				break
			}
			rec, ok := byID[curID]
			if !ok {
				break
			}
			pathIndex[curID] = len(path)
			path = append(path, rec)
			curID = rec.SupersededBy
		}
		for _, rec := range path {
			visited[rec.ID] = true
		}
	}
	return fixes, warnings
}

func cycleAlreadyRepaired(cycle []MemoryRecord, repaired map[string]bool) bool {
	for _, rec := range cycle {
		if repaired[rec.ID] {
			return true
		}
	}
	return false
}

func repairSupersessionCycle(db *sql.DB, cycle []MemoryRecord, now time.Time) (int, []string) {
	keeper := chooseClusterKeeper(cycle)
	fixes := 0
	warnings := []string{}
	for _, rec := range cycle {
		next := ""
		if rec.ID != keeper.ID && !rec.Pinned && !isDurableRecord(rec) {
			next = keeper.ID
		}
		res, err := db.Exec(`UPDATE memory_records SET superseded_by = ?, updated_at = ? WHERE id = ? AND lineage_id=''`, next, now.Unix(), rec.ID)
		if err != nil {
			warnings = append(warnings, "repair supersession cycle "+rec.ID+": "+err.Error())
			continue
		}
		if n, nerr := res.RowsAffected(); nerr == nil && n > 0 {
			fixes += int(n)
		}
	}
	return fixes, warnings
}

func decodeSupersedes(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var out []string
	_ = json.Unmarshal([]byte(raw), &out)
	return normalizeIDs(out)
}
