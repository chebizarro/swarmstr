package memory

import (
	"context"
	"encoding/json"
	"time"
)

// Projection payloads are hints for candidate generation, never the source
// of lifecycle state, text or scope. The caller-specific gate is separate.
func (h *HybridIndex) projectionRecords(ctx context.Context, ids []string) map[string]MemoryRecord {
	records := make(map[string]MemoryRecord, len(ids))
	if len(ids) == 0 || ctx.Err() != nil {
		return records
	}
	switch a := h.authority.(type) {
	case *JSONGraph:
		s := a.current.Load()
		if s == nil {
			return records
		}
		now := time.Now()
		for _, id := range ids {
			r, ok := s.readRecord(id)
			if ok && s.recordReadable(r) && s.activeRecord(r, now) {
				records[id] = r
			}
		}
	case *SQLiteBackend:
		keys, _ := json.Marshal(ids)
		heads, err := a.memoryEditorHeads(ctx, ` AND r.id IN (SELECT value FROM json_each(?2))`, string(keys))
		if err != nil {
			return records
		}
		for _, r := range heads {
			records[r.ID] = r
		}
	}
	return records
}

func (h *HybridIndex) joinCandidates(ctx context.Context, a, b []IndexedMemory, match func(IndexedMemory) bool) ([]IndexedMemory, []IndexedMemory) {
	ids := make([]string, 0, len(a)+len(b))
	for _, lane := range [][]IndexedMemory{a, b} {
		for _, candidate := range lane {
			ids = append(ids, candidate.MemoryID)
		}
	}
	authoritative := h.projectionRecords(ctx, ids)
	hydrate := func(lane []IndexedMemory) []IndexedMemory {
		out := make([]IndexedMemory, 0, len(lane))
		for _, c := range lane {
			r, ok := authoritative[c.MemoryID]
			if !ok || h.Index.blocked(r.Source.SessionID, r.ID) || ctx.Err() != nil {
				continue
			}
			hit := indexedMemoryFromDoc(r.ToDoc())
			if match == nil || match(hit) {
				out = append(out, hit)
			}
		}
		return out
	}
	return hydrate(a), hydrate(b)
}

func (h *HybridIndex) joinSearch(ctx context.Context, backend, local []IndexedMemory, limit int, match func(IndexedMemory) bool) []IndexedMemory {
	if h.authority != nil {
		backend, local = h.joinCandidates(ctx, backend, local, match)
		if _, portable := h.authority.(*JSONGraph); portable {
			return mergePortableSearch(local, backend, limit)
		}
	} else {
		backend = h.Index.visible(backend)
	}
	if len(backend) > 0 {
		return backend
	}
	return local
}

// Report only admitted candidates, never raw projection counts.
func (h *HybridIndex) Count() int {
	if h.authority == nil {
		return h.Index.Count()
	}
	return len(h.visibleProjectionRecords())
}

func (h *HybridIndex) SessionCount() int {
	if h.authority == nil {
		return h.Index.SessionCount()
	}
	sessions := map[string]struct{}{}
	for _, r := range h.visibleProjectionRecords() {
		if r.Source.SessionID != "" {
			sessions[r.Source.SessionID] = struct{}{}
		}
	}
	return len(sessions)
}

func (h *HybridIndex) visibleProjectionRecords() map[string]MemoryRecord {
	records := h.projectionRecords(context.Background(), h.Index.projectionIDs())
	for id, r := range records {
		if h.Index.blocked(r.Source.SessionID, id) {
			delete(records, id)
		}
	}
	return records
}

func (h *HybridIndex) joinList(backend, local []IndexedMemory, limit int, match func(IndexedMemory) bool) []IndexedMemory {
	if h.authority != nil {
		backend, local = h.joinCandidates(context.Background(), backend, local, match)
	} else {
		backend = h.Index.visible(backend)
	}
	return mergeHybridExactList(backend, local, limit)
}
