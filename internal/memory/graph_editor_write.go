package memory

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"
)

type GraphEditConflict struct{ Resource, Expected, Current string }

func (e *GraphEditConflict) Error() string { return fmt.Sprintf("stale %s revision", e.Resource) }

type GraphLinkEdit struct {
	ID, ExpectedRevision, Source, Target string
	Kind                                 LinkKind
	Confidence                           *float64
	ValidFrom, ValidUntil                *time.Time
	Review                               LinkState
	Remove                               bool
}

type GraphAssignmentEdit struct{ Mention, ExpectedRevision string }
type GraphEntityEdit struct {
	Operation        EntityDecisionOperation
	Assignments      []GraphAssignmentEdit
	Target, Decision string
}

type graphEditGenerationKey struct{}

type graphEditFence struct {
	generation   uint64
	validUntil   time.Time
	newLinkHeads []MemoryRecord
}

func (f graphEditFence) expired(now time.Time) bool {
	return !f.validUntil.IsZero() && !now.Before(f.validUntil)
}

type graphEditReader interface {
	graphEditorReader
	editLink(context.Context, string) (MemoryLink, error)
	editMention(context.Context, string) (MemoryMention, MentionAssignment, error)
	editDecision(context.Context, string) (EntityDecision, error)
}

func beginGraphEdit(ctx context.Context, s Store, a MemoryAccess) (*editorWalk, graphEditReader, uint64, error) {
	r, ok := graphAuthority(s).(graphEditReader)
	if _, ready := MemoryAuthorityReadiness(s); !ready || !ok {
		return nil, nil, 0, &GraphUnavailableError{"graph edit"}
	}
	gen, err := graphEditorGeneration(ctx, r)
	w := &editorWalk{ctx: context.WithValue(ctx, graphProjectionKey{}, s), r: r, a: a, now: time.Now(), heads: map[string]string{}, records: map[graphProof]MemoryRecord{}, entities: map[string]GraphNodeView{}}
	return w, r, gen, err
}

// External admission is rechecked before acquiring a write lock. The
// generation and earliest admitted head expiry are checked while locked.
func (w *editorWalk) editFence(generation uint64) (graphEditFence, error) {
	f := graphEditFence{generation: generation}
	for proof, row := range w.records {
		if row.ID == "" {
			continue
		}
		if !w.allowed(row, proof.history) {
			return f, ErrGraphNotFound
		}
		if !proof.history && row.ValidUntil != nil && (f.validUntil.IsZero() || row.ValidUntil.Before(f.validUntil)) {
			f.validUntil = *row.ValidUntil
		}
	}
	return f, nil
}

func (w *editorWalk) applyEdit(r graphEditReader, generation uint64, actor GraphActor, change GraphChange) (GraphReceipt, error) {
	f, err := w.editFence(generation)
	if err != nil {
		return GraphReceipt{}, err
	}
	// A new assertion has no mutable link revision or evidence to prove.
	// SQLite can check the two admitted heads under its writer transaction
	// if an unrelated commit invalidates the coarse generation fence.
	if v, ok := change.(PutGraphLink); ok && v.Revision.PreviousRevisionID == "" && len(v.Revision.Provenance.Evidence) == 0 && len(w.records) == 2 {
		for proof, row := range w.records {
			if !proof.history && row.ID != "" && (row.LineageID == v.Link.SrcLineageID || row.LineageID == v.Link.DstLineageID) {
				f.newLinkHeads = append(f.newLinkHeads, row)
			}
		}
	}
	ctx := context.WithValue(w.ctx, graphEditGenerationKey{}, f)
	m := GraphMutation{Change: change}
	if actor.Admin {
		return r.ApplyGraphMutation(ctx, m, actor)
	}
	sessions := map[string]bool{}
	if actor.SessionID != "" {
		sessions[actor.SessionID] = true
	}
	for _, rec := range w.records {
		if rec.Source.SessionID != "" {
			sessions[rec.Source.SessionID] = true
		}
	}
	if len(sessions) == 0 {
		return r.ApplyGraphMutation(ctx, m, actor)
	}
	guard := w.a.binding.WithSessionWrites
	if guard == nil {
		return GraphReceipt{}, ErrGraphForbidden
	}
	var receipt GraphReceipt
	var ran bool
	err = guard(ctx, slices.Sorted(maps.Keys(sessions)), func() error {
		ran = true
		var err error
		receipt, err = r.ApplyGraphMutation(ctx, m, actor)
		return err
	})
	if !ran {
		if ctx.Err() != nil {
			return GraphReceipt{}, ctx.Err()
		}
		return GraphReceipt{}, ErrGraphNotFound
	}
	return receipt, err
}

func (w *editorWalk) editConflict(generation uint64, conflict *GraphEditConflict) error {
	f, err := w.editFence(generation)
	if err != nil {
		return err
	}
	current, err := graphEditorGeneration(w.ctx, w.r)
	if err != nil {
		return err
	}
	if current != generation || f.expired(time.Now()) {
		return ErrGraphReadChanged
	}
	return conflict
}

// ForgetMemoryVersion admits the exact version (including historical versions)
// and fences that admission through the canonical graph mutation.
func ForgetMemoryVersion(ctx context.Context, s Store, a MemoryAccess, actor GraphActor, id, expected string) (string, bool, error) {
	if !actor.Admin || a.binding == nil || !a.binding.Operator || !a.binding.Admin {
		return "", false, ErrGraphForbidden
	}
	w, r, generation, err := beginGraphEdit(ctx, s, a)
	if err != nil {
		return "", false, err
	}
	target, err := w.record(id, true)
	if err != nil {
		return "", false, err
	}
	if target.ID == "" {
		return "", false, ErrGraphNotFound
	}
	if expected != "" && expected != target.TextRevision() {
		return "", false, w.editConflict(generation, &GraphEditConflict{Resource: "memory.record", Expected: expected, Current: target.TextRevision()})
	}
	actor.PartitionKey, actor.SessionID = target.PartitionKey, target.Source.SessionID
	receipt, err := w.applyEdit(r, generation, actor, ForgetGraphRecord{RecordID: target.ID})
	if err != nil {
		return "", false, err
	}
	return target.LineageID, receipt.LineageForgotten, nil
}

func EditMemoryLink(ctx context.Context, s Store, a MemoryAccess, actor GraphActor, q GraphLinkEdit) (GraphLinkView, error) {
	if !actor.Admin || a.binding == nil || !a.binding.Operator || !a.binding.Admin {
		return GraphLinkView{}, ErrGraphForbidden
	}
	return editLinkWithConflictInspection(ctx, s, a, actor, q)
}

// EditAgentMemoryLink uses only the daemon's agent access and write context.
func EditAgentMemoryLink(ctx context.Context, s Store, q GraphLinkEdit) (GraphLinkView, error) {
	a, _ := MemoryAccessFromContext(ctx)
	actor, _ := ctx.Value(memoryWriteActorKey{}).(GraphActor)
	if a.binding == nil || a.binding.Operator || a.binding.Prompt || actor.Admin || actor.AgentID != a.binding.AgentID || !isAgentLinkActor(actor) || actor.PartitionKey == "" || q.Review != "" {
		return GraphLinkView{}, ErrGraphForbidden
	}
	return editLinkWithConflictInspection(ctx, s, a, actor, q)
}

func editLinkWithConflictInspection(ctx context.Context, s Store, a MemoryAccess, actor GraphActor, q GraphLinkEdit) (GraphLinkView, error) {
	view, err := editMemoryLink(ctx, s, a, actor, q, false)
	// A concurrent commit can invalidate the admitted view before the write
	// begins. Read back an authorized conflict, without retrying the mutation.
	if q.ID != "" && errors.Is(err, ErrGraphReadChanged) {
		return editMemoryLink(ctx, s, a, actor, q, true)
	}
	return view, err
}

func editMemoryLink(ctx context.Context, s Store, a MemoryAccess, actor GraphActor, q GraphLinkEdit, inspectOnly bool) (GraphLinkView, error) {
	w, r, gen, err := beginGraphEdit(ctx, s, a)
	if err != nil {
		return GraphLinkView{}, err
	}
	var l MemoryLink
	var v MemoryLinkRevision
	q.ID, q.ExpectedRevision = graphID(q.ID), graphID(q.ExpectedRevision)
	if q.ID != "" {
		l, err = r.editLink(ctx, q.ID)
		if err != nil {
			return GraphLinkView{}, err
		}
		var found bool
		v, found, err = r.recallLink(ctx, l)
		if err != nil {
			return GraphLinkView{}, err
		}
		if !found {
			current, err := graphEditorGeneration(ctx, r)
			if err != nil {
				return GraphLinkView{}, err
			}
			if current != gen {
				return GraphLinkView{}, ErrGraphReadChanged
			}
			return GraphLinkView{}, ErrGraphNotFound
		}
		if !actor.Admin && (l.Producer != string(GraphSourceAgent) || !canWriteGraphLink(actor, l, v)) {
			return GraphLinkView{}, ErrGraphNotFound
		}
	} else {
		id := NewMemoryRecordID()
		producer := GraphSourceOperator
		if !actor.Admin {
			producer = GraphSourceAgent
		}
		// An explicit assertion has a fresh identity even for the same pair.
		// Local suppression retains the producer class and an opaque key.
		// The MG6.4 codec maps endpoint/object IDs before deriving its wire key.
		l = MemoryLink{LinkID: id, SrcLineageID: graphID(q.Source), DstLineageID: graphID(q.Target), Kind: q.Kind, Producer: string(producer), AssertionKey: NewMemoryRecordID()}
		if l.Kind == LinkContradicts && l.SrcLineageID > l.DstLineageID {
			l.SrcLineageID, l.DstLineageID = l.DstLineageID, l.SrcLineageID
		}
		v = MemoryLinkRevision{LinkID: id, State: LinkActive, Confidence: 1, Provenance: GraphProvenance{SourceClass: producer, ActorID: actor.ID}}
	}
	src, err := w.head(l.SrcLineageID)
	if err != nil {
		return GraphLinkView{}, err
	}
	dst, err := w.head(l.DstLineageID)
	if err != nil {
		return GraphLinkView{}, err
	}
	if src.ID == "" || dst.ID == "" {
		return GraphLinkView{}, ErrGraphNotFound
	}
	if src.PartitionKey != dst.PartitionKey {
		return GraphLinkView{}, invalidGraph("cross-partition link")
	}
	l.PartitionKey = src.PartitionKey
	if !actor.Admin && actor.PartitionKey != l.PartitionKey {
		return GraphLinkView{}, ErrGraphNotFound
	}
	if !actor.Admin && q.ID == "" {
		v.Taint.ExternalTool = src.Taint.ExternalTool || dst.Taint.ExternalTool
		v.Taint.Network = src.Taint.Network || dst.Taint.Network
	}
	ids, n, visible, err := w.evidence(l.PartitionKey, v.Provenance.Evidence)
	if err != nil {
		return GraphLinkView{}, err
	}
	if !visible {
		return GraphLinkView{}, ErrGraphNotFound
	}
	if !l.Kind.Editable() || l.SrcLineageID == l.DstLineageID {
		return GraphLinkView{}, ErrGraphInvalid
	}
	if q.ID != "" && v.RevisionID != q.ExpectedRevision {
		return GraphLinkView{}, w.editConflict(gen, &GraphEditConflict{"memory.link", q.ExpectedRevision, v.RevisionID})
	}
	if inspectOnly {
		return GraphLinkView{}, ErrGraphReadChanged
	}
	if actor.Admin {
		actor.PartitionKey = l.PartitionKey
	}
	actor.Now = time.Now().UTC()
	result := func() GraphLinkView {
		v.Provenance.Evidence = nil
		return GraphLinkView{Source: GraphNodeRef{"lineage", l.SrcLineageID}, Target: GraphNodeRef{"lineage", l.DstLineageID}, Kind: l.Kind, Revision: v, EvidenceIDs: ids, EvidenceCount: n}
	}
	if q.Remove {
		op := RemoveGraphLink{LinkID: l.LinkID, ExpectedRevisionID: q.ExpectedRevision}
		if v.State != LinkRemoved {
			op.RevisionID, op.CreatedAt = NewMemoryRecordID(), actor.Now
		}
		if _, err = w.applyEdit(r, gen, actor, op); err != nil {
			return GraphLinkView{}, err
		}
		if op.RevisionID != "" {
			v.RevisionID = op.RevisionID
		}
		v.State = LinkRemoved
		return result(), nil
	}
	if v.State == LinkRemoved {
		return GraphLinkView{}, ErrGraphInvalid
	}
	if q.Review != "" {
		if v.State != LinkProposed {
			return GraphLinkView{}, ErrGraphInvalid
		}
		v.State = q.Review
	}
	if q.Confidence != nil {
		v.Confidence = *q.Confidence
	}
	if q.ValidFrom != nil {
		v.ValidFrom = q.ValidFrom
	}
	if q.ValidUntil != nil {
		v.ValidUntil = q.ValidUntil
	}
	v.PreviousRevisionID, v.RevisionID, v.CreatedAt = v.RevisionID, NewMemoryRecordID(), graphTime(actor.Now)
	v.ValidFrom, v.ValidUntil = graphOptionalTime(v.ValidFrom), graphOptionalTime(v.ValidUntil)
	l.HeadRevisionID = v.RevisionID
	if _, err = w.applyEdit(r, gen, actor, PutGraphLink{Link: l, Revision: v}); err != nil {
		return GraphLinkView{}, err
	}
	return result(), nil
}

func EditMemoryEntity(ctx context.Context, s Store, a MemoryAccess, actor GraphActor, q GraphEntityEdit) (EntityDecision, string, error) {
	if !actor.Admin || a.binding == nil || !a.binding.Operator || !a.binding.Admin {
		return EntityDecision{}, "", ErrGraphForbidden
	}
	d, id, err := editMemoryEntity(ctx, s, a, actor, q, false)
	if errors.Is(err, ErrGraphReadChanged) {
		return editMemoryEntity(ctx, s, a, actor, q, true)
	}
	return d, id, err
}

func editMemoryEntity(ctx context.Context, s Store, a MemoryAccess, actor GraphActor, q GraphEntityEdit, inspectOnly bool) (EntityDecision, string, error) {
	w, r, gen, err := beginGraphEdit(ctx, s, a)
	if err != nil {
		return EntityDecision{}, "", err
	}
	prov := GraphProvenance{SourceClass: GraphSourceOperator, ActorID: actor.ID}
	d := EntityDecision{ID: NewMemoryRecordID(), Operation: q.Operation, Provenance: prov}
	target := graphID(q.Target)
	selectors := q.Assignments
	var old EntityDecision
	if q.Operation == EntityUndo {
		d.InverseOf = graphID(q.Decision)
		old, err = r.editDecision(ctx, d.InverseOf)
		if err != nil {
			return d, "", err
		}
		selectors = make([]GraphAssignmentEdit, 0, len(old.Changes))
		for _, c := range old.Changes {
			selectors = append(selectors, GraphAssignmentEdit{c.After.MentionID, c.After.RevisionID})
		}
	} else if q.Operation == EntitySplit {
		target = NewMemoryRecordID()
	}
	if !q.Operation.Valid() || len(selectors) == 0 || len(selectors) > 200 {
		return d, "", ErrGraphInvalid
	}
	var kind EntityKind
	var conflict *GraphEditConflict
	for i, sel := range selectors {
		m, cur, err := r.editMention(ctx, graphID(sel.Mention))
		if err != nil {
			return d, "", err
		}
		row, err := w.record(m.RecordID, false)
		if err != nil {
			return d, "", err
		}
		if row.ID == "" {
			return d, "", ErrGraphNotFound
		}
		for _, p := range []GraphProvenance{m.Provenance, cur.Provenance} {
			_, _, ok, err := w.evidence(row.PartitionKey, p.Evidence)
			if err != nil {
				return d, "", err
			}
			if !ok {
				return d, "", ErrGraphNotFound
			}
		}
		if d.PartitionKey == "" {
			d.PartitionKey, kind = row.PartitionKey, m.Kind
		}
		if row.PartitionKey != d.PartitionKey || m.Kind != kind {
			return d, "", invalidGraph("assignment partition or kind mismatch")
		}
		if cur.RevisionID != graphID(sel.ExpectedRevision) && conflict == nil {
			conflict = &GraphEditConflict{"memory.assignment", graphID(sel.ExpectedRevision), cur.RevisionID}
		}
		dst := target
		assignmentProvenance := prov
		if q.Operation == EntityUndo {
			prior := old.Changes[i].Before
			_, _, ok, err := w.evidence(row.PartitionKey, prior.Provenance.Evidence)
			if err != nil {
				return d, "", err
			}
			if !ok {
				return d, "", ErrGraphNotFound
			}
			dst = prior.EntityID
			assignmentProvenance.Evidence = prior.Provenance.Evidence
		}
		d.Changes = append(d.Changes, MentionAssignmentChange{Before: cur, After: MentionAssignment{RevisionID: NewMemoryRecordID(), MentionID: m.ID, PreviousRevisionID: cur.RevisionID, EntityID: dst, DecisionID: d.ID, Provenance: assignmentProvenance}})
	}
	switch q.Operation {
	case EntityMerge:
		entity, err := w.entity(target)
		if err != nil {
			return d, "", err
		}
		if entity.Ref.ID == "" {
			return d, "", ErrGraphNotFound
		}
		if entity.EntityType != kind {
			return d, "", ErrGraphInvalid
		}
	case EntityUndo:
		if old.PartitionKey != d.PartitionKey {
			return d, "", ErrGraphNotFound
		}
		_, _, ok, err := w.evidence(old.PartitionKey, old.Provenance.Evidence)
		if err != nil {
			return d, "", err
		}
		if !ok {
			return d, "", ErrGraphNotFound
		}
	}
	if conflict != nil {
		return d, "", w.editConflict(gen, conflict)
	}
	if inspectOnly {
		return d, "", ErrGraphReadChanged
	}
	actor.PartitionKey, actor.Now = d.PartitionKey, time.Now().UTC()
	d.CreatedAt = graphTime(actor.Now)
	for i := range d.Changes {
		d.Changes[i].After.CreatedAt = d.CreatedAt
	}
	op := ResolveGraphAssignments{Decision: d}
	if q.Operation == EntitySplit {
		op.NewEntity = &MemoryEntity{ID: target, Kind: kind, PartitionKey: d.PartitionKey, CreatedAt: d.CreatedAt, Provenance: prov}
	}
	if _, err := w.applyEdit(r, gen, actor, op); err != nil {
		return d, "", err
	}
	return d, target, nil
}

func (b *SQLiteBackend) editLink(ctx context.Context, id string) (MemoryLink, error) {
	v, err := scanGraphLink(b.graphEditorDB(ctx).QueryRowContext(ctx, selectGraphLink, id))
	return v, graphMissing(err)
}
func (g *JSONGraph) editLink(ctx context.Context, id string) (MemoryLink, error) {
	s := g.graphEditorSnapshot(ctx)
	if s == nil {
		return MemoryLink{}, &GraphUnavailableError{"graph link"}
	}
	v, ok := s.Links[id]
	if !ok {
		return v, ErrGraphNotFound
	}
	return v, ctx.Err()
}
func (b *SQLiteBackend) editMention(ctx context.Context, id string) (MemoryMention, MentionAssignment, error) {
	m, err := scanGraphMention(b.db.QueryRowContext(ctx, selectGraphMention, id))
	if err != nil || m.HeadAssignmentID == "" {
		return m, MentionAssignment{}, graphMissing(err)
	}
	v, err := scanGraphAssignment(b.db.QueryRowContext(ctx, selectGraphAssignment, m.HeadAssignmentID))
	return m, v, graphMissing(err)
}
func (g *JSONGraph) editMention(ctx context.Context, id string) (MemoryMention, MentionAssignment, error) {
	s := g.current.Load()
	if s == nil {
		return MemoryMention{}, MentionAssignment{}, &GraphUnavailableError{"graph mention"}
	}
	m, ok := s.Mentions[id]
	if !ok {
		return m, MentionAssignment{}, ErrGraphNotFound
	}
	return m, s.Assignments[m.HeadAssignmentID], ctx.Err()
}
func (b *SQLiteBackend) editDecision(ctx context.Context, id string) (EntityDecision, error) {
	v, err := scanGraphDecision(b.db.QueryRowContext(ctx, selectGraphDecision, id))
	return v, graphMissing(err)
}
func (g *JSONGraph) editDecision(ctx context.Context, id string) (EntityDecision, error) {
	s := g.current.Load()
	if s == nil {
		return EntityDecision{}, &GraphUnavailableError{"graph decision"}
	}
	v, ok := s.Decisions[id]
	if !ok {
		return v, ErrGraphNotFound
	}
	return v, ctx.Err()
}
