package memory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"time"
)

var ErrSessionForgotten = errors.New("memory session is forgotten")

// ForgetReceipt contains only identifiers and progress, never erased content.
type ForgetReceipt struct {
	ID          string   `json:"id"`
	AgentID     string   `json:"agentId"`
	SessionID   string   `json:"sessionId"`
	Owner       string   `json:"owner"`
	StartedAt   int64    `json:"startedAt"`
	CompletedAt int64    `json:"completedAt,omitempty"`
	Sources     []string `json:"sources"`
}

type forgetEntry struct {
	ForgetReceipt
	Aliases        []string
	Files          []string
	DurableRoots   []string
	IDs            []string
	ErasedIDs      []string `json:",omitempty"` // Authority denials to remove from local projections, not dependency seeds.
	Addresses      []string
	Inventoried    bool
	DeletionCursor int
}

type lifecycleDisk struct {
	Forgotten      map[string]forgetEntry    `json:"forgotten,omitempty"`
	RetiredRecords map[string]bool           `json:"retired_records,omitempty"`
	Intents        map[string]StandingIntent `json:"intents,omitempty"`
}

func (i *Index) loadLifecycle() error {
	raw, err := os.ReadFile(i.path + ".lifecycle.json")
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := json.Unmarshal(raw, &i.lifecycle); err != nil {
		return fmt.Errorf("read memory lifecycle: %w", err)
	}
	for id, doc := range i.docs {
		if i.blockedLocked(doc.SessionID, id) {
			delete(i.docs, id)
			i.generation++
		}
	}
	i.rebuildTokenMapLocked()
	return nil
}

func (i *Index) saveLifecycleLocked() error {
	raw, err := json.Marshal(i.lifecycle)
	if err != nil {
		return err
	}
	return writeFileAtomic(i.path+".lifecycle.json", raw, 0600)
}

func (i *Index) blockedLocked(session, id string) bool {
	if i.lifecycle.RetiredRecords[id] {
		return true
	}
	for _, entry := range i.lifecycle.Forgotten {
		if (session != "" && slices.Contains(entry.Aliases, session)) || (id != "" && (slices.Contains(entry.IDs, id) || slices.Contains(entry.ErasedIDs, id))) {
			return true
		}
	}
	return false
}

func (i *Index) IsSessionForgotten(session string) bool { return i.blocked(session, "") }

func (i *Index) blocked(session, id string) bool {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.blockedLocked(session, id)
}

func SessionForgotten(store Store, session string) bool {
	if h, ok := store.(*HybridIndex); ok {
		if g, ok := h.authority.(*JSONGraph); ok {
			if s := g.current.Load(); s == nil || s.forgotten[session] {
				return true
			}
		}
		return h.Index != nil && h.Index.blocked(session, "")
	}
	if owner := lifecycleIndex(store); owner != nil {
		return owner.blocked(session, "")
	}
	if backend, ok := store.(*SQLiteBackend); ok {
		blocked, err := sqliteMemoryBlocked(backend.db, session, "")
		return blocked || err != nil
	}
	return false
}

func lifecycleIndex(store Store) *Index {
	switch s := store.(type) {
	case *Index:
		return s
	case *HybridIndex:
		if !s.readOnly {
			return s.Index
		}
	}
	return nil
}

func WithSessionSourceWrite(store Store, session string, write func() error) error {
	if MemorySearchOnly(store) {
		return &GraphUnavailableError{"WithSessionSourceWrite"}
	}
	if h, ok := store.(*HybridIndex); ok {
		if g, ok := h.authority.(*JSONGraph); ok {
			if s := g.current.Load(); s == nil || s.forgotten[session] {
				return ErrSessionForgotten
			}
		}
	}
	if i := lifecycleIndex(store); i != nil {
		return i.WithSessionSourceWrite(session, write)
	}
	return write()
}

// WithRecordSourceWrite also fences a late Markdown writer after a record
// forget, even when its source session has not been erased.
func WithRecordSourceWrite(ctx context.Context, store Store, rec MemoryRecord, write func() error) error {
	if h, ok := store.(*HybridIndex); ok && h.boundDurableMemory {
		current, found, err := GetMemoryRecord(ctx, store, rec.ID)
		if err != nil {
			return err
		}
		if !found || current.DeletedAt != nil || current.SupersededBy != "" {
			return ErrGraphNotFound
		}
		for _, root := range h.durableRoots {
			if root.PartitionKey == current.PartitionKey {
				return nil
			}
		}
		return fmt.Errorf("no configured durable root for record partition: %w", ErrGraphForbidden)
	}
	return WithSessionSourceWrite(store, rec.Source.SessionID, func() error {
		if authority := graphAuthority(store); authority != nil {
			current, found, err := GetMemoryRecord(ctx, store, rec.ID)
			if err != nil {
				return err
			}
			if !found || current.DeletedAt != nil || current.SupersededBy != "" {
				return ErrGraphNotFound
			}
		}
		return write()
	})
}

// WithSessionSourceWrite fences native transcript, notes and relay projection
// writes against publishing the tombstone. Do not nest.
func (i *Index) WithSessionSourceWrite(session string, write func() error) error {
	i.sourceMu.RLock()
	defer i.sourceMu.RUnlock()
	if i.blocked(session, "") {
		return ErrSessionForgotten
	}
	return write()
}

func filterForgotten[T any](i *Index, items []T, identity func(T) (string, string)) []T {
	if i == nil {
		return items
	}
	return slices.DeleteFunc(slices.Clone(items), func(item T) bool { s, id := identity(item); return i.blocked(s, id) })
}

func (i *Index) visible(items []IndexedMemory) []IndexedMemory {
	return filterForgotten(i, items, func(m IndexedMemory) (string, string) { return m.SessionID, m.MemoryID })
}

// ForgetProjection inventories the authoritative Nostr addresses before any
// deletion and waits for acknowledgments when erasing the saved manifest.
type ForgetProjection interface {
	SessionMemoryAddresses(context.Context, []string, int64) ([]string, error)
	DeleteMemoryAddresses(context.Context, []string, int64) error
}

type ForgetSessionRequest struct {
	AgentID, SessionID, Owner string
	Aliases, Workspaces       []string
	ClearRuntime              func() error
}

func forgetBackend(store Store) (Backend, error) {
	if h, ok := store.(*HybridIndex); ok {
		if h.backend == nil {
			if _, portable := h.authority.(*JSONGraph); portable {
				return nil, nil
			}
		}
		switch h.backend.(type) {
		case *SQLiteBackend, *IndexBackend, *LanceDBBackend, *QdrantBackend:
			return h.backend, nil
		default:
			return nil, errors.New("configured memory backend does not support coordinated forget")
		}
	}
	return nil, nil
}

func projectionIDs(ctx context.Context, b Backend, i *Index, aliases []string) ([]string, error) {
	var docs []IndexedMemory
	switch b := b.(type) {
	case *SQLiteBackend:
		var ids []string
		for _, alias := range aliases {
			if alias == "" {
				continue
			}
			rows, err := b.db.QueryContext(ctx, `SELECT id FROM chunks WHERE session_id=? UNION SELECT id FROM memory_records WHERE source_session_id=? UNION SELECT record_id FROM memory_sources WHERE session_id=?`, alias, alias, alias)
			if err != nil {
				return nil, err
			}
			for rows.Next() {
				var id string
				if err := rows.Scan(&id); err != nil {
					rows.Close()
					return nil, err
				}
				ids = append(ids, id)
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				return nil, err
			}
		}
		return ids, nil
	case *LanceDBBackend:
		rows, err := b.store.All(ctx)
		if err != nil {
			return nil, err
		}
		docs = vectorDocsToIndexed(rows)
	case *IndexBackend:
		if b.idx != i {
			b.idx.mu.RLock()
			defer b.idx.mu.RUnlock()
			docs = snapshotDocs(b.idx.docs)
		}
	}
	var ids []string
	for _, doc := range docs {
		if doc.SessionID != "" && slices.Contains(aliases, doc.SessionID) {
			ids = append(ids, doc.MemoryID)
		}
	}
	return ids, nil
}

func purgeLocal(ctx context.Context, store Store, b Backend, i *Index, entry *forgetEntry) error {
	e := *entry
	if err := func() error {
		if h, ok := store.(*HybridIndex); ok {
			h.mirrorMu.Lock()
			defer h.mirrorMu.Unlock()
		}
		i.sourceMu.Lock()
		defer i.sourceMu.Unlock()
		if g, ok := graphAuthority(store).(*JSONGraph); ok {
			ids, err := g.purgeForgotten(ctx, e)
			if err != nil {
				return err
			}
			e.ErasedIDs = ids
		}
		if sqlite, ok := b.(*SQLiteBackend); ok {
			if err := sqlite.purgeForgotten(ctx, e); err != nil {
				return err
			}
			rows, err := sqlite.db.QueryContext(ctx, `SELECT dst FROM memory_graph_erasure_edges WHERE kind='session' AND src=? ORDER BY dst`, e.SessionID)
			if err != nil {
				return err
			}
			e.ErasedIDs = nil
			for rows.Next() {
				var id string
				if err := rows.Scan(&id); err != nil {
					rows.Close()
					return err
				}
				e.ErasedIDs = append(e.ErasedIDs, id)
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				return err
			}
		}
		slices.Sort(e.ErasedIDs)
		return i.installForgetMirror(e)
	}(); err != nil {
		return err
	}
	if g, ok := graphAuthority(store).(*JSONGraph); ok {
		g.projectionIOMu.Lock()
		defer g.projectionIOMu.Unlock()
	}
	switch b := b.(type) {
	case *LanceDBBackend:
		ids, err := projectionIDs(ctx, b, i, e.Aliases)
		if err != nil {
			return err
		}
		if ids = append(append(ids, e.IDs...), e.ErasedIDs...); len(ids) > 0 {
			if err := b.store.Delete(ctx, ids); err != nil {
				return err
			}
		}
	case *QdrantBackend:
		if err := purgeForgetProjection(ctx, b, i, append(slices.Clone(e.IDs), e.ErasedIDs...), e.Aliases); err != nil {
			return err
		}
	case *IndexBackend:
		if b.idx != i {
			if err := b.idx.installForgetMirror(e); err != nil {
				return err
			}
			if err := b.idx.Save(); err != nil {
				return err
			}
		}
	}
	if hybrid, ok := store.(*HybridIndex); ok && hybrid.repairQueue != nil {
		for _, op := range hybrid.repairQueue.snapshot(0) {
			if i.blocked(op.Doc.SessionID, op.MemoryID) {
				if err := hybrid.repairQueue.removeIfMatch(op); err != nil {
					return err
				}
			}
		}
	}
	if err := i.Save(); err != nil {
		return err
	}
	*entry = e
	return nil
}

func (i *Index) retireRecordProjection(id string) error {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.lifecycle.RetiredRecords == nil {
		i.lifecycle.RetiredRecords = map[string]bool{}
	}
	if i.lifecycle.RetiredRecords[id] {
		return nil
	}
	i.lifecycle.RetiredRecords[id] = true
	if err := i.saveLifecycleLocked(); err != nil {
		delete(i.lifecycle.RetiredRecords, id)
		return err
	}
	return nil
}

func (i *Index) installForgetMirror(entry forgetEntry) error {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.lifecycle.Forgotten == nil {
		i.lifecycle.Forgotten = map[string]forgetEntry{}
	}
	i.lifecycle.Forgotten[entry.SessionID] = entry
	if err := i.saveLifecycleLocked(); err != nil {
		return err
	}
	for id, doc := range i.docs {
		if i.blockedLocked(doc.SessionID, id) {
			delete(i.docs, id)
		}
	}
	i.generation++
	i.rebuildTokenMapLocked()
	i.clearCacheLocked()
	return nil
}

func finishSessionMarkdown(ctx context.Context, store Store, e forgetEntry) error {
	if h, ok := store.(*HybridIndex); ok {
		ids := map[string]bool{}
		for _, id := range e.ErasedIDs {
			ids[id] = true
		}
		if err := h.finishRecordForgetWork(ctx, "", ids); err != nil {
			return err
		}
	}
	return forgetMarkdown(ctx, e)
}

// RestoreSessionTombstones runs before opening the retrieval surface or
// importing JSON. Reapply even completed tombstones after SQLite recovery.
func HasSessionTombstones(i *Index) bool {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return len(i.lifecycle.Forgotten) > 0
}

func RestoreSessionTombstones(store Store) error {
	i := lifecycleIndex(store)
	if i == nil || len(i.lifecycle.Forgotten) == 0 {
		return nil
	}
	b, err := forgetBackend(store)
	if err != nil {
		return err
	}
	for _, e := range maps.Clone(i.lifecycle.Forgotten) {
		if err := purgeLocal(context.Background(), store, b, i, &e); err != nil {
			return err
		}
		if err := finishSessionMarkdown(context.Background(), store, e); err != nil {
			return err
		}
	}
	return nil
}

func ForgetSession(ctx context.Context, store Store, req ForgetSessionRequest, projection ForgetProjection) (ForgetReceipt, error) {
	i := lifecycleIndex(store)
	if i == nil || projection == nil {
		return ForgetReceipt{}, errors.New("coordinated forget unavailable")
	}
	b, err := forgetBackend(store)
	if err != nil {
		return ForgetReceipt{}, err
	}
	if req.SessionID == "" || req.AgentID == "" || req.Owner == "" {
		return ForgetReceipt{}, errors.New("agent, session and owner required")
	}
	i.forgetMu.Lock()
	defer i.forgetMu.Unlock()
	var entry forgetEntry
	persist := func() error {
		i.mu.Lock()
		defer i.mu.Unlock()
		if i.lifecycle.Forgotten == nil {
			i.lifecycle.Forgotten = map[string]forgetEntry{}
		}
		prior, had := i.lifecycle.Forgotten[entry.SessionID]
		i.lifecycle.Forgotten[entry.SessionID] = entry
		if err := i.saveLifecycleLocked(); err != nil {
			if had {
				i.lifecycle.Forgotten[entry.SessionID] = prior
			} else {
				delete(i.lifecycle.Forgotten, entry.SessionID)
			}
			return err
		}
		return nil
	}
	begin := func() error {
		i.sourceMu.Lock()
		defer i.sourceMu.Unlock()
		i.ingestMu.Lock()
		defer i.ingestMu.Unlock()
		i.mu.RLock()
		entry = i.lifecycle.Forgotten[req.SessionID]
		i.mu.RUnlock()
		if entry.ID != "" {
			if entry.AgentID != req.AgentID || entry.Owner != req.Owner {
				return errors.New("forget receipt belongs to another owner")
			}
			return nil
		}
		entry = forgetEntry{ForgetReceipt: ForgetReceipt{ID: GenerateMemoryID(), SessionID: req.SessionID, AgentID: req.AgentID, Owner: req.Owner, StartedAt: time.Now().Unix()}}
		entry.DurableRoots = managedForgetRoots(filepath.Dir(i.path), req.Workspaces, req.AgentID)
		if h, ok := store.(*HybridIndex); ok {
			for _, root := range h.durableRoots {
				entry.DurableRoots = append(entry.DurableRoots, root.RootDir)
			}
			slices.Sort(entry.DurableRoots)
			entry.DurableRoots = slices.Compact(entry.DurableRoots)
		}
		entry.Aliases = append(slices.Clone(req.Aliases), req.SessionID)
		slices.Sort(entry.Aliases)
		entry.Aliases = slices.Compact(entry.Aliases)
		for _, root := range req.Workspaces {
			for _, session := range entry.Aliases {
				if session == "" || root == "" {
					continue
				}
				path, err := SessionMemoryFilePath(root, session)
				if err != nil {
					return err
				}
				entry.Files = append(entry.Files, path)
				entry.IDs = append(entry.IDs, StableMemoryRecordID("session-summary", path))
			}
		}
		ids, err := projectionIDs(ctx, b, i, entry.Aliases)
		if err != nil {
			return err
		}
		entry.IDs = append(entry.IDs, ids...)
		i.mu.Lock()
		defer i.mu.Unlock()
		for _, existing := range i.lifecycle.Forgotten {
			for _, alias := range entry.Aliases {
				if slices.Contains(existing.Aliases, alias) {
					return errors.New("session already belongs to another forget receipt")
				}
			}
		}
		for id, doc := range i.docs {
			if doc.SessionID != "" && slices.Contains(entry.Aliases, doc.SessionID) {
				entry.IDs = append(entry.IDs, id)
			}
		}
		slices.Sort(entry.IDs)
		entry.IDs = slices.Compact(entry.IDs)
		if i.lifecycle.Forgotten == nil {
			i.lifecycle.Forgotten = map[string]forgetEntry{}
		}
		i.lifecycle.Forgotten[entry.SessionID] = entry
		priorIntents := maps.Clone(i.lifecycle.Intents)
		for id, intent := range i.lifecycle.Intents {
			if slices.Contains(entry.Aliases, intent.Scope.Conversation) {
				delete(i.lifecycle.Intents, id)
			}
		}
		if err := i.saveLifecycleLocked(); err != nil {
			delete(i.lifecycle.Forgotten, entry.SessionID)
			i.lifecycle.Intents = priorIntents
			return err
		}
		for _, id := range entry.IDs {
			delete(i.docs, id)
		}
		i.generation++
		i.rebuildTokenMapLocked()
		i.clearCacheLocked()
		return nil
	}
	if err := ctx.Err(); err != nil {
		return ForgetReceipt{}, err
	}
	if err := begin(); err != nil {
		return ForgetReceipt{}, err
	}
	if entry.CompletedAt != 0 {
		return entry.ForgetReceipt, nil
	}
	stage := func(name string, fn func() error) error {
		if slices.Contains(entry.Sources, name) {
			return nil
		}
		if err := fn(); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		prior := entry.Sources
		entry.Sources = append(slices.Clone(prior), name)
		if err := persist(); err != nil {
			entry.Sources = prior
			return err
		}
		return nil
	}
	if err := stage("local-indexes", func() error { return purgeLocal(ctx, store, b, i, &entry) }); err != nil {
		return entry.ForgetReceipt, err
	}

	if err := stage("managed-markdown", func() error { return finishSessionMarkdown(ctx, store, entry) }); err != nil {
		return entry.ForgetReceipt, err
	}
	if req.ClearRuntime != nil {
		if err := stage("runtime-context", req.ClearRuntime); err != nil {
			return entry.ForgetReceipt, err
		}
	}
	if !entry.Inventoried {
		entry.Addresses, err = projection.SessionMemoryAddresses(ctx, entry.Aliases, entry.StartedAt)
		if err != nil {
			return entry.ForgetReceipt, fmt.Errorf("nostr inventory: %w", err)
		}
		entry.Inventoried = true
		if err := persist(); err != nil {
			return entry.ForgetReceipt, err
		}
	}
	if err := stage("nostr-deletion-acknowledged", func() error {
		const batchSize = 16
		for entry.DeletionCursor < len(entry.Addresses) {
			end := min(entry.DeletionCursor+batchSize, len(entry.Addresses))
			if err := projection.DeleteMemoryAddresses(ctx, entry.Addresses[entry.DeletionCursor:end], entry.StartedAt); err != nil {
				return err
			}
			entry.DeletionCursor = end
			if err := persist(); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return entry.ForgetReceipt, err
	}
	entry.CompletedAt = time.Now().Unix()
	if err := persist(); err != nil {
		entry.CompletedAt = 0
		return entry.ForgetReceipt, err
	}
	return entry.ForgetReceipt, nil
}

func removeSessionMemoryFile(path string) error {
	// Reject a session-memory directory replaced with a symlink after planning.
	parent := filepath.Dir(path)
	resolved, err := filepath.EvalSymlinks(parent)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if resolved != parent {
		return errors.New("session memory directory is not canonical")
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	dir, err := os.Open(parent)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}
