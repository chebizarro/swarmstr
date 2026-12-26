package memory

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"maps"
	"slices"
	"time"
)

// GraphChangeView is one committed authority view shared by a delivery batch.
// Only an admitted digest leaves this package; denied objects do not contribute.
type GraphChangeView struct {
	store Store
	graph *jsonGraphSnapshot
}

func ReadGraphChangeView(ctx context.Context, store Store) (GraphChangeView, error) {
	view := GraphChangeView{store: store}
	unavailable := &GraphUnavailableError{Operation: "ReadGraphChangeView"}
	switch a := graphAuthority(store).(type) {
	case *JSONGraph:
		view.graph = a.current.Load()
	case *SQLiteBackend:
		a.mu.RLock()
		db := a.db
		a.mu.RUnlock()
		if db == nil {
			return view, unavailable
		}
		tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			return view, err
		}
		defer tx.Rollback()
		s, err := a.durableSnapshot(ctx, tx)
		if err != nil {
			return view, err
		}
		err = sqliteDurableRead(ctx, tx, `SELECT id FROM forgotten_records`, func(row graphRow) (id string, err error) {
			err = row.Scan(&id)
			return
		}, func(id string) { s.denials[[2]string{"record", id}] = true })
		if err != nil {
			return view, err
		}
		view.graph = s
	}
	if view.graph == nil {
		return view, unavailable
	}
	return view, ctx.Err()
}

// GraphChangeObject names an object a successful gateway read served.
type GraphChangeObject struct{ Kind, ID, Revision string }

type graphChangePart struct {
	object      GraphChangeObject
	fingerprint [sha256.Size]byte
	from, until time.Time
}

// GraphChangeFingerprint retains only admitted identifiers, fingerprints and
// lifecycle boundaries, not record bodies. Both sides are evaluated at the
// same clock instant, so expiry alone cannot turn hidden overflow into a push.
type GraphChangeFingerprint struct{ parts []graphChangePart }

func (v GraphChangeFingerprint) DigestAt(now time.Time) [sha256.Size]byte {
	h := sha256.New()
	for _, p := range v.parts {
		if !now.Before(p.from) && (p.until.IsZero() || now.Before(p.until)) {
			_, _ = h.Write(p.fingerprint[:])
		}
	}
	var digest [sha256.Size]byte
	copy(digest[:], h.Sum(nil))
	return digest
}

// MissingObserved ignores elapsed lifecycle time. Explicit hides remove or
// replace the stored object; a clock-only expiry is not a commit invalidation.
func (v GraphChangeFingerprint) MissingObserved(seen map[GraphChangeObject]struct{}) bool {
	if len(seen) == 0 {
		return false
	}
	present := make(map[GraphChangeObject]struct{}, len(v.parts))
	for _, p := range v.parts {
		present[p.object] = struct{}{}
	}
	for key := range seen {
		if _, ok := present[key]; !ok {
			return true
		}
	}
	return false
}

func (v GraphChangeView) Fingerprint(ctx context.Context, access []MemoryAccess) (GraphChangeFingerprint, error) {
	var result GraphChangeFingerprint
	access = snapshotGraphChangeAccess(ctx, access)
	if len(access) == 0 {
		return result, ctx.Err()
	}
	s := v.graph
	encode := func(object GraphChangeObject, part graphChangePart, value any) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		raw, err := json.Marshal([]any{object, value})
		if err != nil {
			return err
		}
		part.object, part.fingerprint = object, sha256.Sum256(raw)
		result.parts = append(result.parts, part)
		return nil
	}
	lookup := func(id string, lineage bool) (MemoryRecord, bool) {
		r, ok := s.admissionLookup(id, lineage)
		return r, ok && !MemoryEditorBlocked(v.store, r)
	}
	admit := func(kind string, visibility *GraphVisibility) (graphChangePart, bool) {
		witnesses := captureAdmission(nil, kind, visibility, lookup)
		if len(witnesses) == 0 {
			return graphChangePart{}, false
		}
		w := witnesses[0]
		allowed := slices.ContainsFunc(access, func(a MemoryAccess) bool {
			return (!w.proposed || a.binding.Admin) && !slices.ContainsFunc(w.records, func(r MemoryRecord) bool {
				return r.ID == "" || r.DeletedAt != nil || (!w.history && r.SupersededBy != "") || !a.allowsBinding(ctx, r)
			})
		})
		var part graphChangePart
		if !allowed {
			return part, false
		}
		if w.from != nil {
			part.from = *w.from
		}
		if w.until != nil {
			part.until = *w.until
		}
		for _, r := range w.records {
			if part.from.Before(r.ValidFrom) {
				part.from = r.ValidFrom
			}
			if !w.history && r.ValidUntil != nil && (part.until.IsZero() || r.ValidUntil.Before(part.until)) {
				part.until = *r.ValidUntil
			}
		}
		return part, true
	}
	for _, id := range slices.Sorted(maps.Keys(s.Records)) {
		r, _ := s.readRecord(id)
		if !s.recordReadable(r) || MemoryEditorBlocked(v.store, r) {
			continue
		}
		part, ok := admit("record", recordGraphVisibility(r))
		if !ok {
			continue
		}
		// Hash editor-visible state, not internal source paths, attribution or
		// raw links to potentially inaccessible versions.
		if err := encode(GraphChangeObject{Kind: "record", ID: id}, part, []any{r.LineageID, r.Type, r.Scope, r.Subject, r.Text, r.Summary, r.Tags, r.UpdatedAt,
			r.Confidence, r.Pinned, hasDurableMetadata(r), r.ValidFrom, r.ValidUntil, r.OriginClass, r.Source.Kind, r.Taint}); err != nil {
			return result, err
		}
		if l := s.Lineages[r.LineageID]; l.HeadRecordID == id && l.RetiredAt == nil && r.SupersededBy == "" {
			if r.ValidUntil != nil {
				part.until = *r.ValidUntil
			}
			if err := encode(GraphChangeObject{Kind: "head", ID: id}, part, r.LineageID); err != nil {
				return result, err
			}
		}
	}
	for _, id := range slices.Sorted(maps.Keys(s.Links)) {
		l := s.Links[id]
		if s.denials[[2]string{"assertion", id}] || s.scopedDenied[[3]string{l.PartitionKey, "assertion", id}] {
			continue
		}
		r := s.LinkRevisions[l.HeadRevisionID]
		e := jsonGraphExecutor{}
		if part, ok := admit("link", e.linkVisibility(l, r)); ok {
			if err := encode(GraphChangeObject{Kind: "link", ID: id, Revision: r.RevisionID}, part, nil); err != nil {
				return result, err
			}
		}
	}
	for _, id := range slices.Sorted(maps.Keys(s.Mentions)) {
		m := s.Mentions[id]
		a := s.Assignments[m.HeadAssignmentID]
		e, ok := s.Entities[a.EntityID]
		if !ok {
			continue
		}
		if part, ok := admit("entity", entityAdmissionVisibility(e.PartitionKey, m, a, e.Provenance)); ok {
			if err := encode(GraphChangeObject{Kind: "entity", ID: e.ID}, part, []any{e.Kind, m.ID, m.Label, a.RevisionID}); err != nil {
				return result, err
			}
		}
	}
	return result, ctx.Err()
}

// Resolve external authorization once per session for this comparison. The
// gateway fences the result against concurrent sharing/configuration changes.
func snapshotGraphChangeAccess(ctx context.Context, input []MemoryAccess) []MemoryAccess {
	out := make([]MemoryAccess, 0, len(input))
	for _, a := range input {
		if a.binding == nil || (a.binding.Available != nil && !a.binding.Available()) {
			continue
		}
		b := *a.binding
		b.Available = nil
		b.SessionAgent = memoGraphSession(b.SessionAgent)
		if allows := b.SessionAllows; allows != nil {
			check := memoGraphSession(func(id string) bool { return allows(ctx, id) })
			b.SessionAllows = func(_ context.Context, id string) bool { return check(id) }
		}
		out = append(out, NewMemoryAccess(b))
	}
	return out
}

func memoGraphSession[T any](resolve func(string) T) func(string) T {
	if resolve == nil {
		return nil
	}
	resolved := make(map[string]T)
	return func(id string) T {
		value, ok := resolved[id]
		if !ok {
			value = resolve(id)
			resolved[id] = value
		}
		return value
	}
}
