package memory

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"time"

	"fiatjaf.com/nostr"
	"github.com/google/uuid"
	"metiq/internal/store/state"
)

// Persist only local references to the authority's records, never another
// plaintext copy that would survive a local forget.
type syncSignerChange struct {
	Kind, ID string
	Present  bool
}

type syncSignerWork struct {
	EventID       string `json:"event_id,omitempty"`
	ID, Space     string
	At            time.Time
	Admin, Manual bool
	Changes       []syncSignerChange
	Refs          []GraphWorkRef `json:"refs,omitempty"`
}

func newSyncSignerWork(space MemorySpace, receipt GraphReceipt, actor GraphActor) syncSignerWork {
	w := syncSignerWork{ID: uuid.NewString(), Space: space.key(), At: time.Now().UTC(), Admin: actor.Admin, Manual: actor.ManualOperator}
	for _, c := range receipt.Changed {
		w.Changes = append(w.Changes, syncSignerChange{Kind: c.Kind, ID: c.ID, Present: c.After != nil})
	}
	return w
}

func (w syncSignerWork) inputs(now time.Time) (GraphReceipt, GraphActor) {
	var r GraphReceipt
	for _, c := range w.Changes {
		d := GraphObjectChange{Kind: c.Kind, ID: c.ID}
		if c.Present {
			d.After = &GraphVisibility{}
		}
		r.Changed = append(r.Changed, d)
	}
	return r, GraphActor{Now: now, Admin: w.Admin, ManualOperator: w.Manual}
}

// A remote-key commit records its work without ever waiting on the signer.
func (p *syncPublishing) stageSigner(ctx context.Context, s *jsonGraphSnapshot, receipt GraphReceipt, actor GraphActor, forget syncForget) (bool, error) {
	forget.deferSigning = true
	changed, err := revokePublications(ctx, s, p.codecFor(s), receipt, actor, actor.Now, forget)
	if err != nil || forget.localOnly {
		return changed, err
	}
	if len(receipt.Changed) != 0 && len(forget.records) == 0 {
		w := newSyncSignerWork(p.codec.Space, receipt, actor)
		w.Refs = w.dependencyRefs(s)
		s.SyncSignerWork = append(s.SyncSignerWork, w)
		s.indexSignerWork()
		changed = true
	}
	return changed, nil
}

func readSQLiteSignerWork(ctx context.Context, tx interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, space MemorySpace) ([]syncSignerWork, error) {
	return syncReadRows(ctx, tx, space.key(), `SELECT work_json,refs_json FROM memory_graph_sync_signer WHERE space=? ORDER BY queued_at,id`, func(row graphRow) (w syncSignerWork, err error) {
		var data, refs []byte
		if err = row.Scan(&data, &refs); err == nil {
			err = json.Unmarshal(data, &w)
		}
		if err == nil {
			err = json.Unmarshal(refs, &w.Refs)
		}
		return
	})
}

func writeSQLiteSignerWork(ctx context.Context, tx *sql.Tx, old, next []syncSignerWork) error {
	for _, w := range old {
		if !slices.ContainsFunc(next, func(n syncSignerWork) bool { return n.ID == w.ID }) {
			if _, err := tx.ExecContext(ctx, `DELETE FROM memory_graph_sync_signer WHERE space=? AND id=?`, w.Space, w.ID); err != nil {
				return err
			}
		}
	}
	for _, w := range next {
		if !slices.ContainsFunc(old, func(o syncSignerWork) bool { return o.ID == w.ID }) {
			refs := workRefsJSON(w.Refs)
			w.Refs = nil
			if _, err := tx.ExecContext(ctx, `INSERT INTO memory_graph_sync_signer(space,id,queued_at,work_json,refs_json) VALUES(?,?,?,?,?)`, w.Space, w.ID, w.At.UnixNano(), string(mustSyncJSON(w)), refs); err != nil {
				return err
			}
		}
	}
	return nil
}

// DrainSignerWork handles the oldest runnable item. Until derivation is
// available, only sealed receives can run; unverified heads and sends remain
// in place. Validation and signer calls never hold a store writer.
func (c *MemorySyncCodec) DrainSignerWork(ctx context.Context, profile *state.AgentConfig, canDerive, canPublish func() bool) error {
	p := syncPublishing{codec: c}
	for ctx.Err() == nil {
		var received *nostr.Event
		changed, err := c.signerWrite(ctx, func(s *jsonGraphSnapshot) (bool, error) {
			publish := canPublish()
			if publish {
				if done, err := p.flushDeferredRevocations(ctx, s); done || err != nil {
					return done, err
				}
			}
			for i, work := range s.SyncSignerWork {
				if work.Space != c.Space.key() {
					continue
				}
				if work.EventID != "" {
					index := slices.IndexFunc(s.SyncEvents, func(e SyncStoredEvent) bool { return e.Space == work.Space && e.ID == work.EventID })
					if index < 0 {
						return false, ErrSyncDependency
					}
					e := s.SyncEvents[index]
					if e.State == "sealed" || e.State == "unverified" && canDerive() {
						if e.Event != nil && !fitsSignerDecrypt(e.Event.Content) {
							c.oversize.Store(true)
							continue
						}
						received = e.Event
						return false, nil
					}
					continue
				}
				if publish {
					receipt, actor := work.inputs(time.Now())
					if _, err := p.produce(ctx, s, receipt, actor, syncForget{}); err != nil {
						return false, err
					}
					s.SyncSignerWork = slices.Delete(s.SyncSignerWork, i, i+1)
					return true, nil
				}
			}
			if publish && profile != nil {
				return p.refreshCore(ctx, s, *profile)
			}
			return false, nil
		})
		if errors.Is(err, ErrGraphReadChanged) {
			continue
		}
		if err != nil {
			return err
		}
		if received != nil {
			outcome, err := c.applyRemoteEvent(ctx, *received, time.Now(), true)
			if err != nil {
				return err
			}
			if outcome.Disposition == "sealed" {
				return ErrSyncKeyUnavailable
			}
			if outcome.Disposition == "incomplete" {
				return ErrSyncDependency
			}
			continue
		}
		if !changed {
			return nil
		}
	}
	return ctx.Err()
}

func (c *MemorySyncCodec) signerWrite(ctx context.Context, draft func(*jsonGraphSnapshot) (bool, error)) (bool, error) {
	switch a := c.Objects.(type) {
	case *JSONGraph:
		a.writer.Lock()
		old, writable := a.current.Load(), a.lock != nil
		a.writer.Unlock()
		if old == nil || !writable {
			return false, &GraphUnavailableError{"memory signer work"}
		}
		next := old.copy()
		changed, err := draft(next)
		if !changed || err != nil {
			return false, err
		}
		a.writer.Lock()
		defer a.writer.Unlock()
		if a.current.Load() != old || a.lock == nil {
			return false, ErrGraphReadChanged
		}
		next.Generation++
		return true, a.commit(ctx, next)
	case *SQLiteBackend:
		snapshot := func() (*jsonGraphSnapshot, error) {
			a.mu.Lock()
			defer a.mu.Unlock()
			if a.db == nil || a.authorityLock == nil {
				return nil, &GraphUnavailableError{"memory signer work"}
			}
			tx, err := a.db.BeginTx(ctx, nil)
			if err != nil {
				return nil, err
			}
			defer tx.Rollback()
			return sqliteSyncPublishSnapshot(ctx, a, tx, c.Space)
		}
		old, err := snapshot()
		if err != nil {
			return false, err
		}
		next := old.copy()
		changed, err := draft(next)
		if !changed || err != nil {
			return false, err
		}
		a.mu.Lock()
		defer a.mu.Unlock()
		if a.db == nil || a.authorityLock == nil {
			return false, &GraphUnavailableError{"memory signer work"}
		}
		tx, err := a.db.BeginTx(ctx, nil)
		if err != nil {
			return false, err
		}
		defer tx.Rollback()
		current, err := sqliteSyncPublishSnapshot(ctx, a, tx, c.Space)
		if err != nil {
			return false, err
		}
		if !reflect.DeepEqual(old, current) {
			return false, ErrGraphReadChanged
		}
		if err := writeSyncPublicationDraft(ctx, tx, c.Space, old, next); err != nil {
			return false, err
		}
		return true, tx.Commit()
	default:
		return false, &GraphUnavailableError{"memory signer work"}
	}
}
