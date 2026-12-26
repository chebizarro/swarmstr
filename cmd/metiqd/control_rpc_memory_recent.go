package main

import (
	"context"
	"crypto/cipher"
	"encoding/base64"
	"encoding/json"
	"slices"
	"sync"
	"time"

	"metiq/internal/gateway/methods"
	gatewayws "metiq/internal/gateway/ws"
	"metiq/internal/memory"
	nostruntime "metiq/internal/nostr/runtime"
)

const (
	memoryRecentSnapshots = 4
	memoryRecentEntries   = 2000
	memoryRecentTTL       = time.Minute
)

type memoryRecentEntry struct {
	lineage, version string
}

type memoryRecentSnapshot struct {
	id         string
	expires    time.Time
	generation uint64
	entries    []memoryRecentEntry
	truncated  bool
	timer      *time.Timer // Owned by the cache mutex.
}

type memoryRecentCursor struct {
	Snapshot string
	Offset   int
}

type memoryRecentCacheKey struct{}

type memoryRecentCache struct {
	mu     sync.Mutex
	byConn map[string][]*memoryRecentSnapshot
	now    func() time.Time
}

func newMemoryRecentCache(now func() time.Time) *memoryRecentCache {
	return &memoryRecentCache{byConn: make(map[string][]*memoryRecentSnapshot), now: now}
}

func (c *memoryRecentCache) get(conn, id string, generation uint64) *memoryRecentSnapshot {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	entries, exists := c.byConn[conn]
	if !exists {
		return nil
	}
	entries = slices.DeleteFunc(entries, func(s *memoryRecentSnapshot) bool {
		if generation != s.generation || !now.Before(s.expires) {
			s.timer.Stop()
			return true
		}
		return false
	})
	c.byConn[conn] = entries
	for _, s := range entries {
		if s.id == id {
			return s
		}
	}
	return nil
}

func (c *memoryRecentCache) put(ctx context.Context, conn string, s *memoryRecentSnapshot) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if ctx.Err() != nil {
		return
	}
	entries, exists := c.byConn[conn]
	if !exists {
		// The request context for memory.list lives exactly as long as the socket.
		context.AfterFunc(ctx, func() {
			c.mu.Lock()
			defer c.mu.Unlock()
			for _, snapshot := range c.byConn[conn] {
				snapshot.timer.Stop()
			}
			delete(c.byConn, conn)
		})
	}
	if len(entries) == memoryRecentSnapshots {
		entries[0].timer.Stop()
		entries = slices.Delete(entries, 0, 1)
	}
	s.timer = time.AfterFunc(s.expires.Sub(c.now()), func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if entries, ok := c.byConn[conn]; ok {
			c.byConn[conn] = slices.DeleteFunc(entries, func(entry *memoryRecentSnapshot) bool { return entry == s })
		}
	})
	c.byConn[conn] = append(entries, s)
}

func collectRecentMemory(ctx context.Context, store memory.Store, filter memory.GraphRecordFilter, access memory.MemoryAccess, s *memoryRecentSnapshot) error {
	return memory.VisitRecentMemoryHeads(ctx, store, filter, access, func(r memory.MemoryRecord) bool {
		if len(s.entries) == memoryRecentEntries {
			s.truncated = true
			return false
		}
		s.entries = append(s.entries, memoryRecentEntry{r.LineageID, r.ID})
		return true
	})
}

func (h controlRPCHandler) listRecentMemory(ctx context.Context, conn string, codec cipher.AEAD, binding []byte, token *string, limit int, filter memory.GraphRecordFilter, access memory.MemoryAccess) (nostruntime.ControlRPCResult, error) {
	var out nostruntime.ControlRPCResult
	cache, _ := ctx.Value(memoryRecentCacheKey{}).(*memoryRecentCache)
	if cache == nil {
		return out, errMemoryEditorUnavailable
	}
	store := h.deps.memoryIndex
	generation, err := memory.MemoryEditorGeneration(ctx, store)
	if err != nil {
		return out, errMemoryEditorUnavailable
	}
	var s *memoryRecentSnapshot
	var offset int
	if token != nil {
		sealed, err := base64.RawURLEncoding.DecodeString(*token)
		if err != nil {
			return out, errMemoryCursorStale
		}
		var cursor memoryRecentCursor
		raw, err := codec.Open(nil, nil, sealed, binding)
		if err != nil || json.Unmarshal(raw, &cursor) != nil || cursor.Offset <= 0 {
			return out, errMemoryCursorStale
		}
		s = cache.get(conn, cursor.Snapshot, generation)
		if s == nil || cursor.Offset >= len(s.entries) {
			return out, errMemoryCursorStale
		}
		offset = cursor.Offset
	} else {
		cache.get(conn, "", generation)
		s = &memoryRecentSnapshot{id: memory.NewMemoryRecordID(), generation: generation, expires: cache.now().Add(memoryRecentTTL)}
		if err := collectRecentMemory(ctx, store, filter, access, s); err != nil {
			return out, errMemoryEditorUnavailable
		}
	}

	page := methods.MemoryListResult{Records: make([]methods.MemoryRecordSummary, 0, limit), Truncated: s.truncated}
	bytesLeft := gatewayws.ResponsePayloadBudget(ctx) - 256 // List metadata and fixed-size sealed cursor.
	// Check all retained entries, including those outside the requested slice:
	// loss of visibility invalidates the snapshot rather than changing offsets.
	for i, entry := range s.entries {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		row, found, err := memory.ReadAdmittedHead(ctx, store, access, entry.lineage)
		if err != nil {
			return out, errMemoryEditorUnavailable
		}
		if !found || row.ID != entry.version {
			return out, errMemoryCursorStale
		}
		if i != offset+len(page.Records) || len(page.Records) == limit {
			continue
		}
		summary := memorySummary(row)
		encoded, err := json.Marshal(summary)
		if err != nil {
			return out, errMemoryEditorUnavailable
		}
		if len(encoded)+1 > bytesLeft {
			if len(page.Records) == 0 {
				return out, errMemoryResourceLimit
			}
			continue
		}
		page.Records = append(page.Records, summary)
		bytesLeft -= len(encoded) + 1
	}
	// External session authorization is not covered by the store generation.
	// Recheck the outgoing page after checks on the rest of the snapshot.
	for _, summary := range page.Records {
		row, found, err := memory.ReadAdmittedHead(ctx, store, access, summary.LineageID)
		if err != nil {
			return out, errMemoryEditorUnavailable
		}
		if !found || row.ID != summary.ID {
			return out, errMemoryCursorStale
		}
	}
	current, err := memory.MemoryEditorGeneration(ctx, store)
	if err != nil {
		return out, errMemoryEditorUnavailable
	}
	if current != s.generation || !cache.now().Before(s.expires) {
		return out, errMemoryCursorStale
	}
	if next := offset + len(page.Records); next < len(s.entries) {
		raw, _ := json.Marshal(memoryRecentCursor{Snapshot: s.id, Offset: next})
		page.NextCursor = base64.RawURLEncoding.EncodeToString(codec.Seal(nil, nil, raw, binding))
		if token == nil {
			cache.put(ctx, conn, s)
		}
	}
	out.Result = page
	return out, ctx.Err()
}
