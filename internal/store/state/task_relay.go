package state

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"metiq/internal/nostr/events"
)

type taskProjector interface {
	prepareTaskProjection(context.Context, TaskSpec, string, int64) (Event, error)
	publishTaskProjection(context.Context, Event) error
}

type liveTaskSource interface {
	watchTaskDocuments(context.Context, func(context.Context, Event) error, func(error))
}

func nextTaskRevision(prior int) (int, error) {
	if prior == int(^uint(0)>>1) || int64(prior) >= 9007199254740991 {
		return 0, errors.New("task revision exhausted")
	}
	return prior + 1, nil
}

func writeTaskRelayHead(ctx context.Context, tx *sql.Tx, id string, e Event) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO task_relay_head VALUES(?,?,?)
 ON CONFLICT(id) DO UPDATE SET created=excluded.created,event_id=excluded.event_id`, id, e.CreatedAt, e.ID)
	return err
}

// ApplyTaskReplacement takes events validated by the Nostr state source. The
// daemon calls it under the same ledger mutation lock as local task writers.
func (r *DocsRepository) ApplyTaskReplacement(ctx context.Context, e Event) (TaskSpec, bool, error) {
	var doc TaskSpec
	if e.PubKey != r.author || e.Kind != events.KindAppData || tagValue(e.Tags, "t") != "task" || e.ID == "" {
		return doc, false, nil
	}
	d := tagValue(e.Tags, "d")
	id, ok := strings.CutPrefix(d, "metiq:task:")
	if !ok || id == "" {
		return doc, false, nil
	}
	if err := r.migrateTaskDocuments(ctx); err != nil {
		return doc, false, err
	}
	r.tasks.projectionMu.Lock()
	defer r.tasks.projectionMu.Unlock()
	tx, err := r.tasks.db.BeginTx(ctx, nil)
	if err != nil {
		return doc, false, err
	}
	defer tx.Rollback()
	var own bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM task_own_event WHERE event_id=?)`, e.ID).Scan(&own); err != nil {
		return doc, false, err
	}
	if own {
		return doc, false, nil
	}
	var created int64
	var eventID string
	err = tx.QueryRowContext(ctx, `SELECT created,event_id FROM task_relay_head WHERE id=?`, id).Scan(&created, &eventID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return doc, false, err
	}
	if err == nil && (e.CreatedAt < created || (e.CreatedAt == created && e.ID >= eventID)) {
		return doc, false, nil
	}
	if err := decodeEnvelopePayload(e.Content, &doc, r.codec); err != nil {
		return doc, false, err
	}
	if doc.TaskID != id {
		return doc, false, fmt.Errorf("task replacement address mismatch: %s", d)
	}
	if err := doc.Validate(); err != nil {
		return doc, false, err
	}
	doc = doc.Normalize()
	var prior TaskSpec
	if err := r.readTaskDoc(ctx, tx, "task", id, &prior); err != nil && !errors.Is(err, ErrNotFound) {
		return doc, false, err
	}
	// Runs belong to this daemon. A writer sharing the author key can replace
	// the task, but cannot claim or detach local execution via foreign run IDs.
	doc.CurrentRunID, doc.LastRunID = prior.CurrentRunID, prior.LastRunID
	if prior.CurrentRunID != "" || prior.Status == TaskStatusInProgress || prior.Status == TaskStatusVerifying {
		doc.Status, doc.Transitions, doc.Verification = prior.Status, prior.Transitions, prior.Verification
	}

	doc.Revision, err = nextTaskRevision(prior.Revision)
	if err != nil {
		return doc, false, err
	}
	if err := r.writeTaskDoc(ctx, tx, "task", id, doc); err != nil {
		return doc, false, err
	}
	if err := writeTaskRelayHead(ctx, tx, id, e); err != nil {
		return doc, false, err
	}
	// Do not project the previous local revision after importing a replacement.
	if _, err := tx.ExecContext(ctx, `DELETE FROM task_projection WHERE id=?`, id); err != nil {
		return doc, false, err
	}
	if err := tx.Commit(); err != nil {
		return doc, false, err
	}
	r.tasks.cancelTaskProjection(id)
	if r.tasks.committed != nil {
		r.tasks.committed()
	}
	return doc, true, nil
}

// RunTaskRelay starts after the WebSocket emitter is installed and must be
// joined before the authority or its Nostr source is closed.
func (r *DocsRepository) RunTaskRelay(ctx context.Context, apply func(context.Context, Event) error, report func(error)) {
	source, ok := r.store.(liveTaskSource)
	if !ok {
		return
	}
	if err := r.migrateTaskDocuments(ctx); err != nil && ctx.Err() == nil {
		report(err)
	}
	select {
	case <-ctx.Done():
		return
	case <-r.tasks.ready:
	}
	var workers sync.WaitGroup
	if projector, ok := r.store.(taskProjector); ok {
		workers.Go(func() {
			r.tasks.signalProjection()
			for {
				select {
				case <-ctx.Done():
					return
				case <-r.tasks.wake:
					if err := r.drainTaskProjection(ctx, projector); err != nil && ctx.Err() == nil {
						report(err)
					}
				}
			}
		})
	}
	source.watchTaskDocuments(ctx, apply, report)
	// A terminal CLOSED may end every watcher. Keep publishing local commits
	// until shutdown, and report the CLOSED rather than looping on the refusal.
	workers.Wait()
}

func (a *taskAuthority) signalProjection() {
	select {
	case a.wake <- struct{}{}:
	default:
	}
}

func (r *DocsRepository) drainTaskProjection(ctx context.Context, projector taskProjector) error {
	rows, err := r.tasks.db.QueryContext(ctx, `SELECT id FROM task_projection ORDER BY id`)
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	var failures []error
	for _, id := range ids {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := r.projectTask(ctx, projector, id); err != nil {
			failures = append(failures, fmt.Errorf("task projection %q: %w", id, err))
		}
	}
	return errors.Join(failures...)
}

func (r *DocsRepository) projectTask(ctx context.Context, projector taskProjector, id string) error {
	var payload string
	var revision int
	var created int64
	var signed []byte
	err := r.tasks.db.QueryRowContext(ctx, `SELECT revision,created,payload,signed FROM task_projection WHERE id=?`, id).Scan(&revision, &created, &payload, &signed)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var event Event
	sendCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if len(signed) == 0 {
		var task TaskSpec
		if err := decodeEnvelopePayload(payload, &task, r.codec); err != nil {
			return err
		}
		event, err = projector.prepareTaskProjection(sendCtx, task, payload, created)
		if err != nil {
			return err
		}
		present, err := r.rememberTaskProjection(sendCtx, id, revision, event)
		if err != nil || !present {
			return err
		}
	} else if err := json.Unmarshal(signed, &event); err != nil {
		return err
	}

	// The publish reservation orders dispatch against local and relay commits.
	// Superseding commits cancel a reserved send without waiting for relay OK.
	// An EVENT already on the wire cannot be recalled.
	a := r.tasks
	a.projectionMu.Lock()
	var current bool
	err = a.db.QueryRowContext(sendCtx, `SELECT EXISTS(SELECT 1 FROM task_projection WHERE id=? AND revision=?)`, id, revision).Scan(&current)
	if err != nil || !current {
		a.projectionMu.Unlock()
		return err
	}
	a.projectingID, a.cancelProjection = id, cancel
	a.projectionMu.Unlock()
	defer func() {
		a.projectionMu.Lock()
		a.projectingID, a.cancelProjection = "", nil
		a.projectionMu.Unlock()
	}()
	if err := projector.publishTaskProjection(sendCtx, event); err != nil {
		if errors.Is(sendCtx.Err(), context.Canceled) {
			return nil
		}
		return err
	}
	_, err = a.db.ExecContext(ctx, `DELETE FROM task_projection WHERE id=? AND revision=?`, id, revision)
	return err
}

// Requires projectionMu.
func (a *taskAuthority) cancelTaskProjection(id string) {
	if a.projectingID == id && a.cancelProjection != nil {
		a.cancelProjection()
	}
}

// Associate the exact signed event ID with the local DB before EVENT can go
// on the wire. Replays keep this ID, even across process restarts.
func (r *DocsRepository) rememberTaskProjection(ctx context.Context, id string, revision int, event Event) (bool, error) {
	raw, err := json.Marshal(event)
	if err != nil {
		return false, err
	}
	tx, err := r.tasks.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `UPDATE task_projection SET signed=? WHERE id=? AND revision=?`, raw, id, revision)
	if err != nil {
		return false, err
	}
	rows, err := result.RowsAffected()
	if err != nil || rows == 0 {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO task_own_event VALUES(?)`, event.ID); err != nil {
		return false, err
	}
	return true, tx.Commit()
}
