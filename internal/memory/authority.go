package memory

import (
	"context"
	"errors"
	"os"
	"strings"
)

// OpenAuthorityStore selects one writable authority. Errors leave only
// legacy search, except for the explicitly supported third-party v1 mode.
func OpenAuthorityStore(ctx context.Context, index *Index, name, path, graphPath string, opts SQLiteRecoveryOptions) (*HybridIndex, Backend, error) {
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "" {
		name = "sqlite"
	}
	var backend Backend
	var err error
	if name == "sqlite" {
		var sqlite *SQLiteBackend
		sqlite, err = OpenSQLiteBackendWithRecoveryOptions(path, opts)
		if err == nil {
			backend = sqlite
		}
	} else if name == "qdrant" && !HasSessionTombstones(index) {
		// Retain a client even if Qdrant or the embedder is currently down.
		// Startup work can then rebuild the remote projection when it returns.
		var provider MemoryEmbeddingProvider
		provider, err = configuredQdrantProvider(path)
		if err == nil {
			backend = newQdrantBackend(path, provider)
		}
	} else {
		backend, err = OpenBackend(name, path)
	}
	if err != nil {
		return unavailableAuthorityStore(index, "backend_open_failed"), nil, err
	}
	h := NewHybridIndex(index, backend)
	h.durableRoots = opts.DurableRootBindings
	if err := RestoreSessionTombstones(h); err != nil {
		return unavailableAuthorityStore(index, "tombstone_restore_failed"), backend, err
	}
	if name == "sqlite" {
		if err := h.finishRecordForget(ctx, ""); err != nil {
			return unavailableAuthorityStore(index, "record_forget_restore_failed"), backend, err
		}
		return h, backend, nil
	}
	h.authority = nil // The configured backend is a projection, not the authority.

	var export func(context.Context) (LegacyMemorySnapshot, error)
	if source, ok := backend.(LegacyMemoryExporter); ok {
		export = source.ExportLegacyMemory
	}
	// Qdrant is a remote projection, not a local legacy source. Its point
	// UUIDs cannot be imported as record IDs (MG2.3).
	if name == "qdrant" {
		export = func(context.Context) (LegacyMemorySnapshot, error) { return LegacyMemorySnapshot{}, nil }
	}
	if graphPath == "" {
		graphPath, err = DefaultJSONGraphPath()
		if err != nil {
			return unavailableAuthorityStore(index, "json_open_failed"), backend, err
		}
	}
	compatibility := func(err error) (*HybridIndex, Backend, error) {
		// Hold the same lock an initializing graph writer would need. Checking
		// file existence alone races the first snapshot's rename.
		path, pathErr := canonicalAuthorityPath(graphPath)
		if pathErr != nil {
			return unavailableAuthorityStore(index, "incomplete_legacy_export"), backend, errors.Join(err, pathErr)
		}
		lock, lockErr := lockMemoryAuthority(path)
		if lockErr != nil {
			return unavailableAuthorityStore(index, "incomplete_legacy_export"), backend, errors.Join(err, lockErr)
		}
		if _, statErr := os.Lstat(path); !errors.Is(statErr, os.ErrNotExist) {
			return unavailableAuthorityStore(index, "incomplete_legacy_export"), backend, errors.Join(err, lock.Close())
		}
		h.legacyAuthorityLock = lock
		h.unavailableReason = "incomplete_legacy_export"
		return h, backend, err
	}
	if export == nil {
		return compatibility(errors.New("backend cannot export complete legacy memory and guards"))
	}
	var exportErr error
	graph, err := openJSONGraph(ctx, graphPath, &JSONGraphLegacySources{
		Index: index, Bindings: opts.LegacyWriteBindings,
		export: func(ctx context.Context) (LegacyMemorySnapshot, error) {
			var snapshot LegacyMemorySnapshot
			snapshot, exportErr = export(ctx)
			return snapshot, exportErr
		},
	}, opts.CurationDisabled)
	if err != nil {
		if exportErr != nil && ctx.Err() == nil && name != "memory" && name != "json-fts" && name != "local-vector" && name != "lancedb" {
			return compatibility(err)
		}
		return unavailableAuthorityStore(index, "json_open_failed"), backend, err
	}
	h.authority = graph
	h.repairQueue = nil // Never replay v1 writes ahead of the authority.
	if err := RestoreSessionTombstones(h); err != nil {
		return unavailableAuthorityStore(index, "tombstone_restore_failed"), backend, errors.Join(err, graph.Close())
	}
	if err := h.finishRecordForget(ctx, ""); err != nil {
		return unavailableAuthorityStore(index, "record_forget_restore_failed"), backend, errors.Join(err, graph.Close())
	}
	return h, backend, nil
}

// OpenStandaloneGraph opens the configured authority without creating,
// migrating, recovering, or opening projection writers. Writes acquire the
// same nonblocking lock as daemon startup before opening the database.
func OpenStandaloneGraph(ctx context.Context, name, path, graphPath, indexPath string, writable bool) (Store, func() error, error) {
	var g GraphStore
	var closeGraph func() error
	if name = strings.ToLower(strings.TrimSpace(name)); name == "" || name == "sqlite" {
		b, err := openInitializedSQLiteAuthority(path, writable)
		if err != nil {
			return nil, nil, err
		}
		g, closeGraph = b, b.Close
	} else {
		var j *JSONGraph
		var err error
		if writable {
			j, err = openJSONGraph(ctx, graphPath, nil, false)
		} else {
			j, err = OpenJSONGraphReadOnly(ctx, graphPath)
		}
		if err != nil {
			return nil, nil, err
		}
		g, closeGraph = j, j.Close
	}
	idx, err := OpenIndex(indexPath)
	if err != nil {
		return nil, nil, errors.Join(err, closeGraph())
	}
	return &HybridIndex{Index: idx, authority: g}, closeGraph, nil
}

func unavailableAuthorityStore(index *Index, reason string) *HybridIndex {
	return &HybridIndex{Index: index, readOnly: true, unavailableReason: reason}
}
func (h *HybridIndex) legacyTyped() bool { return h != nil && h.authority == nil && !h.readOnly }

// MemorySearchOnly is true when startup could not establish a safe writer.
// Unrelated v1 compatibility remains writable; this is not a graph readiness test.
func MemorySearchOnly(store Store) bool {
	h, _ := store.(*HybridIndex)
	return h != nil && h.readOnly
}
func (h *HybridIndex) ClosePortableAuthority() error {
	if g, ok := h.authority.(*JSONGraph); ok {
		return g.Close()
	}
	if h.legacyAuthorityLock != nil {
		err := h.legacyAuthorityLock.Close()
		h.legacyAuthorityLock = nil
		return err
	}
	return nil
}
func graphAuthority(store Store) GraphStore {
	if h, ok := store.(*HybridIndex); ok && h != nil {
		return h.authority
	}
	g, _ := store.(GraphStore)
	return g
}
func MemoryAuthorityStatus(ctx context.Context, store Store) (GraphStatus, error) {
	if err := ctx.Err(); err != nil {
		return GraphStatus{}, err
	}
	if g := graphAuthority(store); g != nil {
		return g.GraphStatus(ctx)
	}
	reason := "no_initialized_authority"
	if h, ok := store.(*HybridIndex); ok && h != nil && h.unavailableReason != "" {
		reason = h.unavailableReason
	}
	return GraphStatus{Authority: "unavailable", Reason: reason}, nil
}

// MemoryAuthorityReadiness is cheap: the public RPC never scans graph data.
func MemoryAuthorityReadiness(store Store) (string, bool) {
	switch g := graphAuthority(store).(type) {
	case *SQLiteBackend:
		if g != nil && g.authorityOpen() {
			return "sqlite", true
		}
	case *JSONGraph:
		if g != nil && g.current.Load() != nil {
			return "json", true
		}
	}
	return "unavailable", false
}
