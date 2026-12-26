package memory

import (
	"context"
	"errors"
)

var errRecallVectorUnavailable = errors.New("memory query embeddings unavailable")

// The projection supplies version IDs and scores only. The recall walker
// rehydrates each candidate and never trusts its payload for access or text.
func portableRecallVectors(h *HybridIndex) recallVectorSource {
	if h == nil {
		return nil
	}
	switch b := h.backend.(type) {
	case *LanceDBBackend:
		return func(ctx context.Context, _ MemoryQuery, query string, limit int) ([]memoryVectorCandidate, error) {
			vec, err := b.provider.Embed(ctx, query)
			if err != nil || len(vec) == 0 {
				return nil, errRecallVectorUnavailable
			}
			docs, err := b.store.Search(ctx, vec, limit)
			if err != nil {
				return nil, err
			}
			out := make([]memoryVectorCandidate, 0, len(docs))
			for _, d := range docs {
				out = append(out, memoryVectorCandidate{Record: MemoryRecord{ID: d.ID}, Similarity: cosineSimilarityRaw(vec, d.Vector)})
			}
			return out, nil
		}
	case *QdrantBackend:
		return func(ctx context.Context, _ MemoryQuery, query string, limit int) ([]memoryVectorCandidate, error) {
			if err := b.ensureReady(ctx); err != nil {
				return nil, err
			}
			vec, err := b.embed(ctx, query)
			if err != nil || len(vec) == 0 {
				return nil, errRecallVectorUnavailable
			}
			var out []memoryVectorCandidate
			err = b.runOperation(ctx, "graph search", func() error {
				sr, err := b.vectorSearchResults(ctx, vec, limit, nil)
				if err != nil {
					return err
				}
				for _, r := range sr.Result {
					id, _ := r.Payload["record_id"].(string)
					if id != "" && id == graphID(id) {
						out = append(out, memoryVectorCandidate{Record: MemoryRecord{ID: id}, Similarity: r.Score})
					}
				}
				return nil
			})
			return out, err
		}
	}
	return nil
}
