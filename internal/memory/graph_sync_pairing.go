package memory

import (
	"context"
	"slices"
)

// MemorySyncReplica resolves the durable replication authority without
// attaching a publisher. Pairing must work before replication is enabled.
func MemorySyncReplica(store Store) SyncReplicaStore {
	replica, _ := graphAuthority(store).(SyncReplicaStore)
	return replica
}

// MemorySyncSpaces includes held and previously published spaces. Turning
// sync off does not release a binding while local data from that space remains.
func MemorySyncSpaces(ctx context.Context, replica SyncReplicaStore) ([]MemorySpace, error) {
	var keys []string
	switch a := replica.(type) {
	case *JSONGraph:
		s := a.graphEditorSnapshot(ctx)
		if s == nil {
			return nil, &GraphUnavailableError{"memory replication authority"}
		}
		for _, v := range s.SyncObjects {
			keys = append(keys, v.Space)
		}
		for _, v := range s.SyncEvents {
			keys = append(keys, v.Space)
		}
		for _, v := range s.SyncSignerWork {
			keys = append(keys, v.Space)
		}
		for _, v := range s.SyncPublications {
			keys = append(keys, v.Space)
		}
		for _, v := range s.SyncDevices {
			keys = append(keys, v.Space)
		}
	case *SQLiteBackend:
		a.mu.Lock()
		defer a.mu.Unlock()
		if a.db == nil {
			return nil, &GraphUnavailableError{"memory replication authority"}
		}
		rows, err := a.db.QueryContext(ctx, `SELECT space FROM memory_graph_sync_objects
   UNION SELECT space FROM memory_graph_sync_events
   UNION SELECT space FROM memory_graph_sync_signer
   UNION SELECT space FROM memory_graph_sync_publications
   UNION SELECT space FROM memory_graph_sync_devices`)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var key string
			if err := rows.Scan(&key); err != nil {
				return nil, err
			}
			keys = append(keys, key)
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	default:
		return nil, &GraphUnavailableError{"memory replication authority"}
	}
	slices.Sort(keys)
	keys = slices.Compact(keys)
	out := make([]MemorySpace, 0, len(keys))
	for _, key := range keys {
		space, err := syncSpaceFromKey(key)
		if err != nil {
			return nil, err
		}
		out = append(out, space)
	}
	return out, nil
}
