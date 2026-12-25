package state

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"metiq/internal/nostr/events"
)

type taskAuthority struct {
	db               *sql.DB
	migration        sync.Mutex
	migrated         bool
	committed        func()
	ready            chan struct{}
	wake             chan struct{}
	projectionMu     sync.Mutex
	projectingID     string
	cancelProjection context.CancelFunc
}

// OpenTaskAuthority is startup-only and requires the daemon's exclusive state lock.
// The first task/plan operation migrates legacy documents before serving any data.
func (r *DocsRepository) OpenTaskAuthority(ctx context.Context, path string, committed func()) error {
	if r.tasks != nil {
		return errors.New("task authority already open")
	}
	path, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	p := filepath.ToSlash(path)
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	dsn := url.URL{Scheme: "file", Path: p, RawQuery: "_pragma=synchronous(EXTRA)"}
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return err
	}
	db.SetMaxOpenConns(1)
	if err := initTaskAuthority(ctx, db, r.author); err != nil {
		db.Close()
		return err
	}
	r.tasks = &taskAuthority{db: db, committed: committed, ready: make(chan struct{}), wake: make(chan struct{}, 1)}
	return nil
}

func initTaskAuthority(ctx context.Context, db *sql.DB, author string) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS task_authority (id INTEGER PRIMARY KEY CHECK(id=1), author TEXT NOT NULL, migrated INTEGER NOT NULL);
 CREATE TABLE IF NOT EXISTS task_docs (kind TEXT NOT NULL, id TEXT NOT NULL, payload TEXT NOT NULL, PRIMARY KEY(kind,id));
 CREATE TABLE IF NOT EXISTS task_relay_head (id TEXT PRIMARY KEY, created INTEGER NOT NULL, event_id TEXT NOT NULL);
 CREATE TABLE IF NOT EXISTS task_own_event (event_id TEXT PRIMARY KEY);
 CREATE TABLE IF NOT EXISTS task_projection (id TEXT PRIMARY KEY, revision INTEGER NOT NULL, created INTEGER NOT NULL, payload TEXT NOT NULL, signed BLOB);`); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `INSERT OR IGNORE INTO task_authority VALUES (1, ?, 0)`, author); err != nil {
		return err
	}
	var existing string
	if err = tx.QueryRowContext(ctx, `SELECT author FROM task_authority WHERE id=1`).Scan(&existing); err != nil {
		return err
	}
	if existing != author {
		return errors.New("task authority belongs to another Nostr author")
	}
	return tx.Commit()
}

func (r *DocsRepository) CloseTaskAuthority() error { return r.tasks.db.Close() }

type taskBackfiller interface {
	backfillTaskDocuments(context.Context, func(Event)) error
}

// Import only the NIP-01 winner at each address. Never commit a partial
// backfill. Subsequent changes are handled by the live task subscription.
func (r *DocsRepository) migrateTaskDocuments(ctx context.Context) error {
	a := r.tasks
	a.migration.Lock()
	defer a.migration.Unlock()
	if a.migrated {
		return nil
	}
	var done bool
	if err := a.db.QueryRowContext(ctx, `SELECT migrated FROM task_authority WHERE id=1`).Scan(&done); err != nil {
		return err
	}
	if done {
		a.migrated = true
		close(a.ready)
		return nil
	}
	src, ok := r.store.(taskBackfiller)
	if !ok {
		return errors.New("task authority requires an EOSE-capable legacy source")
	}
	byAddress := map[string]Event{}
	backfillCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := src.backfillTaskDocuments(backfillCtx, func(e Event) {
		kind, d := tagValue(e.Tags, "t"), tagValue(e.Tags, "d")
		if e.Kind != events.KindAppData || e.PubKey != r.author || (kind != "task" && kind != "task_run" && kind != "plan") || !strings.HasPrefix(d, "metiq:"+kind+":") {
			return
		}
		prior, ok := byAddress[d]
		if !ok || e.CreatedAt > prior.CreatedAt || (e.CreatedAt == prior.CreatedAt && e.ID < prior.ID) {
			byAddress[d] = e
		}
	}); err != nil {
		return fmt.Errorf("backfill legacy task documents: %w", err)
	}
	if err := backfillCtx.Err(); err != nil {
		return err
	}
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for d, e := range byAddress {
		kind := tagValue(e.Tags, "t")
		id := strings.TrimPrefix(d, "metiq:"+kind+":")
		var doc any
		switch kind {
		case "task":
			var v TaskSpec
			if err := decodeEnvelopePayload(e.Content, &v, r.codec); err != nil {
				return fmt.Errorf("import %s: %w", d, err)
			}
			v = v.Normalize()
			if err := v.Validate(); err != nil {
				return fmt.Errorf("import %s: %w", d, err)
			}
			if id != v.TaskID {
				return fmt.Errorf("legacy task address mismatch: %s", d)
			}
			v.Revision = 1
			if err := writeTaskRelayHead(ctx, tx, id, e); err != nil {
				return err
			}
			doc = v
		case "task_run":
			var v TaskRun
			if err := decodeEnvelopePayload(e.Content, &v, r.codec); err != nil {
				return fmt.Errorf("import %s: %w", d, err)
			}
			if err := v.Validate(); err != nil {
				return fmt.Errorf("import %s: %w", d, err)
			}
			if id != v.RunID {
				return fmt.Errorf("legacy run address mismatch: %s", d)
			}
			doc = v.Normalize()
		case "plan":
			var v PlanSpec
			if err := decodeEnvelopePayload(e.Content, &v, r.codec); err != nil {
				return fmt.Errorf("import %s: %w", d, err)
			}
			if err := v.Validate(); err != nil {
				return fmt.Errorf("import %s: %w", d, err)
			}
			if v.HasCycle() {
				return fmt.Errorf("import %s: plan contains a cycle", d)
			}
			if id != v.PlanID {
				return fmt.Errorf("legacy plan address mismatch: %s", d)
			}
			doc = v.Normalize()
		}
		if err := r.writeTaskDoc(ctx, tx, kind, id, doc); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE task_authority SET migrated=1 WHERE id=1`); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	a.migrated = true
	close(a.ready)
	return nil
}

func (r *DocsRepository) writeTaskDoc(ctx context.Context, tx *sql.Tx, kind, id string, doc any) error {
	payload, err := encodeEnvelopePayload(kind+"_doc", doc, r.codec)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO task_docs VALUES(?,?,?) ON CONFLICT(kind,id) DO UPDATE SET payload=excluded.payload`, kind, id, string(payload))
	return err
}

func (r *DocsRepository) readTaskDoc(ctx context.Context, q sessionQuerier, kind, id string, doc any) error {
	var payload string
	err := q.QueryRowContext(ctx, `SELECT payload FROM task_docs WHERE kind=? AND id=?`, kind, id).Scan(&payload)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	return decodeEnvelopePayload(payload, doc, r.codec)
}

func (r *DocsRepository) getLocalTaskDoc(ctx context.Context, kind, id string, doc any) error {
	if err := r.migrateTaskDocuments(ctx); err != nil {
		return err
	}
	return r.readTaskDoc(ctx, r.tasks.db, kind, id, doc)
}

func listLocalTaskDocs[T any](ctx context.Context, r *DocsRepository, kind string) ([]T, error) {
	if err := r.migrateTaskDocuments(ctx); err != nil {
		return nil, err
	}
	rows, err := r.tasks.db.QueryContext(ctx, `SELECT payload FROM task_docs WHERE kind=?`, kind)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []T{}
	for rows.Next() {
		var payload string
		var doc T
		if err := rows.Scan(&payload); err != nil {
			return nil, err
		}
		if err := decodeEnvelopePayload(payload, &doc, r.codec); err != nil {
			return nil, err
		}
		out = append(out, doc)
	}
	return out, rows.Err()
}

func (r *DocsRepository) taskTransaction(ctx context.Context, change func(*sql.Tx) error) error {
	if err := r.migrateTaskDocuments(ctx); err != nil {
		return err
	}
	tx, err := r.tasks.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := change(tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if r.tasks.committed != nil {
		r.tasks.committed()
	}
	return nil
}

type TaskRevisionConflict struct {
	TaskID            string
	Expected, Current int
}

func (e *TaskRevisionConflict) Error() string {
	return fmt.Sprintf("task %q revision changed: expected %d, current %d", e.TaskID, e.Expected, e.Current)
}

// SaveTaskRevision compares the revision carried by a working snapshot, not a
// timestamp. Create uses expected=0; all replacements require the prior revision.
func (r *DocsRepository) SaveTaskRevision(ctx context.Context, doc TaskSpec, expected int, runs ...TaskRun) (TaskSpec, error) {
	doc = doc.Normalize()
	if err := doc.Validate(); err != nil {
		return TaskSpec{}, err
	}
	r.tasks.projectionMu.Lock()
	defer r.tasks.projectionMu.Unlock()
	err := r.taskTransaction(ctx, func(tx *sql.Tx) error {
		var prior TaskSpec
		err := r.readTaskDoc(ctx, tx, "task", doc.TaskID, &prior)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		if expected != prior.Revision {
			return &TaskRevisionConflict{doc.TaskID, expected, prior.Revision}
		}
		revision, err := nextTaskRevision(prior.Revision)
		if err != nil {
			return err
		}
		for _, run := range runs {
			run = run.Normalize()
			if err := run.Validate(); err != nil {
				return err
			}
			if run.TaskID != doc.TaskID {
				return errors.New("run belongs to another task")
			}
			if err := r.writeTaskDoc(ctx, tx, "task_run", run.RunID, run); err != nil {
				return err
			}
		}
		doc.Revision = revision
		if err := r.writeTaskDoc(ctx, tx, "task", doc.TaskID, doc); err != nil {
			return err
		}
		if _, ok := r.store.(taskProjector); ok {
			_, err = tx.ExecContext(ctx, `INSERT INTO task_projection
    SELECT id, ?, ?, payload, NULL FROM task_docs WHERE kind='task' AND id=?
    ON CONFLICT(id) DO UPDATE SET revision=excluded.revision, created=excluded.created, payload=excluded.payload, signed=NULL`,
				revision, time.Now().Unix(), doc.TaskID)
			return err
		}
		return nil
	})
	if err == nil {
		r.tasks.cancelTaskProjection(doc.TaskID)
		r.tasks.signalProjection()
	}
	return doc, err
}

func (r *DocsRepository) HasTaskAuthority() bool { return r != nil && r.tasks != nil }

// PlanProjection returns only approval records for the stored revision.
type PlanProjection struct {
	Plan      PlanSpec       `json:"plan"`
	Approvals []PlanApproval `json:"approvals"`
}

func (r *DocsRepository) GetPlanProjection(ctx context.Context, id string) (PlanProjection, error) {
	out := PlanProjection{Approvals: []PlanApproval{}}
	if !r.HasTaskAuthority() {
		return out, errors.New("plan authority unavailable")
	}
	if err := r.migrateTaskDocuments(ctx); err != nil {
		return out, err
	}
	tx, err := r.tasks.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	if err = r.readTaskDoc(ctx, tx, "plan", id, &out.Plan); err != nil {
		return out, err
	}
	var records []PlanApproval
	if err = r.readTaskDoc(ctx, tx, "plan_approvals", id, &records); err != nil && !errors.Is(err, ErrNotFound) {
		return out, err
	}
	for _, a := range records {
		if a.Revision == out.Plan.Revision {
			out.Approvals = append(out.Approvals, a)
		}
	}
	return out, tx.Commit()
}

// CommitPlanDecision persists the resulting plan and approval together. It is
// a local planner API, not a gateway action or task-resume side effect.
func (r *DocsRepository) CommitPlanDecision(ctx context.Context, prior, next PlanSpec, approval PlanApproval) error {
	if !r.HasTaskAuthority() {
		return errors.New("plan authority unavailable")
	}
	next = next.Normalize()
	if err := next.Validate(); err != nil {
		return err
	}
	if next.HasCycle() || approval.PlanID != next.PlanID || prior.PlanID != next.PlanID ||
		approval.Revision != prior.Revision || !approval.Decision.Valid() || strings.TrimSpace(approval.Actor) == "" {
		return errors.New("invalid plan decision")
	}
	return r.taskTransaction(ctx, func(tx *sql.Tx) error {
		var current PlanSpec
		if err := r.readTaskDoc(ctx, tx, "plan", prior.PlanID, &current); err != nil {
			return err
		}
		if current.Revision != prior.Revision || current.Status != prior.Status {
			return errors.New("plan no longer matches the reviewed revision and status")
		}
		var records []PlanApproval
		if err := r.readTaskDoc(ctx, tx, "plan_approvals", prior.PlanID, &records); err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		if err := r.writeTaskDoc(ctx, tx, "plan_approvals", next.PlanID, append(records, approval)); err != nil {
			return err
		}
		return r.writeTaskDoc(ctx, tx, "plan", next.PlanID, next)
	})
}
