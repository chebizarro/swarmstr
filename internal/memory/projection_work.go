package memory

import (
	"context"
	"errors"
	"log"
	"math"
	"os"
	"strings"
	"time"
)

const projectionVersionPrefix = "mg23:version:"
const projectionRetirePrefix = "mg23:retire:"
const projectionLegacyQdrant = "mg23:qdrant-legacy"

func projectionRecordKey(id string, retired bool) string {
	if retired {
		return projectionRetirePrefix + id
	}
	return projectionVersionPrefix + id
}

func (s *jsonGraphSnapshot) enqueueProjection(key string, now time.Time) {
	index := [2]string{string(GraphWorkProjection), key}
	if _, exists := s.workKeys[index]; exists {
		return
	}
	w := GraphWork{Kind: GraphWorkProjection, Key: key, DueAt: graphTime(now), Payload: []byte(`{}`)}
	if isMemoryProjectionWork(w) {
		w.Refs = []GraphWorkRef{{"record", projectionWorkID(key)}}
	}
	s.appendWork(w)
}

// StartProjectionWorker is owned by the daemon. Stop and join it before
// closing either the authority or backend. Work is in the authority, not in
// the coalescing wakeup channel, so shutdown cannot lose a committed change.
func (h *HybridIndex) StartProjectionWorker(ctx context.Context) func() {
	var wake <-chan struct{}
	var seed func(context.Context) error
	var drain func(context.Context, time.Time) (time.Time, error)
	switch a := h.authority.(type) {
	case *JSONGraph:
		wake = a.projectionWake.Events()
		seed = func(ctx context.Context) error { return h.seedProjectionWork(ctx, a) }
		drain = func(ctx context.Context, now time.Time) (time.Time, error) { return h.drainProjectionWork(ctx, a, now) }
	case *SQLiteBackend:
		a.maintenanceWakeup.channel()
		wake = a.maintenanceWakeup.projection
		seed = func(ctx context.Context) error { return h.seedSQLiteProjectionWork(ctx, a) }
		drain = func(ctx context.Context, now time.Time) (time.Time, error) {
			return h.drainSQLiteProjectionWork(ctx, a, now)
		}
	default:
		return func() {}
	}
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		runProjectionWorker(ctx, wake, seed, drain)
	}()
	return func() { cancel(); <-done }
}

func (g *JSONGraph) editProjectionWork(ctx context.Context, edit func(*jsonGraphSnapshot) bool) error {
	g.writer.Lock()
	defer g.writer.Unlock()
	s := g.current.Load()
	if s == nil || g.lock == nil {
		return os.ErrClosed
	}
	next := s.copy()
	if !edit(next) {
		return nil
	}
	if next.Generation == math.MaxUint64 {
		return errors.New("JSON graph generation exhausted")
	}
	next.Generation++
	return g.commit(ctx, next)
}

func (h *HybridIndex) seedProjectionWork(ctx context.Context, g *JSONGraph) error {
	stale := h.Index.projectionIDs()
	return g.editProjectionWork(ctx, func(s *jsonGraphSnapshot) bool {
		before := len(s.Work)
		now := time.Now()
		for id := range s.Records {
			s.enqueueProjection(projectionRecordKey(id, false), now)
		}
		for _, id := range stale {
			if _, ok := s.Records[id]; !ok {
				s.enqueueProjection(projectionRecordKey(id, true), now)
			}
		}
		if _, ok := h.backend.(*QdrantBackend); ok {
			s.enqueueProjection(projectionLegacyQdrant, now)
		}
		return len(s.Work) != before
	})
}

func isMemoryProjectionWork(w GraphWork) bool {
	return w.Kind == GraphWorkProjection && (w.Key == projectionLegacyQdrant ||
		strings.HasPrefix(w.Key, projectionVersionPrefix) || strings.HasPrefix(w.Key, projectionRetirePrefix))
}

func runProjectionWorker(ctx context.Context, wake <-chan struct{}, seed func(context.Context) error, drain func(context.Context, time.Time) (time.Time, error)) {
	seeded := false
	for ctx.Err() == nil {
		if !seeded {
			if err := seed(ctx); err != nil {
				if ctx.Err() == nil {
					log.Printf("memory: seed projection work: %v", err)
				}
				if !waitProjection(ctx, nil, time.Second) {
					return
				}
				continue
			}
			seeded = true
		}
		next, err := drain(ctx, time.Now())
		if err != nil {
			if ctx.Err() == nil {
				log.Printf("memory: commit projection outcomes: %v", err)
			}
			next = time.Now().Add(time.Second)
		}
		if next.IsZero() {
			if !waitProjection(ctx, wake, 0) {
				return
			}
		} else if delay := time.Until(next); delay > 0 {
			if !waitProjection(ctx, wake, delay) {
				return
			}
		}
	}
}

func waitProjection(ctx context.Context, wake <-chan struct{}, delay time.Duration) bool {
	var due <-chan time.Time
	if delay > 0 {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		due = timer.C
	}
	select {
	case <-ctx.Done():
		return false
	case <-wake:
		return true
	case <-due:
		return true
	}
}

// One bounded batch; returns the earliest remaining deadline, or zero when
// idle. The worker parks until a commit or a pending job's retry deadline.
func (h *HybridIndex) drainProjectionWork(ctx context.Context, g *JSONGraph, now time.Time) (time.Time, error) {
	s := g.current.Load()
	if s == nil {
		return time.Time{}, os.ErrClosed
	}
	outcomes := make(map[string]error)
	for _, w := range s.Work {
		if len(outcomes) == 16 {
			break
		}
		if !isMemoryProjectionWork(w) || w.DueAt.After(now) {
			continue
		}
		if err := ctx.Err(); err != nil {
			return time.Time{}, err
		}
		outcomes[w.Key] = h.applyProjectionWork(ctx, g, w)
	}
	var next time.Time
	err := g.editProjectionWork(ctx, func(s *jsonGraphSnapshot) bool {
		pending := s.Work[:0]
		for _, w := range s.Work {
			if isMemoryProjectionWork(w) {
				if failure, attempted := outcomes[w.Key]; attempted {
					if failure == nil {
						continue
					}
					w = retryProjection(w, now)
				}
				if next.IsZero() || w.DueAt.Before(next) {
					next = w.DueAt
				}
			}
			pending = append(pending, w)
		}
		s.Work = pending
		return len(outcomes) != 0
	})
	return next, err
}

func projectionWorkID(key string) string {
	if id, ok := strings.CutPrefix(key, projectionVersionPrefix); ok {
		return id
	}
	return strings.TrimPrefix(key, projectionRetirePrefix)
}

func retryProjection(w GraphWork, now time.Time) GraphWork {
	w.Attempts = min(w.Attempts+1, 31)
	w.LastError = "projection operation failed" // Do not persist external error bodies.
	w.DueAt = graphTime(now.Add(time.Second << min(w.Attempts-1, 8)))
	return w
}

func (h *HybridIndex) applyProjectionWork(ctx context.Context, g *JSONGraph, w GraphWork) error {
	// An upsert admitted before forget must finish before the corresponding
	// projection deletion can be acknowledged.
	g.projectionIOMu.Lock()
	defer g.projectionIOMu.Unlock()
	q, remote := h.backend.(*QdrantBackend)
	if w.Key == projectionLegacyQdrant {
		if !remote {
			return nil
		}
		if err := q.ensureReady(ctx); err != nil {
			return err
		}
		return q.deletePoints(ctx, map[string]any{"filter": map[string]any{"must": []any{
			map[string]any{"is_empty": map[string]any{"key": "record_id"}},
		}}})
	}
	id := projectionWorkID(w.Key)
	// Serialize just the local mirror publication with HybridIndex writers, not
	// embedding or HTTP. A retire job committed during an upsert runs afterward.
	h.mirrorMu.Lock()
	s := g.current.Load()
	if s == nil {
		h.mirrorMu.Unlock()
		return os.ErrClosed
	}
	r, found := s.readRecord(id)
	l := s.Lineages[r.LineageID]
	// Index future/expired current revisions as candidates; the read join checks
	// time validity so a future version becomes discoverable without a timer.
	live := found && s.recordReadable(r) && l.HeadRecordID == id && l.RetiredAt == nil &&
		r.DeletedAt == nil && r.SupersededBy == "" && !h.Index.blocked(r.Source.SessionID, id)
	doc := r.ToDoc()
	update := func(i *Index) error {
		if live {
			if err := i.Add(doc); err != nil {
				return err
			}
		} else {
			i.Delete(id)
		}
		return i.Save()
	}
	err := update(h.Index)
	if b, ok := h.backend.(*IndexBackend); ok && b.idx != h.Index {
		err = errors.Join(err, update(b.idx))
	}
	h.mirrorMu.Unlock()
	if err != nil {
		return err
	}
	if remote {
		if live {
			return q.upsertDocument(ctx, doc)
		}
		if err := q.ensureReady(ctx); err != nil {
			return err
		}
		return q.deletePoints(ctx, map[string]any{"points": []string{stringToUUID(id)}})
	}
	if b, ok := h.backend.(*LanceDBBackend); ok {
		if live {
			return b.upsertDocument(ctx, doc)
		}
		return b.store.Delete(ctx, []string{id})
	}
	return nil
}
