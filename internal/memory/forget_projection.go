package memory

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"metiq/internal/agent"
)

const recordForgetPrefix = "forget-record:"

type recordForgetProjection struct {
	ID    string    `json:"record_id"`
	Path  string    `json:"path,omitempty"`
	Mode  string    `json:"mode"`
	At    time.Time `json:"deleted_at"`
	Roots []string  `json:"roots,omitempty"`
}

func recordForgetWork(ctx context.Context, authorityPath string, r MemoryRecord, mode string, now time.Time) GraphWork {
	scope := ScopedContextFromAgent(agent.MemoryScopeFromContext(ctx))
	roots := managedForgetRoots(filepath.Dir(authorityPath), []string{scope.WorkspaceDir}, scope.AgentID)
	p := recordForgetProjection{ID: r.ID, Path: r.Source.FilePath, Mode: mode, At: graphTime(now), Roots: roots}
	raw, _ := json.Marshal(p)
	return GraphWork{Kind: GraphWorkMarkdown, Key: recordForgetPrefix + r.ID, Payload: raw, Refs: []GraphWorkRef{{"record", r.ID}}, DueAt: graphTime(now)}
}

// Pending cleanup outlives removal of the typed record. Only the ID, the
// previously recorded path, and the cleanup mode survive until acknowledgement.
func (h *HybridIndex) finishRecordForget(ctx context.Context, id string) error {
	return h.finishRecordForgetWork(ctx, id, nil)
}

func (h *HybridIndex) finishRecordForgetWork(ctx context.Context, id string, sessionErased map[string]bool) error {
	var jobs []GraphWork
	var acknowledge func(GraphWork) error
	switch g := h.authority.(type) {
	case *SQLiteBackend:
		rows, err := g.db.QueryContext(ctx, `SELECT work_key,payload_json FROM memory_graph_work WHERE kind=? AND substr(work_key,1,?)=? AND (?='' OR work_key=?) ORDER BY work_key`, GraphWorkMarkdown, len(recordForgetPrefix), recordForgetPrefix, id, recordForgetPrefix+id)
		if err != nil {
			return err
		}
		for rows.Next() {
			var w GraphWork
			var body string
			if err := rows.Scan(&w.Key, &body); err != nil {
				rows.Close()
				return err
			}
			w.Payload = json.RawMessage(body)
			jobs = append(jobs, w)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		acknowledge = func(w GraphWork) error {
			_, err := g.db.ExecContext(ctx, `DELETE FROM memory_graph_work WHERE kind=? AND work_key=? AND payload_json=?`, GraphWorkMarkdown, w.Key, string(w.Payload))
			return err
		}
	case *JSONGraph:
		g.projectionIOMu.Lock()
		defer g.projectionIOMu.Unlock()
		s := g.current.Load()
		if s == nil {
			return &GraphUnavailableError{"record forget cleanup"}
		}
		for _, w := range s.Work {
			if w.Kind == GraphWorkMarkdown && strings.HasPrefix(w.Key, recordForgetPrefix) && (id == "" || w.Key == recordForgetPrefix+id) {
				jobs = append(jobs, w)
			}
		}
		sort.Slice(jobs, func(i, j int) bool { return jobs[i].Key < jobs[j].Key })
		acknowledge = func(w GraphWork) error {
			g.writer.Lock()
			defer g.writer.Unlock()
			s := g.current.Load()
			if s == nil {
				return &GraphUnavailableError{"record forget cleanup"}
			}
			n, ok := s.workKeys[[2]string{string(GraphWorkMarkdown), w.Key}]
			if !ok || !bytes.Equal(s.Work[n].Payload, w.Payload) {
				return nil
			}
			next := s.copy()
			next.Work = slices.Delete(next.Work, n, n+1)
			if next.Generation == ^uint64(0) {
				return errors.New("JSON graph generation exhausted")
			}
			next.Generation++
			return g.commit(ctx, next)
		}
	default:
		return nil
	}
	for _, w := range jobs {
		if sessionErased != nil && !sessionErased[strings.TrimPrefix(w.Key, recordForgetPrefix)] {
			continue
		}
		var p recordForgetProjection
		if err := json.Unmarshal(w.Payload, &p); err != nil {
			return err
		}
		if p.ID == "" || w.Key != recordForgetPrefix+p.ID || (p.Mode != "soft_delete" && p.Mode != "local_only") {
			return errors.New("invalid record forget cleanup")
		}
		if sessionErased != nil {
			p.Mode = "local_only"
		}
		if h.Index != nil {
			if err := h.Index.retireRecordProjection(p.ID); err != nil {
				return err
			}
			h.Index.Delete(p.ID)
			if err := h.Index.Save(); err != nil {
				return err
			}
		}
		if err := purgeForgetProjection(ctx, h.backend, h.Index, []string{p.ID}, nil); err != nil {
			return err
		}
		for _, root := range h.durableRoots {
			p.Roots = append(p.Roots, root.RootDir)
		}
		if err := forgetRecordMarkdown(ctx, p); err != nil {
			return err
		}
		if err := acknowledge(w); err != nil {
			return err
		}
	}
	return nil
}

// Erasure needs a confirmed, idempotent purge, not Backend.Delete's bool
// (which conflates a missing entry with a failed request).
func purgeForgetProjection(ctx context.Context, backend Backend, base *Index, ids, sessions []string) error {
	switch b := backend.(type) {
	case nil, *SQLiteBackend:
		return nil // SQLite owns its transactional projections.
	case *IndexBackend:
		if b.idx == base {
			return nil
		}
		for _, id := range ids {
			if err := b.idx.retireRecordProjection(id); err != nil {
				return err
			}
			b.idx.Delete(id)
		}
		return b.idx.Save()
	case *LanceDBBackend:
		if len(ids) == 0 {
			return nil
		}
		return b.store.Delete(ctx, ids)
	case interface {
		purgeMemoryProjection(context.Context, []string, []string) error
	}:
		return b.purgeMemoryProjection(ctx, ids, sessions)
	default:
		return errors.New("configured memory backend cannot confirm projection erasure")
	}
}

func (b *QdrantBackend) purgeMemoryProjection(ctx context.Context, ids, sessions []string) error {
	if len(ids)+len(sessions) == 0 {
		return nil
	}
	if err := b.ensureReady(ctx); err != nil {
		return err
	}
	// Legacy points did not store a record_id, but the point ID is still
	// deterministically derived from it. Session selectors clean up legacy
	// points not represented in the local authority or lexical index.
	for batch := range slices.Chunk(ids, 128) {
		points := make([]string, 0, len(batch))
		for _, id := range batch {
			points = append(points, stringToUUID(id))
		}
		if err := b.deletePoints(ctx, map[string]any{"points": points}); err != nil {
			return err
		}
	}
	for _, session := range sessions {
		if session == "" {
			continue
		}
		match := map[string]any{"key": "session_id", "match": map[string]string{"value": session}}
		if err := b.deletePoints(ctx, map[string]any{"filter": map[string]any{"must": []any{match}}}); err != nil {
			return err
		}
	}
	return nil
}
