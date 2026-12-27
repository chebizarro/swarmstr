package memory

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"strings"
	"time"
)

var errEnrichmentSuperseded = errors.New("enrichment work replaced")

const enrichmentSQLTrusted = `r.scope IN ('user','agent','project','team') AND instr(r.partition_key,'mg1:["'||r.scope||'",')=1
 AND r.origin_class IN ('owner','agent') AND r.session_kind='interactive'
 AND r.external_tool_taint=0 AND r.network_taint=0 AND r.recalled_content=0 AND r.deleted_at IS NULL
 AND trim(r.text)<>'' AND COALESCE(r.source_kind,'')<>'memory_sync' AND COALESCE(r.source_nostr_event_id,'')=''`
const enrichmentSQLHeads = ` FROM memory_records r JOIN memory_lineages l
 ON l.id=r.lineage_id AND l.head_record_id=r.id AND l.partition_key=r.partition_key
 WHERE l.retired_at IS NULL AND ` + enrichmentSQLTrusted
const enrichmentSQLAdmitted = ` AND (COALESCE(r.valid_from,0)<=unixepoch(?1))
 AND (COALESCE(r.valid_until,0)=0 OR r.valid_until>unixepoch(?1))
 AND NOT EXISTS(SELECT 1 FROM memory_graph_denials d WHERE (d.kind='record' AND d.id=r.id) OR (d.kind='lineage' AND d.id=l.id))
 AND NOT EXISTS(SELECT 1 FROM memory_graph_scoped_denials d WHERE d.partition_key=r.partition_key AND
 ((d.kind='record' AND d.id=r.id) OR (d.kind='lineage' AND d.id=l.id) OR (d.kind='session' AND d.id=r.source_session_id)))
 AND NOT ` + memoryRecordForgottenHistorySQL

// SQL producers share this boundary, including reflection, import and remote
// head replacement. A new lineage can name its head before the record INSERT;
// a replacement can insert the record before advancing the head.
func (b *SQLiteBackend) seedEnrichment(ctx context.Context) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS memory_graph_work_enrichment_newest
 ON memory_graph_work(json_extract(payload_json,'$.updated') DESC,work_key,due_at)
 WHERE kind='enrichment' AND COALESCE(json_extract(payload_json,'$.status'),'')=''`); err != nil {
		return err
	}
	if err := installSQLiteEnrichmentTriggers(ctx, tx); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, sqliteEnrichmentEnqueue+enrichmentSQLHeads+sqliteEnrichmentReplace); err != nil {
		return err
	}
	return tx.Commit()
}

func (b *SQLiteBackend) enrichmentWakeup() <-chan struct{} {
	b.maintenanceWakeup.channel()
	return b.maintenanceWakeup.enrichment
}
func (b *SQLiteBackend) nextEnrichment(ctx context.Context, now time.Time) (GraphWork, time.Time, error) {
	const pending = ` FROM memory_graph_work WHERE kind='enrichment' AND COALESCE(json_extract(payload_json,'$.status'),'')=''`
	var w GraphWork
	var payload string
	var due int64
	err := b.db.QueryRowContext(ctx, `SELECT work_key,payload_json,due_at,COALESCE(last_error,'')`+pending+
		` AND due_at<=? ORDER BY json_extract(payload_json,'$.updated') DESC,work_key LIMIT 1`, now.UnixMilli()).Scan(&w.Key, &payload, &due, &w.LastError)
	if err == nil {
		w.Kind = GraphWorkEnrichment
		w.Payload = []byte(payload)
		w.DueAt = time.UnixMilli(due)
		return w, time.Time{}, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return w, time.Time{}, err
	}
	var next sql.NullInt64
	err = b.db.QueryRowContext(ctx, `SELECT MIN(due_at)`+pending).Scan(&next)
	if next.Valid {
		return w, time.UnixMilli(next.Int64), err
	}
	return w, time.Time{}, err
}

func (b *SQLiteBackend) enrichmentInput(ctx context.Context, id string, now time.Time, targetIDs ...string) (enrichmentInput, error) {
	tx, err := b.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return enrichmentInput{}, err
	}
	defer tx.Rollback()
	return b.sqliteEnrichmentInput(ctx, tx, id, now, targetIDs...)
}
func (b *SQLiteBackend) sqliteEnrichmentInput(ctx context.Context, tx *sql.Tx, id string, now time.Time, targetIDs ...string) (enrichmentInput, error) {
	var i enrichmentInput
	rows, err := tx.QueryContext(ctx, memoryRecordSelectSQL("")+enrichmentSQLHeads+enrichmentSQLAdmitted+` AND r.id=?2`, now.UTC().Format(time.RFC3339), id)
	if err != nil {
		return i, err
	}
	records, _ := b.scanMemoryRecordRows(rows)
	err = errors.Join(rows.Err(), rows.Close())
	if err != nil {
		return i, err
	}
	if len(records) != 1 || !enrichmentEligible(records[0], now) {
		return i, ErrGraphNotFound
	}
	i.source = records[0]
	query := memoryRecordSelectSQL("") + enrichmentSQLHeads + enrichmentSQLAdmitted + ` AND r.partition_key=?2 AND r.id<>?3`
	args := []any{now.UTC().Format(time.RFC3339), i.source.PartitionKey, id}
	if len(targetIDs) > 0 {
		query += ` AND r.id IN (` + strings.TrimSuffix(strings.Repeat("?,", len(targetIDs)), ",") + `)`
		for _, id := range targetIDs {
			args = append(args, id)
		}
	}
	rows, err = tx.QueryContext(ctx, query+` ORDER BY r.updated_at DESC,r.id LIMIT 12`, args...)
	if err != nil {
		return i, err
	}
	i.records, _ = b.scanMemoryRecordRows(rows)
	if err = errors.Join(rows.Err(), rows.Close()); err != nil {
		return i, err
	}
	// Read only literal labels supported by admitted current versions.
	joins := ` JOIN memory_graph_mentions m ON m.record_id=r.id
 JOIN memory_graph_assignments a ON a.revision_id=m.head_assignment_id
 JOIN memory_graph_entities e ON e.id=a.entity_id AND e.partition_key=r.partition_key AND e.kind=m.kind`
	from, where, _ := strings.Cut(enrichmentSQLHeads, " WHERE ")
	rows, err = tx.QueryContext(ctx, `SELECT e.id,r.id,m.id,m.label,substr(r.text,1,160),m.kind`+from+joins+` WHERE `+where+enrichmentSQLAdmitted+
		` AND r.partition_key=?2 ORDER BY e.id,r.id,m.id`, now.UTC().Format(time.RFC3339), i.source.PartitionKey)
	if err != nil {
		return i, err
	}
	defer rows.Close()
	for rows.Next() {
		var a enrichmentAlias
		if err := rows.Scan(&a.EntityID, &a.RecordID, &a.MentionID, &a.Label, &a.Snippet, &a.Kind); err != nil {
			return i, err
		}
		a.Snippet = clipEnrichmentText(a.Snippet, 160)
		i.aliases = append(i.aliases, a)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return i, err
	}
	if len(i.aliases) > 0 {
		i.vectors, err = sqliteEnrichmentVectors(ctx, tx, i.source, i.aliases)
	}
	return i, err
}

// Compare already-stored vectors of authorized evidence only. Embedding a
// source here would add another external disclosure and break the call cap.
func sqliteEnrichmentVectors(ctx context.Context, tx *sql.Tx, source MemoryRecord, aliases []enrichmentAlias) (map[string]float64, error) {
	if source.EmbeddingModel == "" || source.EmbeddingVersion == "" {
		return nil, nil
	}
	var raw string
	err := tx.QueryRowContext(ctx, `SELECT embedding FROM memory_embeddings WHERE record_id=? AND embedding_model=? AND embedding_version=?`,
		source.ID, source.EmbeddingModel, source.EmbeddingVersion).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var vec []float32
	if json.Unmarshal([]byte(raw), &vec) != nil || len(vec) == 0 {
		return nil, nil
	}
	authorized := map[string]bool{}
	for _, a := range aliases {
		authorized[a.RecordID] = true
	}
	rows, err := tx.QueryContext(ctx, `SELECT e.record_id,e.embedding FROM memory_embeddings e JOIN memory_records r ON r.id=e.record_id
 WHERE r.partition_key=? AND e.embedding_model=? AND e.embedding_version=?`, source.PartitionKey, source.EmbeddingModel, source.EmbeddingVersion)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]float64{}
	for rows.Next() {
		var id, body string
		if err := rows.Scan(&id, &body); err != nil {
			return nil, err
		}
		if !authorized[id] {
			continue
		}
		var v []float32
		if json.Unmarshal([]byte(body), &v) == nil && len(v) == len(vec) {
			if score := cosineSimilarityRaw(vec, v); score >= .5 {
				out[id] = score
			}
		}
	}
	return out, rows.Err()
}

func verifyEnrichmentCommit(c *enrichmentCommit, fresh enrichmentInput) error {
	if c.input.source.ID != fresh.source.ID || c.input.source.Text != fresh.source.Text ||
		c.input.source.PartitionKey != fresh.source.PartitionKey {
		return ErrGraphNotFound
	}
	for _, change := range c.changes {
		switch v := change.(type) {
		case PutGraphLink:
			for _, ev := range v.Revision.Provenance.Evidence {
				if ev.RecordID == fresh.source.ID {
					continue
				}
				if !slices.ContainsFunc(fresh.records, func(r MemoryRecord) bool { return r.ID == ev.RecordID }) {
					return ErrGraphNotFound
				}
			}
		case PutGraphMentions:
			label := graphNormalizeLabel(v.Mentions[0].Label)
			kind := v.Mentions[0].Kind
			a := v.Assignments[0]
			if a.EntityID == "" {
				continue
			}
			for _, support := range fresh.aliases {
				if support.Kind != kind || graphNormalizeLabel(support.Label) != label {
					continue
				}
				if v.Entity != nil || (!slices.Contains(c.input.aliases, support) && support.EntityID != a.EntityID) {
					return ErrGraphNotFound
				}
			}
			for _, ev := range a.Provenance.Evidence {
				if ev.RecordID == fresh.source.ID {
					continue
				}
				if !slices.ContainsFunc(fresh.aliases, func(x enrichmentAlias) bool {
					return x.EntityID == a.EntityID && x.RecordID == ev.RecordID && x.Kind == kind && slices.Contains(c.input.aliases, x)
				}) {
					return ErrGraphNotFound
				}
			}
		}
	}
	return nil
}

func (b *SQLiteBackend) updateEnrichment(ctx context.Context, old GraphWork, next *GraphWork, c *enrichmentCommit) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	const match = ` WHERE kind='enrichment' AND work_key=?1 AND payload_json=?2 AND due_at=?3 AND COALESCE(last_error,'')=?4`
	args := []any{old.Key, string(old.Payload), old.DueAt.UnixMilli(), old.LastError}
	var write sql.Result
	if next == nil {
		write, err = tx.ExecContext(ctx, `DELETE FROM memory_graph_work`+match, args...)
	} else {
		write, err = tx.ExecContext(ctx, `UPDATE memory_graph_work SET payload_json=?5,due_at=?6,last_error=NULLIF(?7,'')`+match,
			append(args, string(next.Payload), next.DueAt.UnixMilli(), next.LastError)...)
	}
	if err != nil {
		return err
	}
	n, err := write.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return errEnrichmentSuperseded
	}
	if c == nil {
		return tx.Commit()
	}
	i, err := b.sqliteEnrichmentInput(ctx, tx, c.input.source.ID, c.now, c.targets...)
	if err != nil {
		if c.checkDispatch != nil && errors.Is(err, ErrGraphNotFound) {
			return errEnrichmentSuperseded
		}
		return err
	}
	if c.checkDispatch != nil {
		if !c.checkDispatch(i) {
			return errEnrichmentSuperseded
		}
		return tx.Commit()
	}
	if err = verifyEnrichmentCommit(c, i); err != nil {
		return err
	}
	e := sqliteGraphExecutor{ctx: ctx, tx: tx, backend: b, actor: GraphActor{ID: enrichmentActor, PartitionKey: i.source.PartitionKey, Now: c.now}}
	for _, raw := range c.changes {
		change, err := normalizeGraphChange(raw, e.actor)
		if err != nil {
			return err
		}
		if err = e.apply(change, nil); err != nil {
			return err
		}
	}
	if err = e.commit(); err != nil {
		return err
	}
	b.clearCacheLocked()
	b.maintenanceWakeup.Notify()
	return nil
}

func (b *SQLiteBackend) retryInvalidEnrichment(ctx context.Context, version string, now time.Time) (bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	res, err := b.db.ExecContext(ctx, `UPDATE memory_graph_work SET payload_json=json_remove(
 CASE WHEN json_type(payload_json,'$.extract') IS NULL THEN json_remove(payload_json,'$.extraction_attempts')
 WHEN json_type(payload_json,'$.resolve') IS NULL THEN json_remove(payload_json,'$.resolution_attempts') ELSE payload_json END,'$.status'),
 due_at=?2,last_error=NULL
 WHERE kind='enrichment' AND json_extract(payload_json,'$.status')='invalid' AND json_extract(payload_json,'$.version')=?1
 AND EXISTS(SELECT 1 FROM memory_lineages l WHERE l.id=work_key AND l.head_record_id=?1 AND l.retired_at IS NULL)`, version, now.UnixMilli())
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if n > 0 {
		b.maintenanceWakeup.Notify()
	}
	return n > 0, err
}

func jsonEnrichmentRecord(s *jsonGraphSnapshot, id string, now time.Time) (MemoryRecord, bool) {
	r, ok := s.Records[id]
	l := s.Lineages[r.LineageID]
	if !ok || !enrichmentEligible(r, now) || l.HeadRecordID != id || l.PartitionKey != r.PartitionKey || l.RetiredAt != nil ||
		s.forgotten[r.Source.SessionID] || s.denials[[2]string{"record", id}] || s.denials[[2]string{"lineage", l.ID}] ||
		s.scopedDenied[[3]string{r.PartitionKey, "record", id}] || s.scopedDenied[[3]string{r.PartitionKey, "lineage", l.ID}] || s.scopedDenied[[3]string{r.PartitionKey, "session", r.Source.SessionID}] {
		return MemoryRecord{}, false
	}
	return r, true
}

func enqueueJSONEnrichment(before, after *jsonGraphSnapshot) bool {
	changed := false
	present := make(map[string]bool)
	after.Work = slices.DeleteFunc(after.Work, func(w GraphWork) bool {
		if w.Kind != GraphWorkEnrichment {
			return false
		}
		j, err := decodeEnrichmentJob(w)
		l := after.Lineages[w.Key]
		stale := err != nil || l.HeadRecordID != j.Version || l.RetiredAt != nil
		changed = changed || stale
		if !stale && before == nil {
			present[w.Key] = true
		}
		return stale
	})
	for id, l := range after.Lineages {
		if l.HeadRecordID == "" || l.RetiredAt != nil {
			continue
		}
		if before != nil && before.Lineages[id].HeadRecordID == l.HeadRecordID {
			continue
		}
		if before == nil && present[id] {
			continue
		}
		r := after.Records[l.HeadRecordID]
		if enrichmentProvenanceEligible(r) && r.DeletedAt == nil {
			due := time.UnixMilli(1)
			if r.ValidFrom.After(due) {
				due = r.ValidFrom
			}
			after.Work = append(after.Work, newEnrichmentJob(r, due))
			changed = true
		}
	}
	return changed
}
func (g *JSONGraph) enrichmentWakeup() <-chan struct{} { return g.enrichmentWake.Events() }
func (g *JSONGraph) seedEnrichment(ctx context.Context) error {
	return g.editProjectionWork(ctx, func(s *jsonGraphSnapshot) bool {
		g.enrichmentEnabled = true
		return enqueueJSONEnrichment(nil, s)
	})
}
func (g *JSONGraph) nextEnrichment(ctx context.Context, now time.Time) (GraphWork, time.Time, error) {
	var best GraphWork
	var bestAt int64
	var next time.Time
	s := g.current.Load()
	if s == nil {
		return best, next, ErrGraphNotFound
	}
	for _, w := range s.Work {
		if w.Kind != GraphWorkEnrichment {
			continue
		}
		j, err := decodeEnrichmentJob(w)
		if err != nil {
			return best, next, err
		}
		if j.Status != enrichPending {
			continue
		}
		if w.DueAt.After(now) {
			if next.IsZero() || w.DueAt.Before(next) {
				next = w.DueAt
			}
			continue
		}
		if best.Key == "" || j.Updated > bestAt || j.Updated == bestAt && w.Key < best.Key {
			best = w
			bestAt = j.Updated
		}
	}
	return best, next, ctx.Err()
}

func (g *JSONGraph) enrichmentInput(ctx context.Context, id string, now time.Time, targetIDs ...string) (enrichmentInput, error) {
	if err := ctx.Err(); err != nil {
		return enrichmentInput{}, err
	}
	return jsonBuildEnrichmentInput(g.current.Load(), id, now, targetIDs...)
}
func jsonBuildEnrichmentInput(s *jsonGraphSnapshot, id string, now time.Time, targetIDs ...string) (enrichmentInput, error) {
	var i enrichmentInput
	if s == nil {
		return i, ErrGraphNotFound
	}
	var ok bool
	if i.source, ok = jsonEnrichmentRecord(s, id, now); !ok {
		return i, ErrGraphNotFound
	}
	for _, key := range s.recentLineageIDs {
		l := s.Lineages[key]
		if l.PartitionKey != i.source.PartitionKey || l.HeadRecordID == id || len(targetIDs) > 0 && !slices.Contains(targetIDs, l.HeadRecordID) {
			continue
		}
		if r, ok := jsonEnrichmentRecord(s, l.HeadRecordID, now); ok {
			i.records = append(i.records, r)
			if len(i.records) == 12 {
				break
			}
		}
	}
	for _, m := range s.Mentions {
		a := s.Assignments[m.HeadAssignmentID]
		if a.EntityID == "" {
			continue
		}
		e := s.Entities[a.EntityID]
		if e.PartitionKey != i.source.PartitionKey || e.Kind != m.Kind {
			continue
		}
		r, ok := jsonEnrichmentRecord(s, m.RecordID, now)
		if ok && r.PartitionKey == i.source.PartitionKey {
			i.aliases = append(i.aliases, enrichmentAlias{e.ID, r.ID, m.ID, m.Label, clipEnrichmentText(r.Text, 160), m.Kind})
		}
	}
	return i, nil
}
func (g *JSONGraph) updateEnrichment(ctx context.Context, old GraphWork, next *GraphWork, c *enrichmentCommit) error {
	g.writer.Lock()
	defer g.writer.Unlock()
	s := g.current.Load()
	if s == nil || g.lock == nil {
		return ErrGraphNotFound
	}
	n, ok := s.workKeys[[2]string{string(GraphWorkEnrichment), old.Key}]
	if !ok {
		return errEnrichmentSuperseded
	}
	w := s.Work[n]
	if !bytes.Equal(w.Payload, old.Payload) || !w.DueAt.Equal(old.DueAt) || w.LastError != old.LastError {
		return errEnrichmentSuperseded
	}
	e := jsonGraphExecutor{ctx: ctx, path: g.path, s: s.copy()}
	if c != nil {
		i, err := jsonBuildEnrichmentInput(s, c.input.source.ID, c.now, c.targets...)
		if err != nil {
			if c.checkDispatch != nil && errors.Is(err, ErrGraphNotFound) {
				return errEnrichmentSuperseded
			}
			return err
		}
		if c.checkDispatch != nil {
			if !c.checkDispatch(i) {
				return errEnrichmentSuperseded
			}
		} else if err = verifyEnrichmentCommit(c, i); err != nil {
			return err
		}
		e.actor = GraphActor{ID: enrichmentActor, PartitionKey: i.source.PartitionKey, Now: c.now}
		for _, raw := range c.changes {
			change, err := normalizeGraphChange(raw, e.actor)
			if err != nil {
				return err
			}
			if err = e.apply(change, nil); err != nil {
				return err
			}
		}
	}
	if next == nil {
		e.s.Work = slices.Delete(e.s.Work, n, n+1)
	} else {
		e.s.Work[n] = *next
	}
	if e.s.Generation == math.MaxUint64 {
		return errors.New("JSON graph generation exhausted")
	}
	e.s.Generation++
	return g.commit(ctx, e.s, e.receipt)
}
func (g *JSONGraph) retryInvalidEnrichment(ctx context.Context, version string, now time.Time) (bool, error) {
	var changed bool
	err := g.editProjectionWork(ctx, func(s *jsonGraphSnapshot) bool {
		r, ok := jsonEnrichmentRecord(s, version, now)
		if !ok {
			return false
		}
		n, ok := s.workKeys[[2]string{string(GraphWorkEnrichment), r.LineageID}]
		if !ok {
			return false
		}
		w := s.Work[n]
		j, err := decodeEnrichmentJob(w)
		if err != nil || j.Version != version || j.Status != enrichInvalid {
			return false
		}
		j.Status = enrichPending
		if j.Extract == nil {
			j.ExtractionAttempts = 0
		} else {
			j.ResolutionAttempts = 0
		}
		w.DueAt, w.LastError = graphTime(now), ""
		s.Work[n] = withEnrichmentJob(w, j)
		changed = true
		return true
	})
	return changed, err
}

const sqliteEnrichmentEnqueue = `INSERT INTO memory_graph_work(kind,work_key,payload_json,due_at,refs_json)
 SELECT 'enrichment',l.id,json_object('version',r.id,'updated',r.updated_at*1000),MAX(1,COALESCE(r.valid_from,0)*1000),json_array(json_object('kind','lineage','id',l.id),json_object('kind','record','id',r.id))`
const sqliteEnrichmentReplace = ` ON CONFLICT(kind,work_key) DO UPDATE SET payload_json=excluded.payload_json,refs_json=excluded.refs_json,due_at=excluded.due_at,attempts=0,last_error=NULL
 WHERE json_extract(memory_graph_work.payload_json,'$.version')<>json_extract(excluded.payload_json,'$.version')`

func installSQLiteEnrichmentTriggers(ctx context.Context, tx *sql.Tx) error {
	for _, trigger := range []struct {
		name, op, filter string
		reset            bool
	}{
		{"mg51_record_insert", "INSERT ON memory_records", "r.id=NEW.id", false},
		{"mg51_head_insert", "INSERT ON memory_lineages", "l.id=NEW.id", false},
		{"mg51_head_update", "UPDATE OF head_record_id ON memory_lineages WHEN NEW.head_record_id IS NOT OLD.head_record_id", "l.id=NEW.id", true},
	} {
		reset := ""
		if trigger.reset {
			reset = `DELETE FROM memory_graph_work WHERE kind='enrichment' AND work_key=NEW.id; `
		}
		if _, err := tx.ExecContext(ctx, `CREATE TRIGGER IF NOT EXISTS `+trigger.name+` AFTER `+trigger.op+` BEGIN `+
			reset+sqliteEnrichmentEnqueue+enrichmentSQLHeads+` AND `+trigger.filter+sqliteEnrichmentReplace+`; END`); err != nil {
			return err
		}
	}
	return nil
}
