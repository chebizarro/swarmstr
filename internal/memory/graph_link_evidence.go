package memory

import (
	"context"
	"errors"
	"time"
)

// GraphLinkEvidenceView identifies the admitted immutable assertion revision
// and its endpoints. A cursor need not retain the evidence itself.
type GraphLinkEvidenceView struct {
	Revision, Source, Target string
}

type GraphLinkEvidencePage struct {
	View  GraphLinkEvidenceView
	Items []GraphEvidence
	More  bool
}

type graphLinkEvidenceReader interface {
	graphEditorReader
	editLink(context.Context, string) (MemoryLink, error)
}

// ReadMemoryLinkEvidence returns a bounded window starting at the inclusive
// offset. Every dependency must be admitted, including those outside the
// window. A missing or invisible link produces the same zero page.
func ReadMemoryLinkEvidence(ctx context.Context, s Store, a MemoryAccess, id string, includeProposed bool, offset, limit int) (GraphLinkEvidencePage, error) {
	if _, ready := MemoryAuthorityReadiness(s); !ready {
		return GraphLinkEvidencePage{}, &GraphUnavailableError{"ReadLinkEvidence"}
	}
	if offset < 0 || limit < 0 || limit > 200 || (includeProposed && (a.binding == nil || !a.binding.Operator || !a.binding.Admin)) {
		return GraphLinkEvidencePage{}, ErrGraphInvalid
	}
	ctx = context.WithValue(ctx, graphProjectionKey{}, s)
	switch r := graphAuthority(s).(type) {
	case *SQLiteBackend:
		tx, err := r.beginGraphRead(ctx)
		if err != nil {
			return GraphLinkEvidencePage{}, err
		}
		defer tx.Rollback()
		return readLinkEvidence(context.WithValue(ctx, sqliteGraphEditorKey{}, tx), r, a, id, includeProposed, offset, limit)
	case *JSONGraph:
		if snap := r.current.Load(); snap != nil {
			return readLinkEvidence(context.WithValue(ctx, jsonGraphEditorKey{}, snap), r, a, id, includeProposed, offset, limit)
		}
	}
	return GraphLinkEvidencePage{}, &GraphUnavailableError{"ReadLinkEvidence"}
}

func readLinkEvidence(ctx context.Context, r graphLinkEvidenceReader, a MemoryAccess, id string, includeProposed bool, offset, limit int) (GraphLinkEvidencePage, error) {
	var page GraphLinkEvidencePage
	now := time.Now()
	ctx = context.WithValue(ctx, graphEditorTimeKey{}, now)
	link, err := r.editLink(ctx, id)
	if errors.Is(err, ErrGraphNotFound) {
		return page, nil
	}
	if err != nil {
		return page, err
	}
	rev, ok, err := r.recallLink(ctx, link)
	if err != nil || !ok || !graphLinkRevisionVisible(rev, includeProposed, now) {
		return page, err
	}
	w := editorWalk{ctx: ctx, r: r, a: a, heads: map[string]string{}, records: map[graphProof]MemoryRecord{}}
	var src, dst MemoryRecord
	if link.Kind != LinkSupersedes {
		src, err = w.head(link.SrcLineageID)
		if err != nil || src.ID == "" || src.PartitionKey != link.PartitionKey {
			return page, err
		}
		dst, err = w.head(link.DstLineageID)
		if err != nil || dst.ID == "" || dst.PartitionKey != link.PartitionKey {
			return page, err
		}
	}
	// Provenance normalizes evidence by (version ID, role) and deduplicates
	// that pair. Check a version once even if it has more than one role.
	var record MemoryRecord
	for _, item := range rev.Provenance.Evidence {
		if err := ctx.Err(); err != nil {
			return page, err
		}
		if item.RecordID != record.ID {
			var found bool
			record, found, err = r.recallRecord(ctx, item.RecordID)
			if err != nil || !found || !w.allowed(record, true) || record.PartitionKey != link.PartitionKey {
				return page, err
			}
		}
		if link.Kind == LinkSupersedes {
			switch {
			case item.Role == EvidenceSource && record.LineageID == link.SrcLineageID:
				src = record
			case item.Role == EvidenceTarget && record.LineageID == link.DstLineageID:
				dst = record
			}
		}
	}
	if src.ID == "" || dst.ID == "" {
		return page, nil
	}
	if now = time.Now(); !graphLinkRevisionVisible(rev, includeProposed, now) ||
		(link.Kind != LinkSupersedes && ((src.ValidUntil != nil && !now.Before(*src.ValidUntil)) || (dst.ValidUntil != nil && !now.Before(*dst.ValidUntil)))) {
		return page, ErrGraphReadChanged
	}
	page.View = GraphLinkEvidenceView{rev.RevisionID, src.ID, dst.ID}
	ev := rev.Provenance.Evidence
	if limit != 0 && offset < len(ev) {
		end := offset + min(limit, len(ev)-offset)
		page.Items = append([]GraphEvidence(nil), ev[offset:end]...)
		page.More = end < len(ev)
	}
	return page, ctx.Err()
}
