package memory

import (
	"context"
	"database/sql"
	"maps"
	"math"
	"os"
	"slices"
	"strings"
	"time"

	"metiq/internal/nostr/nostrhex"
)

func syncSpaceFromKey(key string) (MemorySpace, error) {
	a, b, _ := strings.Cut(key, ":")
	agent, err := nostrhex.PubKey(a)
	if err != nil {
		return MemorySpace{}, err
	}
	owner, err := nostrhex.PubKey(b)
	return MemorySpace{agent, owner}, err
}

func syncChangedLocalIDs(receipt GraphReceipt, forget syncForget) map[string]bool {
	ids := make(map[string]bool, len(receipt.Changed)+len(forget.records))
	maps.Copy(ids, forget.records)
	for _, delta := range receipt.Changed {
		ids[delta.ID] = true
	}
	return ids
}

func (e *sqliteGraphExecutor) stageDetachedRevocations(active *syncPublishing) error {
	ids := slices.Sorted(maps.Keys(syncChangedLocalIDs(e.receipt, e.syncForget)))
	if len(ids) == 0 {
		return nil
	}
	keys, err := syncReadRows(e.ctx, e.tx, recordJSON(ids), `SELECT DISTINCT space FROM memory_graph_sync_objects WHERE revoked=0 AND local_id IN (SELECT value FROM json_each(?))`, func(row graphRow) (key string, err error) { err = row.Scan(&key); return })
	if err != nil {
		return err
	}
	for _, key := range keys {
		if active != nil && key == active.codec.Space.key() {
			continue
		}
		space, err := syncSpaceFromKey(key)
		if err != nil {
			return err
		}
		old, err := sqliteSyncPublishSnapshot(e.ctx, e.backend, e.tx, space)
		if err != nil {
			return err
		}
		next := old.copy()
		f := e.syncForget
		f.deferSigning = true
		changed, err := revokePublications(e.ctx, next, &MemorySyncCodec{Space: space}, e.receipt, e.actor, e.actor.Now, f)
		if err != nil {
			return err
		}
		if changed {
			if err := writeSyncPublicationDraft(e.ctx, e.tx, space, old, next); err != nil {
				return err
			}
		}
	}
	return nil
}

func stageDetachedJSONRevocations(ctx context.Context, s *jsonGraphSnapshot, active *syncPublishing, receipt GraphReceipt, actor GraphActor, forget syncForget) error {
	if len(s.SyncObjects) == 0 {
		return nil
	}
	ids := syncChangedLocalIDs(receipt, forget)
	keys := map[string]bool{}
	for _, m := range s.SyncObjects {
		if !m.Revoked && ids[m.LocalID] && (active == nil || m.Space != active.codec.Space.key()) {
			keys[m.Space] = true
		}
	}
	forget.deferSigning = true
	for _, key := range slices.Sorted(maps.Keys(keys)) {
		space, err := syncSpaceFromKey(key)
		if err != nil {
			return err
		}
		if _, err := revokePublications(ctx, s, &MemorySyncCodec{Space: space}, receipt, actor, actor.Now, forget); err != nil {
			return err
		}
	}
	return nil
}

func (p *syncPublishing) flushDeferredRevocations(ctx context.Context, s *jsonGraphSnapshot) (bool, error) {
	var ids []string
	for i, o := range s.SyncOperations {
		if o.Space == p.codec.Space.key() {
			ids = append(ids, o.DeferredRevokes...)
			s.SyncOperations[i].DeferredRevokes = nil
		}
	}
	if len(ids) == 0 {
		return false, nil
	}
	_, err := p.produce(ctx, s, GraphReceipt{}, GraphActor{Now: time.Now()}, syncForget{wireIDs: ids})
	return err == nil, err
}

func (p *syncPublishing) flushSQLiteRevocations(ctx context.Context, b *SQLiteBackend) error {
	if b.db == nil {
		return os.ErrClosed
	}
	space := p.codec.Space
	var pending bool
	if err := b.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM memory_graph_sync_operations WHERE space=? AND json_type(envelope_json,'$.deferred_revokes')='array')`, space.key()).Scan(&pending); err != nil || !pending {
		return err
	}
	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	return p.commitSQLiteRevocations(ctx, b, tx, space)
}

func (p *syncPublishing) commitSQLiteRevocations(ctx context.Context, b *SQLiteBackend, tx *sql.Tx, space MemorySpace) error {
	old, err := sqliteSyncPublishSnapshot(ctx, b, tx, space)
	if err != nil {
		return err
	}
	next := old.copy()
	changed, err := p.flushDeferredRevocations(ctx, next)
	if err != nil || !changed {
		return err
	}
	if err := writeSyncPublicationDraft(ctx, tx, space, old, next); err != nil {
		return err
	}
	return tx.Commit()
}

func (p *syncPublishing) flushJSONRevocations(ctx context.Context, g *JSONGraph) error {
	old := g.current.Load()
	if old == nil {
		return os.ErrClosed
	}
	if !slices.ContainsFunc(old.SyncOperations, func(o syncStoredOperation) bool { return o.Space == p.codec.Space.key() && len(o.DeferredRevokes) != 0 }) {
		return nil
	}
	if g.lock == nil || old.Generation == math.MaxUint64 {
		return &GraphUnavailableError{"deferred memory revocations"}
	}
	next := old.copy()
	changed, err := p.flushDeferredRevocations(ctx, next)
	if err != nil || !changed {
		return err
	}
	next.Generation++
	return g.commit(ctx, next)
}

// A publication may depend on erased evidence without all current local
// evidence being erased. Rebuild eligible survivors under a fresh UUID.
func syncSurvivingObjects(s *jsonGraphSnapshot, space MemorySpace, prior []SyncObject) []GraphObjectChange {
	live := map[string]bool{}
	for _, m := range prior {
		if m.Space == space.key() && !m.Revoked {
			live[m.ObjectID] = true
		}
	}
	var changed []GraphObjectChange
	entities := map[string]bool{}
	for _, m := range s.SyncObjects {
		if m.Space != space.key() || !m.Revoked || !live[m.ObjectID] {
			continue
		}
		switch m.Kind {
		case "entity":
			entities[m.LocalID] = true
			changed = append(changed, GraphObjectChange{Kind: "entity", ID: m.LocalID})
		case "link":
			changed = append(changed, GraphObjectChange{Kind: "link", ID: m.LocalID})
		}
	}
	for _, m := range s.Mentions {
		if a := s.Assignments[m.HeadAssignmentID]; entities[a.EntityID] && a.DecisionID == "" {
			changed = append(changed, GraphObjectChange{Kind: "assignment", ID: m.ID})
		}
	}
	return changed
}
