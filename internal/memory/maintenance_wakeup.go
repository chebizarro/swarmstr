package memory

import (
	"context"
	"fmt"
	"sync"
	"time"

	"metiq/internal/memory/lancedb"
)

// MaintenanceWakeup is a coalescing notification, not a write counter. The
// receiver always reads the store's durable state after waking.
type MaintenanceWakeup struct {
	once       sync.Once
	ch         chan struct{}
	projection chan struct{} // independent consumer of the same commit signal
	markdown   chan struct{}
	enrichment chan struct{}
	curation   chan struct{}
}

func (w *MaintenanceWakeup) channel() chan struct{} {
	w.once.Do(func() {
		w.ch = make(chan struct{}, 1)
		w.projection = make(chan struct{}, 1)
		w.markdown = make(chan struct{}, 1)
		w.enrichment = make(chan struct{}, 1)
		w.curation = make(chan struct{}, 1)
	})
	return w.ch
}

func (w *MaintenanceWakeup) Events() <-chan struct{} { return w.channel() }

func (w *MaintenanceWakeup) Notify() {
	select {
	case w.channel() <- struct{}{}:
	default:
	}
	w.notifyProjection()
}

func (w *MaintenanceWakeup) notifyEnrichment() {
	w.channel()
	select {
	case w.enrichment <- struct{}{}:
	default:
	}
}

func (w *MaintenanceWakeup) notifyProjection() {
	w.notifyEnrichment()
	select {
	case w.curation <- struct{}{}:
	default:
	}
	select {
	case w.markdown <- struct{}{}:
	default:
	}
	select {
	case w.projection <- struct{}{}:
	default:
	}
}

// MaintenanceEvents returns nil for a legacy store with no post-commit feed.
func MaintenanceEvents(store Store) <-chan struct{} {
	if source, ok := store.(interface{ MaintenanceWakeups() <-chan struct{} }); ok {
		return source.MaintenanceWakeups()
	}
	return nil
}

func (b *SQLiteBackend) MaintenanceWakeups() <-chan struct{} { return b.maintenanceWakeup.Events() }

type vectorMaintenanceStore interface {
	MaintenanceSnapshot() (lancedb.MaintenanceState, int)
	CompactMaintenance(context.Context, time.Time, string) error
	MaintenanceWakeups() <-chan struct{}
}

func (b *LanceDBBackend) MaintenanceWakeups() <-chan struct{} {
	if store, ok := b.store.(vectorMaintenanceStore); ok {
		return store.MaintenanceWakeups()
	}
	return nil
}

func (b *LanceDBBackend) MemoryCompactionState(ctx context.Context) (MemoryCompactionState, error) {
	if err := ctx.Err(); err != nil {
		return MemoryCompactionState{}, err
	}
	store, ok := b.store.(vectorMaintenanceStore)
	if !ok {
		return MemoryCompactionState{RecordCount: b.Count()}, nil
	}
	state, count := store.MaintenanceSnapshot()
	return MemoryCompactionState{
		WritesSinceCompact: state.WritesSinceCompact, RecordCount: count,
		LastWriteAt: state.LastWriteAt, DirtySince: state.DirtySince,
		LastCompactedAt: state.LastCompactedAt, LastDailyCompactDate: state.LastDailyCompactDate,
	}, nil
}

func (b *LanceDBBackend) CompactMemoryRecords(ctx context.Context, cfg CompactionConfig) (CompactionResult, error) {
	store, ok := b.store.(vectorMaintenanceStore)
	if !ok {
		return CompactionResult{}, fmt.Errorf("vector store has no maintenance transaction")
	}
	if cfg.Now.IsZero() {
		cfg.Now = time.Now()
	}
	return CompactionResult{}, store.CompactMaintenance(ctx, cfg.Now, dailyCompactionDate(cfg))
}

func (h *HybridIndex) MaintenanceWakeups() <-chan struct{} {
	if source, ok := h.backend.(interface{ MaintenanceWakeups() <-chan struct{} }); ok {
		return source.MaintenanceWakeups()
	}
	return nil
}
