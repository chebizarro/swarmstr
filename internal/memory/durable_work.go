package memory

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"
)

const durableWorkKey = "mg41:export"

func enqueueDurableWork(s *jsonGraphSnapshot, now time.Time) {
	for i, w := range s.Work {
		if w.Kind == GraphWorkMarkdown && w.Key == durableWorkKey {
			s.Work[i] = newDurableWork(now)
			return
		}
	}
	s.Work = append(s.Work, newDurableWork(now))
}

func newDurableWork(now time.Time) GraphWork {
	return GraphWork{Kind: GraphWorkMarkdown, Key: durableWorkKey, Payload: []byte(`{}`), DueAt: graphTime(now)}
}

// StartDurableGraphWorker is called after explicit recovery ingestion. It
// retries persisted dirty work on startup and on commit notifications. The
// only timers are deadlines from recorded failed attempts, never file polling.
func (h *HybridIndex) StartDurableGraphWorker(ctx context.Context, roots []DurableRootBinding) func() {
	if len(roots) == 0 {
		return func() {}
	}
	roots = slices.Clone(roots)
	var wake <-chan struct{}
	var seed func(context.Context) error
	var drain func(context.Context, time.Time) (time.Time, error)
	switch a := h.authority.(type) {
	case *SQLiteBackend:
		a.maintenanceWakeup.channel()
		wake = a.maintenanceWakeup.markdown
		seed = a.seedDurableWork
		drain = func(ctx context.Context, now time.Time) (time.Time, error) {
			return a.drainDurableWork(ctx, roots, now)
		}
	case *JSONGraph:
		wake = a.markdownWake.Events()
		a.writer.Lock()
		a.durableWorkEnabled = true
		a.writer.Unlock()
		seed = func(ctx context.Context) error {
			return a.editProjectionWork(ctx, func(s *jsonGraphSnapshot) bool {
				for _, w := range s.Work {
					if isDurableWork(w) {
						return false
					}
				}
				enqueueDurableWork(s, time.Now())
				return true
			})
		}
		drain = func(ctx context.Context, now time.Time) (time.Time, error) {
			return a.drainDurableWork(ctx, roots, now)
		}
	default:
		return func() {}
	}
	if h.Index != nil {
		project := drain
		drain = func(ctx context.Context, now time.Time) (time.Time, error) {
			h.Index.sourceMu.RLock()
			defer h.Index.sourceMu.RUnlock()
			return project(ctx, now)
		}
	}
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); runProjectionWorker(ctx, wake, seed, drain) }()
	return func() { cancel(); <-done }
}

// UseBoundDurableMemory switches daemon writers to the authority's bound
// projection instead of letting compatibility tool paths pick a directory.
func (h *HybridIndex) UseBoundDurableMemory() {
	if h.authority == nil {
		return
	}
	h.boundDurableMemory = true
	if b, ok := h.authority.(*SQLiteBackend); ok {
		b.boundDurableMemory = true
	}
}

func isDurableWork(w GraphWork) bool { return w.Kind == GraphWorkMarkdown && w.Key == durableWorkKey }

func exportDurableRoots(ctx context.Context, roots []DurableRootBinding, s *jsonGraphSnapshot) error {
	var result error
	for _, b := range roots {
		r, err := exportDurableGraph(ctx, b, s)
		if r.Omitted != 0 {
			log.Printf("memory: durable export root=%q omitted=%d", b.RootDir, r.Omitted)
		}
		if err != nil {
			result = errors.Join(result, fmt.Errorf("durable export %s: %w", b.RootDir, err))
		}
	}
	return result
}

func (g *JSONGraph) drainDurableWork(ctx context.Context, roots []DurableRootBinding, now time.Time) (next time.Time, err error) {
	err = g.editProjectionWork(ctx, func(s *jsonGraphSnapshot) bool {
		for i, w := range s.Work {
			if !isDurableWork(w) {
				continue
			}
			if w.DueAt.After(now) {
				next = w.DueAt
				return false
			}
			if e := exportDurableRoots(ctx, roots, s); e != nil {
				log.Print(e)
				w = retryProjection(w, now)
				w.LastError = "durable export failed"
				s.Work[i] = w
				next = w.DueAt
			} else {
				s.Work = slices.Delete(s.Work, i, i+1)
			}
			return true
		}
		return false
	})
	return next, err
}

const sqliteDurableJob = `kind='markdown' AND work_key='` + durableWorkKey + `'`
const sqliteEnqueueDurable = `INSERT INTO memory_graph_work(kind,work_key,payload_json,due_at) VALUES ('markdown','` + durableWorkKey + `','{}',unixepoch()*1000) ON CONFLICT(kind,work_key) DO UPDATE SET due_at=excluded.due_at,attempts=0,last_error=NULL`

func (b *SQLiteBackend) seedDurableWork(ctx context.Context) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Triggers use the same committing transaction as legacy SQL producers,
	// pin-only updates, maintenance and erasure. The job carries no payload.
	for _, table := range []string{"memory_records", "memory_lineages", "memory_graph_links", "memory_graph_link_revisions", "memory_graph_entities", "memory_graph_mentions", "memory_graph_assignments", "memory_graph_decisions", "memory_graph_evidence", "memory_graph_denials", "memory_graph_scoped_denials", "forgotten_sessions"} {
		for _, verb := range []string{"INSERT", "UPDATE", "DELETE"} {
			stmt := `CREATE TRIGGER IF NOT EXISTS mg41_` + table + `_` + strings.ToLower(verb) + ` AFTER ` + verb + ` ON ` + table + ` BEGIN ` + sqliteEnqueueDurable + `; END`
			if _, err = tx.ExecContext(ctx, stmt); err != nil {
				return err
			}
		}
	}
	if _, err = tx.ExecContext(ctx, `INSERT OR IGNORE INTO memory_graph_work(kind,work_key,payload_json,due_at) VALUES ('markdown',?,'{}',unixepoch()*1000)`, durableWorkKey); err != nil {
		return err
	}
	return tx.Commit()
}

func (b *SQLiteBackend) drainDurableWork(ctx context.Context, roots []DurableRootBinding, now time.Time) (time.Time, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		return time.Time{}, err
	}
	defer tx.Rollback()
	var w GraphWork
	var due int64
	err = tx.QueryRowContext(ctx, `SELECT attempts,due_at FROM memory_graph_work WHERE `+sqliteDurableJob).Scan(&w.Attempts, &due)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, err
	}
	if t := time.UnixMilli(due); t.After(now) {
		return t, nil
	}
	s, err := b.durableSnapshot(ctx, tx)
	if err != nil {
		return time.Time{}, err
	}
	var next time.Time
	if e := exportDurableRoots(ctx, roots, s); e != nil {
		log.Print(e)
		w = retryProjection(w, now)
		next = w.DueAt
		_, err = tx.ExecContext(ctx, `UPDATE memory_graph_work SET attempts=?,due_at=?,last_error='durable export failed' WHERE `+sqliteDurableJob, w.Attempts, next.UnixMilli())
	} else {
		_, err = tx.ExecContext(ctx, `DELETE FROM memory_graph_work WHERE `+sqliteDurableJob)
	}
	if err != nil {
		return time.Time{}, err
	}
	return next, tx.Commit()
}
