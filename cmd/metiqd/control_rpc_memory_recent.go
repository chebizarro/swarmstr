package main

import (
	"context"
	"crypto/cipher"
	"crypto/sha256"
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
	revision         [sha256.Size]byte
}

type memoryRecentSnapshot struct {
	id        string
	expires   time.Time
	entries   []memoryRecentEntry
	view      [sha256.Size]byte
	truncated bool
	timer     *time.Timer          // Owned by the cache mutex.
	graph     *memoryGraphSnapshot // Graph and link evidence share the per-connection quota.
	evidence  memory.GraphLinkEvidenceView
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

func (c *memoryRecentCache) get(conn, id string) *memoryRecentSnapshot {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	entries, exists := c.byConn[conn]
	if !exists {
		return nil
	}
	entries = slices.DeleteFunc(entries, func(s *memoryRecentSnapshot) bool {
		if !now.Before(s.expires) {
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

func (c *memoryRecentCache) remove(conn string, s *memoryRecentSnapshot) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if entries, ok := c.byConn[conn]; ok {
		c.byConn[conn] = slices.DeleteFunc(entries, func(entry *memoryRecentSnapshot) bool { return entry == s })
		s.timer.Stop()
	}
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

func recentMemoryEntry(r memory.MemoryRecord) (memoryRecentEntry, error) {
	// Include editor-visible changes that need not mint a version (e.g. pin).
	raw, err := json.Marshal(methods.ProjectMemoryDetail(r))
	return memoryRecentEntry{r.LineageID, r.ID, sha256.Sum256(raw)}, err
}

func collectRecentMemory(ctx context.Context, store memory.Store, filter memory.GraphRecordFilter, access memory.MemoryAccess, s *memoryRecentSnapshot) error {
	var encodeErr error
	view := sha256.New()
	err := memory.VisitRecentMemoryHeads(ctx, store, filter, access, func(r memory.MemoryRecord) bool {
		var entry memoryRecentEntry
		entry, encodeErr = recentMemoryEntry(r)
		if encodeErr != nil {
			return false
		}
		// Fingerprint the visible tail without retaining it; visible changes
		// past the paging cap still invalidate the snapshot.
		_, _ = view.Write(entry.revision[:])
		if len(s.entries) < memoryRecentEntries {
			s.entries = append(s.entries, entry)
		} else {
			s.truncated = true
		}
		return true
	})
	if err != nil {
		return err
	}
	copy(s.view[:], view.Sum(nil))
	return encodeErr
}

func (h controlRPCHandler) listRecentMemory(ctx context.Context, conn string, codec cipher.AEAD, binding []byte, token *string, limit int, filter memory.GraphRecordFilter, access memory.MemoryAccess, verifyWorkspace func() bool) (nostruntime.ControlRPCResult, error) {
	var out nostruntime.ControlRPCResult
	cache, _ := ctx.Value(memoryRecentCacheKey{}).(*memoryRecentCache)
	if cache == nil {
		return out, errMemoryEditorUnavailable
	}
	store := h.deps.memoryIndex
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
		s = cache.get(conn, cursor.Snapshot)
		if s == nil || cursor.Offset >= len(s.entries) {
			return out, errMemoryCursorStale
		}
		offset = cursor.Offset
	} else {
		cache.get(conn, "")
		s = &memoryRecentSnapshot{id: memory.NewMemoryRecordID(), expires: cache.now().Add(memoryRecentTTL)}
	}
	// Only the caller's admitted snapshot can make their cursor stale. In
	// particular, store generation changes include commits they cannot see.
	var current memoryRecentSnapshot
	if err := collectRecentMemory(ctx, store, filter, access, &current); err != nil {
		return out, errMemoryEditorUnavailable
	}
	if token == nil {
		s.entries, s.truncated, s.view = current.entries, current.truncated, current.view
	} else if current.view != s.view {
		cache.remove(conn, s)
		return out, errMemoryCursorStale
	}

	// Recheck the pinned filesystem workspace before the live retained-head
	// and outgoing-page proofs. A forget during this lookup must still win.
	if !verifyWorkspace() {
		cache.remove(conn, s)
		return out, errMemoryCursorStale
	}

	page := methods.MemoryListResult{Records: make([]methods.MemoryRecordSummary, 0, limit), Truncated: s.truncated}
	bytesLeft := gatewayws.ResponsePayloadBudget(ctx) - 256 // List metadata and fixed-size sealed cursor.
	// Check all retained entries, including those outside the requested slice:
	// loss of visibility invalidates the snapshot rather than changing offsets.
	lineages := make([]string, len(s.entries))
	for i, entry := range s.entries {
		lineages[i] = entry.lineage
	}
	rows, err := memory.ReadAdmittedHeads(ctx, store, access, lineages)
	if err != nil {
		return out, errMemoryEditorUnavailable
	}
	for i, entry := range s.entries {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		row, found := rows[entry.lineage]
		if err := checkRecentMemoryEntry(row, found, entry); err != nil {
			if token != nil && err == errMemoryCursorStale {
				cache.remove(conn, s)
			}
			return out, err
		}
		if i != offset+len(page.Records) || len(page.Records) == limit {
			continue
		}
		summary := methods.ProjectMemorySummary(row)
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
	// Recheck the outgoing page after checks on the rest of the snapshot.
	rows, err = memory.ReadAdmittedHeads(ctx, store, access, lineages[offset:offset+len(page.Records)])
	if err != nil {
		return out, errMemoryEditorUnavailable
	}
	for i, summary := range page.Records {
		row, found := rows[summary.LineageID]
		if err := checkRecentMemoryEntry(row, found, s.entries[offset+i]); err != nil {
			if token != nil && err == errMemoryCursorStale {
				cache.remove(conn, s)
			}
			return out, err
		}
	}
	if !cache.now().Before(s.expires) {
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

func checkRecentMemoryEntry(row memory.MemoryRecord, found bool, want memoryRecentEntry) error {
	if !found || row.ID != want.version {
		return errMemoryCursorStale
	}
	entry, err := recentMemoryEntry(row)
	if err != nil {
		return errMemoryEditorUnavailable
	}
	if entry != want {
		return errMemoryCursorStale
	}
	return nil
}
