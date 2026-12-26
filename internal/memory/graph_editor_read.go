package memory

import (
	"context"
	"errors"
	"slices"
	"time"
)

var (
	ErrGraphResourceLimit = errors.New("memory graph resource limit exceeded")
	ErrGraphReadChanged   = errors.New("memory graph changed during read")
)

const (
	editorCandidates = 20000
	editorNodes      = 1000
	editorEdges      = 1000
	editorNeighbours = 32
	editorEvidence   = 32
)

var editorKinds = []LinkKind{LinkCausedBy, LinkContradicts, LinkDerivedFrom, LinkMentions, LinkPartOf, LinkRefines, LinkRelatedTo, LinkSupersedes, LinkSupports}

func (k LinkKind) Editable() bool {
	return k.Valid() && k != LinkSupersedes && k != LinkDerivedFrom && k != LinkMentions
}

type graphEditorReader interface {
	graphRecallReader
	GraphStore
	graphVersions(context.Context, string, string, int) ([]string, error)
}
type graphProjectionKey struct{}

func ReadMemoryGraph(ctx context.Context, s Store, q GraphQuery, a MemoryAccess) (GraphPage, error) {
	if _, ready := MemoryAuthorityReadiness(s); !ready {
		return GraphPage{}, &GraphUnavailableError{"ReadGraph"}
	}
	return graphAuthority(s).ReadGraph(context.WithValue(ctx, graphProjectionKey{}, s), q, a)
}

type graphProof struct {
	id      string
	history bool
}

// GraphReadSnapshot retains only admission identities and the earliest
// lifecycle boundary, not record bodies. Revalidating it does not add newly
// visible nodes, links or evidence to an already ordered snapshot.
type GraphReadSnapshot struct {
	records    []graphProof
	validUntil time.Time
}

func (s *GraphReadSnapshot) Expired(now time.Time) bool {
	return s != nil && !s.validUntil.IsZero() && !now.Before(s.validUntil)
}

func RevalidateMemoryGraph(ctx context.Context, store Store, s *GraphReadSnapshot, access MemoryAccess) error {
	r, ok := graphAuthority(store).(graphEditorReader)
	if _, ready := MemoryAuthorityReadiness(store); !ready || !ok {
		return &GraphUnavailableError{"ReadGraph"}
	}
	if s == nil || s.Expired(time.Now()) {
		return ErrGraphReadChanged
	}
	w := editorWalk{ctx: context.WithValue(ctx, graphProjectionKey{}, store), r: r, a: access, heads: map[string]string{}, records: map[graphProof]MemoryRecord{}}
	for _, p := range s.records {
		row, err := w.record(p.id, p.history)
		if err != nil {
			return err
		}
		if row.ID == "" {
			return ErrGraphReadChanged
		}
	}
	return ctx.Err()
}

type graphEdgeKey struct {
	kind LinkKind
	id   string
}
type editorWalk struct {
	ctx       context.Context
	r         graphEditorReader
	a         MemoryAccess
	q         GraphQuery
	now       time.Time
	count     int
	rootProof graphProof
	page      GraphPage
	records   map[graphProof]MemoryRecord
	heads     map[string]string
	entities  map[string]GraphNodeView
	nodes     map[GraphNodeRef]bool
	edges     map[graphEdgeKey]bool
}

func readEditorGraph(ctx context.Context, r graphEditorReader, q GraphQuery, a MemoryAccess) (GraphPage, error) {
	if q.Depth == 0 {
		q.Depth = 1
	}
	if q.Depth < 1 || q.Depth > 3 || (q.IncludeProposed && (a.binding == nil || !a.binding.Operator || !a.binding.Admin)) {
		return GraphPage{}, ErrGraphInvalid
	}
	gen, err := graphEditorGeneration(ctx, r)
	if err != nil {
		return GraphPage{}, err
	}
	w := editorWalk{ctx: ctx, r: r, q: q, a: a, now: time.Now(), records: map[graphProof]MemoryRecord{}, heads: map[string]string{}, entities: map[string]GraphNodeView{}, nodes: map[GraphNodeRef]bool{}, edges: map[graphEdgeKey]bool{}}
	if err := w.walk(); err != nil {
		return GraphPage{}, err
	}
	// Access callbacks run without store locks. The generation fence discards
	// mixed commit views, and this check catches time and authorization changes.
	snapshot := &GraphReadSnapshot{}
	needed := map[graphProof]bool{}
	keep := func(id string, history bool) {
		if id != "" {
			needed[graphProof{id, history}] = true
		}
	}
	keepEvidence := func(ev []GraphEvidence) {
		for _, e := range ev {
			keep(e.RecordID, true)
		}
	}
	keep(w.rootProof.id, w.rootProof.history)
	for _, v := range w.page.Nodes {
		keep(v.Record.ID, v.Ref.Kind == "record")
		keep(v.supportRecord, false)
		keepEvidence(v.supportEvidence)
	}
	for _, e := range w.page.Edges {
		keepEvidence(e.admissionEvidence)
		if end := e.Revision.ValidUntil; end != nil && (snapshot.validUntil.IsZero() || end.Before(snapshot.validUntil)) {
			snapshot.validUntil = *end
		}
	}
	for proof := range needed {
		r := w.records[proof]
		if !w.allowed(r, proof.history) {
			return GraphPage{}, ErrGraphReadChanged
		}
		snapshot.records = append(snapshot.records, proof)
		if !proof.history && r.ValidUntil != nil && (snapshot.validUntil.IsZero() || r.ValidUntil.Before(snapshot.validUntil)) {
			snapshot.validUntil = *r.ValidUntil
		}
	}

	after, err := graphEditorGeneration(ctx, r)
	if err != nil {
		return GraphPage{}, err
	}
	if after != gen || snapshot.Expired(time.Now()) {
		return GraphPage{}, ErrGraphReadChanged
	}
	w.page.Snapshot = snapshot

	for i := range w.page.Nodes {
		w.page.Nodes[i].Record = RedactMemoryRecord(w.page.Nodes[i].Record)
		w.page.Nodes[i].supportRecord, w.page.Nodes[i].supportEvidence = "", nil
	}
	for i := range w.page.Edges {
		w.page.Edges[i].admissionEvidence = nil
	}
	return w.page, ctx.Err()
}

func (w *editorWalk) tick() error {
	w.count++
	if w.count > editorCandidates {
		return ErrGraphResourceLimit
	}
	return w.ctx.Err()
}
func (w *editorWalk) allowed(r MemoryRecord, history bool) bool {
	p, _ := w.ctx.Value(graphProjectionKey{}).(Store)
	return r.LineageID != "" && !MemoryEditorBlocked(p, r) && w.a.ForHistory(history).Allows(w.ctx, r)
}
func (w *editorWalk) headID(id string) (string, error) {
	if v, ok := w.heads[id]; ok {
		return v, nil
	}
	r, _, err := w.r.MemoryEditorHead(w.ctx, id)
	if err == nil {
		w.heads[id] = r.ID
	}
	return r.ID, err
}
func (w *editorWalk) record(id string, history bool) (MemoryRecord, error) {
	k := graphProof{id, history}
	if r, ok := w.records[k]; ok {
		return r, nil
	}
	r, ok, err := w.r.recallRecord(w.ctx, id)
	if err != nil {
		return MemoryRecord{}, err
	}
	ok = ok && w.allowed(r, history)
	if ok && !history {
		head, err := w.headID(r.LineageID)
		if err != nil {
			return MemoryRecord{}, err
		}
		ok = head == r.ID
	}
	if !ok {
		r = MemoryRecord{}
	}
	w.records[k] = r
	return r, nil
}
func (w *editorWalk) matches(r MemoryRecord) bool {
	return r.ID != "" && matchesGraphRecordFilter(r, w.q.Records)
}
func (w *editorWalk) head(id string) (MemoryRecord, error) {
	v, err := w.headID(id)
	if err != nil || v == "" {
		return MemoryRecord{}, err
	}
	r, err := w.record(v, false)
	if !w.matches(r) {
		r = MemoryRecord{}
	}
	return r, err
}

// Check every dependency before projecting a stable, bounded sample.
func (w *editorWalk) evidence(partition string, ev []GraphEvidence) ([]string, int, bool, error) {
	ids := make([]string, 0, min(len(ev), editorEvidence))
	seen := map[string]bool{}
	for _, e := range ev {
		if seen[e.RecordID] {
			continue
		}
		if err := w.tick(); err != nil {
			return nil, 0, false, err
		}
		r, err := w.record(e.RecordID, true)
		if err != nil || r.ID == "" || r.PartitionKey != partition {
			return nil, 0, false, err
		}
		seen[e.RecordID] = true
		i, _ := slices.BinarySearch(ids, e.RecordID)
		if i >= editorEvidence {
			continue
		}
		if len(ids) == editorEvidence {
			ids = ids[:len(ids)-1]
		}
		ids = slices.Insert(ids, i, e.RecordID)
	}
	return ids, len(seen), true, nil
}
func (w *editorWalk) mention(m recallMention) (MemoryRecord, []string, int, error) {
	r, err := w.record(m.record, false)
	if err != nil || !w.matches(r) || r.PartitionKey != m.partition {
		return MemoryRecord{}, nil, 0, err
	}
	ids, n, ok, err := w.evidence(m.partition, append([]GraphEvidence{{RecordID: r.ID}}, m.evidence...))
	if !ok {
		return MemoryRecord{}, nil, 0, err
	}
	return r, ids, n, err
}
func (w *editorWalk) mentions(by recallMentionSelector, id string, visit func(recallMention) (bool, error)) error {
	return scanRecallPages(w.ctx.Err, func(after string, n int) ([]recallMention, error) { return w.r.recallMentions(w.ctx, by, id, after, n) }, func(m recallMention) string { return m.key }, func(m recallMention) (bool, error) {
		if err := w.tick(); err != nil {
			return false, err
		}
		return visit(m)
	})
}

func (w *editorWalk) entity(id string) (GraphNodeView, error) {
	if v, ok := w.entities[id]; ok {
		return v, nil
	}
	var best GraphNodeView
	var oldest time.Time
	var alias string
	err := w.mentions(mentionByEntity, id, func(m recallMention) (bool, error) {
		r, _, _, err := w.mention(m)
		// Current alias IDs order by mention ID (one normalized label per mention).
		if r.ID != "" && (best.Ref.ID == "" || r.CreatedAt.Before(oldest) || (r.CreatedAt.Equal(oldest) && m.mentionID < alias)) {
			best = GraphNodeView{Ref: GraphNodeRef{"entity", id}, EntityType: m.entityKind, Label: m.label, supportRecord: r.ID, supportEvidence: m.evidence}
			oldest, alias = r.CreatedAt, m.mentionID
		}
		return err == nil, err
	})
	if err == nil {
		w.entities[id] = best
	}
	return best, err
}
func (w *editorWalk) addNode(v GraphNodeView) bool {
	if w.nodes[v.Ref] {
		return true
	}
	if len(w.page.Nodes) == editorNodes {
		w.page.Truncated = true
		return false
	}
	w.nodes[v.Ref] = true
	w.page.Nodes = append(w.page.Nodes, v)
	return true
}
func (w *editorWalk) addEdge(e GraphLinkView) {
	k := graphEdgeKey{e.Kind, e.Revision.LinkID}
	if w.edges[k] {
		return
	}
	if len(w.page.Edges) == editorEdges {
		w.page.Truncated = true
		return
	}
	w.edges[k] = true
	w.page.Edges = append(w.page.Edges, e)
}
func (w *editorWalk) links(id string, kind LinkKind, both bool, visit func(MemoryLink) (bool, error)) error {
	// Merge bounded keyset reads from the two adjacency indexes.
	type stream struct {
		batch []MemoryLink
		after string
		done  bool
	}
	var s [2]stream
	s[1].done = !both
	for {
		for i := range s {
			x := &s[i]
			if x.done || len(x.batch) > 0 {
				continue
			}
			b, err := w.r.recallLinks(w.ctx, id, kind, i == 1, x.after, graphReadBatch)
			if err != nil {
				return err
			}
			x.batch, x.done = b, len(b) < graphReadBatch
			if len(b) > 0 {
				x.after = b[len(b)-1].LinkID
			}
		}
		i := 0
		if len(s[0].batch) == 0 || (len(s[1].batch) > 0 && s[1].batch[0].LinkID < s[0].batch[0].LinkID) {
			i = 1
		}
		x := &s[i]
		if len(x.batch) == 0 {
			return nil
		}
		l := x.batch[0]
		x.batch = x.batch[1:]
		if err := w.tick(); err != nil {
			return err
		}
		if more, err := visit(l); !more || err != nil {
			return err
		}
	}
}
func (w *editorWalk) link(l MemoryLink, r MemoryLinkRevision) (GraphLinkView, bool, error) {
	if (r.State != LinkActive && !(w.q.IncludeProposed && r.State == LinkProposed)) ||
		(r.ValidFrom != nil && w.now.Before(*r.ValidFrom)) || (r.ValidUntil != nil && !w.now.Before(*r.ValidUntil)) {
		return GraphLinkView{}, false, nil
	}
	ids, n, ok, err := w.evidence(l.PartitionKey, r.Provenance.Evidence)
	if !ok {
		return GraphLinkView{}, false, err
	}
	originalEvidence := r.Provenance.Evidence
	r.Provenance.Evidence = nil
	r.Provenance.AssertionKey, r.Provenance.Provider, r.Provenance.ModelVersion = "", "", ""
	return GraphLinkView{Source: GraphNodeRef{"lineage", l.SrcLineageID}, Target: GraphNodeRef{"lineage", l.DstLineageID}, Kind: l.Kind, Revision: r, EvidenceIDs: ids, EvidenceCount: n, admissionEvidence: originalEvidence}, true, nil
}
func graphRecordNode(kind string, r MemoryRecord, detail bool) GraphNodeView {
	id := r.LineageID
	if kind == "record" {
		id = r.ID
	}
	return GraphNodeView{Ref: GraphNodeRef{kind, id}, Record: r, Detail: detail}
}
func (w *editorWalk) walk() error {
	if w.q.History {
		return w.history()
	}
	if w.q.RootKind == "" {
		return w.induced()
	}
	var root GraphNodeView
	var err error
	switch w.q.RootKind {
	case "record", "lineage":
		var r MemoryRecord
		if w.q.RootKind == "record" {
			r, err = w.record(w.q.RootID, false)
		} else {
			r, err = w.head(w.q.RootID)
		}
		if w.matches(r) {
			root = graphRecordNode("lineage", r, true)
		}
	case "entity":
		root, err = w.entity(w.q.RootID)
		if root.Ref.ID == "" && errors.Is(err, ErrGraphResourceLimit) {
			return nil
		}
	default:
		return ErrGraphInvalid
	}
	if err != nil || root.Ref.ID == "" {
		return err
	}
	w.addNode(root)
	start, end := 0, 1
	for d := 0; d < w.q.Depth && start < end; d++ {
		for i := start; i < end; i++ {
			if err := w.expand(w.page.Nodes[i], false); err != nil {
				return err
			}
		}
		start, end = end, len(w.page.Nodes)
	}
	return nil
}

func (w *editorWalk) expand(v GraphNodeView, induced bool) error {
	admitted := map[GraphNodeRef]bool{}
	capped := false
	join := func(other GraphNodeView, e GraphLinkView) (bool, error) {
		if !induced && !admitted[other.Ref] && len(admitted) == editorNeighbours {
			w.page.Truncated = true
			capped = true
			return false, nil
		}
		admitted[other.Ref] = true
		if w.addNode(other) {
			w.addEdge(e)
		}
		return true, nil
	}
	for _, k := range editorKinds {
		selected := len(w.q.LinkKinds) == 0 || slices.Contains(w.q.LinkKinds, k)
		if !selected && !(induced && k == LinkMentions) {
			continue
		}
		if k == LinkMentions {
			by, id := mentionByRecord, v.Record.ID
			if v.Ref.Kind == "entity" {
				by, id = mentionByEntity, v.Ref.ID
			}
			if err := w.mentions(by, id, func(m recallMention) (bool, error) {
				r, ids, n, err := w.mention(m)
				if err != nil || r.ID == "" {
					return err == nil, err
				}
				line := graphRecordNode("lineage", r, false)
				other, entity := line, v
				if by == mentionByRecord {
					entity, err = w.entity(m.entity)
					other = entity
				}
				if err != nil || entity.Ref.ID == "" {
					return err == nil, err
				}
				if !selected {
					w.addNode(other)
					return true, nil
				}
				p := m.provenance
				p.Evidence = nil
				return join(other, GraphLinkView{Source: line.Ref, Target: entity.Ref, Kind: k, EvidenceIDs: ids, EvidenceCount: n, admissionEvidence: m.evidence, Revision: MemoryLinkRevision{LinkID: m.mentionID, RevisionID: m.assignment, State: LinkActive, Confidence: m.confidence, Provenance: p}})
			}); err != nil {
				return err
			}
		} else if v.Ref.Kind == "lineage" {
			if err := w.links(v.Ref.ID, k, !induced, func(l MemoryLink) (bool, error) {
				if l.SrcLineageID == l.DstLineageID || l.PartitionKey != v.Record.PartitionKey {
					return true, nil
				}
				id := l.DstLineageID
				if id == v.Ref.ID {
					id = l.SrcLineageID
				}
				if induced && !w.nodes[GraphNodeRef{"lineage", id}] {
					return true, nil
				}
				r, err := w.head(id)
				if err != nil || r.ID == "" || r.PartitionKey != l.PartitionKey {
					return err == nil, err
				}
				rev, ok, err := w.r.recallLink(w.ctx, l)
				if err != nil || !ok {
					return err == nil, err
				}
				e, ok, err := w.link(l, rev)
				if err != nil || !ok {
					return err == nil, err
				}
				return join(graphRecordNode("lineage", r, false), e)
			}); err != nil {
				return err
			}
		}
		if capped {
			break
		}
	}
	return nil
}
func (w *editorWalk) induced() error {
	err := scanRecallPages(w.ctx.Err, func(after string, n int) ([]MemoryRecord, error) {
		return w.r.MemoryEditorPage(w.ctx, GraphRecordFilter{AfterLineageID: after, Limit: n})
	}, func(r MemoryRecord) string { return r.LineageID }, func(r MemoryRecord) (bool, error) {
		if err := w.tick(); err != nil {
			return false, err
		}
		if !w.matches(r) {
			return true, nil
		}
		w.heads[r.LineageID] = r.ID
		r, err := w.record(r.ID, false)
		if err != nil || r.ID == "" {
			return err == nil, err
		}
		return w.addNode(graphRecordNode("lineage", r, false)), nil
	})
	if err != nil {
		return err
	}
	for _, v := range w.page.Nodes {
		if err := w.expand(v, true); err != nil {
			return err
		}
	}
	return nil
}
func (w *editorWalk) history() error {
	id := w.q.RootID
	switch w.q.RootKind {
	case "record":
		r, err := w.record(id, true)
		if err != nil || r.ID == "" {
			return err
		}
		id = r.LineageID
		w.rootProof = graphProof{r.ID, true}
	case "lineage":
	default:
		return ErrGraphInvalid
	}
	if err := scanRecallPages(w.ctx.Err, func(after string, n int) ([]string, error) { return w.r.graphVersions(w.ctx, id, after, n) }, func(id string) string { return id }, func(id string) (bool, error) {
		if err := w.tick(); err != nil {
			return false, err
		}
		r, err := w.record(id, true)
		if err != nil || r.ID == "" {
			return err == nil, err
		}
		return w.addNode(graphRecordNode("record", r, true)), nil
	}); err != nil || len(w.page.Nodes) == 0 {
		// Do not reveal the presence of an unadmitted root via the scan cap.
		if len(w.page.Nodes) == 0 && w.rootProof.id == "" && errors.Is(err, ErrGraphResourceLimit) {
			return nil
		}
		return err
	}
	return w.links(id, LinkSupersedes, false, func(l MemoryLink) (bool, error) {
		if l.DstLineageID != id {
			return true, nil
		}
		rev, ok, err := w.r.recallLink(w.ctx, l)
		if err != nil || !ok {
			return err == nil, err
		}
		src, dst := GraphNodeRef{Kind: "record"}, GraphNodeRef{Kind: "record"}
		for _, ev := range rev.Provenance.Evidence {
			switch ev.Role {
			case EvidenceSource:
				src.ID = ev.RecordID
			case EvidenceTarget:
				dst.ID = ev.RecordID
			}
		}
		if !w.nodes[src] || !w.nodes[dst] {
			return true, nil
		}
		e, ok, err := w.link(l, rev)
		if ok {
			e.Source, e.Target = src, dst
			w.addEdge(e)
		}
		return err == nil, err
	})
}

func (b *SQLiteBackend) graphVersions(ctx context.Context, lineage, after string, limit int) ([]string, error) {
	rows, err := b.db.QueryContext(ctx, `SELECT id FROM memory_records WHERE lineage_id=? AND id>? ORDER BY id LIMIT ?`, lineage, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}
func (g *JSONGraph) graphVersions(ctx context.Context, lineage, after string, limit int) ([]string, error) {
	s := g.current.Load()
	if s == nil {
		return nil, &GraphUnavailableError{"ReadGraph"}
	}
	ids := s.recall.versions[lineage]
	i, ok := slices.BinarySearch(ids, after)
	if ok {
		i++
	}
	return ids[i:min(i+limit, len(ids))], ctx.Err()
}
