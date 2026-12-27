package memory

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"time"

	"metiq/internal/observability/graphtrace"
)

var (
	ErrGraphResourceLimit = errors.New("memory graph resource limit exceeded")
	ErrGraphReadChanged   = errors.New("memory graph changed during read")
)

const (
	editorCandidates = 20000
	// SQL can discard nonmatching keys without hydrating records. Bound the
	// ordered index span separately from the hydrated traversal budget.
	editorSelectorKeys = 65536
	editorNodes        = 1000
	editorEdges        = 1000
	editorNeighbours   = 32
	editorEvidence     = 32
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
type graphCursorKey struct{}
type graphEditorTimeKey struct{}

func graphEditorTime(ctx context.Context) time.Time {
	if now, ok := ctx.Value(graphEditorTimeKey{}).(time.Time); ok {
		return now
	}
	return time.Now()
}

func ReadMemoryGraph(ctx context.Context, s Store, q GraphQuery, a MemoryAccess) (GraphPage, error) {
	if _, ready := MemoryAuthorityReadiness(s); !ready {
		return GraphPage{}, &GraphUnavailableError{"ReadGraph"}
	}
	return graphAuthority(s).ReadGraph(context.WithValue(ctx, graphProjectionKey{}, s), q, a)
}

// ReadAgentMemoryGraph never grants the operator proposal view. There is no
// connection-local cursor in an agent turn.
func ReadAgentMemoryGraph(ctx context.Context, s Store, q GraphQuery) (GraphPage, error) {
	a, _ := MemoryAccessFromContext(ctx)
	if a.binding == nil || a.binding.Operator || a.binding.Prompt || q.IncludeProposed {
		return GraphPage{}, ErrGraphForbidden
	}
	q.countOmissions = true
	p, err := ReadMemoryGraph(ctx, s, q, a)
	if err != nil {
		return GraphPage{}, err
	}
	if err := RevalidateMemoryGraph(ctx, s, p.Snapshot, a); err != nil {
		return GraphPage{}, err
	}
	return p, nil
}

// ReadMemoryGraphCursor pairs the bounded graph projection with a digest of
// the selected caller's readable heads. A continuation supplies its original
// proof so later session grants cannot add records to the frozen view.
func ReadMemoryGraphCursor(ctx context.Context, s Store, q GraphQuery, a MemoryAccess, prior *GraphReadSnapshot) (GraphPage, error) {
	return ReadMemoryGraph(context.WithValue(ctx, graphCursorKey{}, prior), s, q, a)
}

type graphProof struct {
	id      string
	history bool
}

type graphAliasProof struct{ mention, entity, assignment, label string }

func proofOfAlias(m recallMention) graphAliasProof {
	return graphAliasProof{m.mentionID, m.entity, m.assignment, m.label}
}

// GraphReadSnapshot retains admission and revision proofs, not record bodies.
// Revalidating it does not add newly visible nodes, links or evidence.
type GraphReadSnapshot struct {
	records       []graphProof
	lineages      map[graphProof]string
	details       map[graphProof][sha256.Size]byte
	links         []MemoryLink
	aliases       []graphAliasProof
	sessionDenied map[[sha256.Size]byte]struct{}
	headDigest    [sha256.Size]byte
	validUntil    time.Time
}

func (s *GraphReadSnapshot) HeadDigest() [sha256.Size]byte { return s.headDigest }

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
	w := editorWalk{ctx: context.WithValue(ctx, graphProjectionKey{}, store), r: r, a: access.withGraphPartitionMemo(), heads: map[string]string{}, records: map[graphProof]MemoryRecord{}}
	b, sqlite := r.(*SQLiteBackend)
	var heads map[string]MemoryRecord
	var ids []string
	if sqlite && len(s.lineages) != 0 {
		ids = make([]string, 0, len(s.lineages))
		for _, lineage := range s.lineages {
			ids = append(ids, lineage)
		}
		end := graphtrace.Start(ctx, "storage")
		rows, err := b.memoryEditorHeadBatch(ctx, ids)
		end()
		if err != nil {
			return err
		}
		heads = make(map[string]MemoryRecord, len(rows))
		for _, row := range rows {
			heads[row.LineageID] = row
		}
	}
	for _, p := range s.records {
		var row MemoryRecord
		var err error
		if lineage := s.lineages[p]; heads != nil && lineage != "" {
			row = heads[lineage]
			if row.ID != p.id {
				return ErrGraphReadChanged
			}
			if !w.allowed(row, false) {
				return ErrGraphReadChanged
			}
		} else {
			row, err = w.record(p.id, p.history)
		}
		if err != nil {
			return err
		}
		if row.ID == "" {
			return ErrGraphReadChanged
		}
		if want, ok := s.details[p]; ok {
			got, err := graphCursorRecordDigest(row)
			if err != nil {
				return err
			}
			if got != want {
				return ErrGraphReadChanged
			}
		}
	}
	if len(ids) != 0 {
		// A live admission callback can commit a newer head while checking a
		// different record. Recheck the admitted projection after all such
		// callbacks, without consulting external policy again on stale rows.
		end := graphtrace.Start(ctx, "storage")
		latest, err := b.memoryEditorHeadBatch(ctx, ids)
		end()
		if err != nil {
			return err
		}
		if len(latest) != len(heads) {
			return ErrGraphReadChanged
		}
		for _, row := range latest {
			if want, ok := heads[row.LineageID]; !ok || !reflect.DeepEqual(row, want) || MemoryEditorBlocked(store, row) {
				return ErrGraphReadChanged
			}
		}
	}
	if sqlite {
		ids := make([]string, 0, len(s.links))
		for _, link := range s.links {
			ids = append(ids, link.LinkID)
		}
		end := graphtrace.Start(ctx, "storage")
		revisions, err := b.graphLinkHeadBatch(ctx, ids)
		end()
		if err != nil {
			return err
		}
		for _, link := range s.links {
			if rev, ok := revisions[link.LinkID]; !ok || rev.RevisionID != link.HeadRevisionID {
				return ErrGraphReadChanged
			}
		}
	} else {
		for _, link := range s.links {
			rev, ok, err := r.recallLink(ctx, link)
			if err != nil {
				return err
			}
			if !ok || rev.RevisionID != link.HeadRevisionID {
				return ErrGraphReadChanged
			}
		}
	}
	for _, alias := range s.aliases {
		mentions, err := r.recallMentions(ctx, mentionByID, alias.mention, "", 1)
		if err != nil {
			return err
		}
		if len(mentions) != 1 || proofOfAlias(mentions[0]) != alias {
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
	ctx              context.Context
	r                graphEditorReader
	a                MemoryAccess
	q                GraphQuery
	now              time.Time
	count            int
	rootProof        graphProof
	page             GraphPage
	records          map[graphProof]MemoryRecord
	heads            map[string]string
	entities         map[string]GraphNodeView
	nodes            map[GraphNodeRef]bool
	edges            map[graphEdgeKey]bool
	omittedNodes     map[GraphNodeRef]GraphNodeView
	omittedEdges     map[graphEdgeKey]GraphLinkView
	inducedLinks     map[string]map[LinkKind][]MemoryLink
	inducedRevisions map[string]MemoryLinkRevision
	inducedMentions  map[string]bool
}

func readEditorGraph(ctx context.Context, r graphEditorReader, q GraphQuery, a MemoryAccess) (GraphPage, error) {
	a = a.withGraphPartitionMemo()
	if q.Depth == 0 {
		q.Depth = 1
	}
	if q.Depth < 1 || q.Depth > 3 || (q.IncludeProposed && (a.binding == nil || !a.binding.Operator || !a.binding.Admin)) {
		return GraphPage{}, ErrGraphInvalid
	}
	now := time.Now()
	ctx = context.WithValue(ctx, graphEditorTimeKey{}, now)
	snapshot := &GraphReadSnapshot{details: make(map[graphProof][sha256.Size]byte), lineages: make(map[graphProof]string)}
	prior, cursor := ctx.Value(graphCursorKey{}).(*GraphReadSnapshot)
	walkAccess := a
	if cursor && a.binding != nil && a.binding.SessionAllows != nil {
		binding := *a.binding
		decisions := make(map[string]bool)
		if prior == nil {
			snapshot.sessionDenied = make(map[[sha256.Size]byte]struct{})
		}
		binding.SessionAllows = func(ctx context.Context, session string) bool {
			if allow, ok := decisions[session]; ok {
				return allow
			}
			key := sha256.Sum256([]byte(session))
			if prior != nil {
				if _, denied := prior.sessionDenied[key]; denied {
					return false
				}
			}
			allow := a.binding.SessionAllows(ctx, session)
			decisions[session] = allow
			if !allow && prior == nil {
				snapshot.sessionDenied[key] = struct{}{}
			}
			return allow
		}
		walkAccess = NewMemoryAccess(binding)
	}
	w := editorWalk{ctx: ctx, r: r, q: q, a: walkAccess, now: now, records: map[graphProof]MemoryRecord{}, heads: map[string]string{}, entities: map[string]GraphNodeView{}, nodes: map[GraphNodeRef]bool{}, edges: map[graphEdgeKey]bool{}}
	if err := w.walk(); err != nil {
		return GraphPage{}, err
	}
	if cursor {
		digest, err := graphCursorHeadDigest(ctx, r, walkAccess)
		if err != nil {
			return GraphPage{}, err
		}
		snapshot.headDigest = digest
	}
	// The backend pins one committed view without a writer lock. Check time
	// and external authorization again before projecting it, without cached grants.
	w.a = a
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
	proveNode := func(v GraphNodeView) error {
		history := v.Ref.Kind == "record"
		keep(v.Record.ID, history)
		if v.Record.ID != "" {
			digest, err := graphCursorRecordDigest(v.Record)
			if err != nil {
				return err
			}
			snapshot.details[graphProof{v.Record.ID, history}] = digest
		}
		if v.supportAlias.mention != "" {
			snapshot.aliases = append(snapshot.aliases, v.supportAlias)
		}
		keep(v.supportRecord, false)
		keepEvidence(v.supportEvidence)
		return nil
	}
	proveEdge := func(e GraphLinkView) {
		if e.admissionLink.LinkID != "" {
			snapshot.links = append(snapshot.links, e.admissionLink)
		}
		if e.admissionAlias.mention != "" {
			snapshot.aliases = append(snapshot.aliases, e.admissionAlias)
		}
		keepEvidence(e.admissionEvidence)
		if end := e.Revision.ValidUntil; end != nil && (snapshot.validUntil.IsZero() || end.Before(snapshot.validUntil)) {
			snapshot.validUntil = *end
		}
	}
	for _, v := range w.page.Nodes {
		if err := proveNode(v); err != nil {
			return GraphPage{}, err
		}
	}
	for _, e := range w.page.Edges {
		proveEdge(e)
	}
	for _, v := range w.omittedNodes {
		if err := proveNode(v); err != nil {
			return GraphPage{}, err
		}
	}
	for _, e := range w.omittedEdges {
		proveEdge(e)
		w.page.ObservedOmissions.Evidence += e.EvidenceCount
	}
	w.page.ObservedOmissions.Nodes = len(w.omittedNodes)
	w.page.ObservedOmissions.Edges = len(w.omittedEdges)
	for proof := range needed {
		r := w.records[proof]
		if !w.allowed(r, proof.history) {
			return GraphPage{}, ErrGraphReadChanged
		}
		snapshot.records = append(snapshot.records, proof)
		if !proof.history {
			snapshot.lineages[proof] = r.LineageID
		}
		if !proof.history && r.ValidUntil != nil && (snapshot.validUntil.IsZero() || r.ValidUntil.Before(snapshot.validUntil)) {
			snapshot.validUntil = *r.ValidUntil
		}
	}

	if snapshot.Expired(time.Now()) {
		return GraphPage{}, ErrGraphReadChanged
	}
	w.page.Snapshot = snapshot

	for i := range w.page.Nodes {
		w.page.Nodes[i].Record = RedactMemoryRecord(w.page.Nodes[i].Record)
		w.page.Nodes[i].supportRecord, w.page.Nodes[i].supportEvidence, w.page.Nodes[i].supportAlias = "", nil, graphAliasProof{}
	}
	for i := range w.page.Edges {
		w.page.Edges[i].admissionEvidence, w.page.Edges[i].admissionLink, w.page.Edges[i].admissionAlias = nil, MemoryLink{}, graphAliasProof{}
	}
	return w.page, ctx.Err()
}

func graphCursorRecordDigest(v MemoryRecord) ([sha256.Size]byte, error) {
	wire, err := json.Marshal([]any{v.ID, v.LineageID, v.Type, v.Scope, v.Subject, v.Text, v.Summary,
		v.Tags, v.UpdatedAt, v.Pinned, v.Confidence, hasDurableMetadata(v), v.ValidFrom,
		v.ValidUntil, v.OriginClass, v.Source.Kind, v.Taint})
	return sha256.Sum256(wire), err
}

// Stream the readable head set in lineage order without retaining a second
// set of records in the cursor. A readable new head changes the cursor epoch
// even when its lineage is outside the selected root's bounded traversal.
func graphCursorHeadDigest(ctx context.Context, r MemoryEditorStore, a MemoryAccess) ([sha256.Size]byte, error) {
	var digest [sha256.Size]byte
	h := sha256.New()
	enc := json.NewEncoder(h)
	p, _ := ctx.Value(graphProjectionKey{}).(Store)
	filter := GraphRecordFilter{Limit: 128, headKeys: true}
	a = a.ForHistory(false)
	for {
		end := graphtrace.Start(ctx, "storage")
		rows, err := r.MemoryEditorPage(ctx, filter)
		end()
		if err != nil {
			return digest, err
		}
		for _, v := range rows {
			filter.AfterLineageID = v.LineageID
			end := graphtrace.Start(ctx, "visibility")
			allowed := !MemoryEditorBlocked(p, v) && a.allowsBinding(ctx, v)
			end()
			if !allowed {
				continue
			}
			if err := enc.Encode([2]string{v.LineageID, v.ID}); err != nil {
				return digest, err
			}
		}
		if len(rows) < filter.Limit {
			copy(digest[:], h.Sum(nil))
			return digest, ctx.Err()
		}
	}
}

func (w *editorWalk) tick() error {
	w.count++
	if w.count > editorCandidates {
		return ErrGraphResourceLimit
	}
	return w.ctx.Err()
}
func (w *editorWalk) allowed(r MemoryRecord, history bool) bool {
	defer graphtrace.Start(w.ctx, "visibility")()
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
			best = GraphNodeView{Ref: GraphNodeRef{"entity", id}, EntityType: m.entityKind, Label: m.label, supportRecord: r.ID, supportEvidence: m.evidence, supportAlias: proofOfAlias(m)}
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
		w.omitNode(v)
		return false
	}
	delete(w.omittedNodes, v.Ref)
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
		w.omitEdge(e)
		return
	}
	delete(w.omittedEdges, k)
	w.edges[k] = true
	w.page.Edges = append(w.page.Edges, e)
}
func (w *editorWalk) omitNode(v GraphNodeView) {
	w.page.Truncated = true
	if w.q.countOmissions && !w.nodes[v.Ref] {
		if w.omittedNodes == nil {
			w.omittedNodes = map[GraphNodeRef]GraphNodeView{}
		}
		w.omittedNodes[v.Ref] = v
	}
}

func (w *editorWalk) omitEdge(e GraphLinkView) {
	w.page.Truncated = true
	k := graphEdgeKey{e.Kind, e.Revision.LinkID}
	if w.q.countOmissions && !w.edges[k] {
		if w.omittedEdges == nil {
			w.omittedEdges = map[graphEdgeKey]GraphLinkView{}
		}
		w.omittedEdges[k] = e
	}
}

func (w *editorWalk) links(id string, kind LinkKind, both bool, visit func(MemoryLink) (bool, error)) error {
	if w.inducedLinks != nil && !both {
		for _, l := range w.inducedLinks[id][kind] {
			if err := w.tick(); err != nil {
				return err
			}
			if more, err := visit(l); !more || err != nil {
				return err
			}
		}
		return nil
	}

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
func graphLinkRevisionVisible(r MemoryLinkRevision, includeProposed bool, now time.Time) bool {
	return (r.State == LinkActive || (includeProposed && r.State == LinkProposed)) &&
		(r.ValidFrom == nil || !now.Before(*r.ValidFrom)) && (r.ValidUntil == nil || now.Before(*r.ValidUntil))
}

func (w *editorWalk) link(l MemoryLink, r MemoryLinkRevision) (GraphLinkView, bool, error) {
	if !graphLinkRevisionVisible(r, w.q.IncludeProposed, w.now) {
		return GraphLinkView{}, false, nil
	}
	ids, n, ok, err := w.evidence(l.PartitionKey, r.Provenance.Evidence)
	if !ok {
		return GraphLinkView{}, false, err
	}
	originalEvidence := r.Provenance.Evidence
	r.Provenance.Evidence = nil
	r.Provenance.AssertionKey, r.Provenance.Provider, r.Provenance.ModelVersion = "", "", ""
	return GraphLinkView{Source: GraphNodeRef{"lineage", l.SrcLineageID}, Target: GraphNodeRef{"lineage", l.DstLineageID}, Kind: l.Kind, Revision: r, EvidenceIDs: ids, EvidenceCount: n, admissionEvidence: originalEvidence, admissionLink: l}, true, nil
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
			w.omitNode(other)
			w.omitEdge(e)
			capped = true
			return false, nil
		}
		admitted[other.Ref] = true
		if w.addNode(other) {
			w.addEdge(e)
		} else {
			w.omitEdge(e)
		}
		return true, nil
	}
	for _, k := range editorKinds {
		selected := len(w.q.LinkKinds) == 0 || slices.Contains(w.q.LinkKinds, k)
		if !selected && !(induced && k == LinkMentions) {
			continue
		}
		if k == LinkMentions {
			if induced && w.inducedMentions != nil && !w.inducedMentions[v.Record.ID] {
				continue
			}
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
				return join(other, GraphLinkView{Source: line.Ref, Target: entity.Ref, Kind: k, EvidenceIDs: ids, EvidenceCount: n, admissionEvidence: m.evidence, admissionAlias: proofOfAlias(m), Revision: MemoryLinkRevision{LinkID: m.mentionID, RevisionID: m.assignment, State: LinkActive, Confidence: m.confidence, Provenance: p}})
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
				rev, ok, err := w.inducedRevision(l)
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
func (w *editorWalk) inducedRevision(l MemoryLink) (MemoryLinkRevision, bool, error) {
	if w.inducedRevisions == nil {
		return w.r.recallLink(w.ctx, l)
	}
	rev, found := w.inducedRevisions[l.LinkID]
	return rev, found && rev.RevisionID == l.HeadRevisionID, nil
}

func (w *editorWalk) loadInducedCandidates(b *SQLiteBackend) error {
	ids, versions := make([]string, 0, len(w.page.Nodes)), make([]string, 0, len(w.page.Nodes))
	for _, v := range w.page.Nodes {
		ids = append(ids, v.Ref.ID)
		versions = append(versions, v.Record.ID)
	}
	kinds := w.q.LinkKinds
	if len(kinds) == 0 {
		kinds = editorKinds
	}
	end := graphtrace.Start(w.ctx, "storage")
	links, mentions, err := b.graphInducedCandidates(w.ctx, ids, versions, kinds, editorCandidates-w.count)
	end()
	if err != nil {
		return err
	}
	w.inducedMentions = mentions
	w.inducedLinks = make(map[string]map[LinkKind][]MemoryLink)
	var revisions []string
	for _, l := range links {
		byKind := w.inducedLinks[l.SrcLineageID]
		if byKind == nil {
			byKind = make(map[LinkKind][]MemoryLink)
			w.inducedLinks[l.SrcLineageID] = byKind
		}
		byKind[l.Kind] = append(byKind[l.Kind], l)
		if w.nodes[GraphNodeRef{"lineage", l.DstLineageID}] {
			revisions = append(revisions, l.LinkID)
		}
	}
	for _, byKind := range w.inducedLinks {
		for _, links := range byKind {
			slices.SortFunc(links, func(a, b MemoryLink) int { return strings.Compare(a.LinkID, b.LinkID) })
		}
	}
	end = graphtrace.Start(w.ctx, "storage")
	w.inducedRevisions, err = b.graphLinkHeadBatch(w.ctx, revisions)
	end()
	return err
}

func (w *editorWalk) induced() error {
	filter := GraphRecordFilter{}
	if b, ok := w.r.(*SQLiteBackend); ok && (len(w.q.Records.Tags) > 0 || len(w.q.Records.Scopes) > 0) {
		filter.Tags = w.q.Records.Tags
		for _, scope := range w.q.Records.Scopes {
			filter.Scopes = append(filter.Scopes, strings.ToLower(strings.TrimSpace(scope)))
		}
		// Type matching is deliberately left to the existing Go predicate,
		// including older stored values with noncanonical case or spacing.
		var err error
		end := graphtrace.Start(w.ctx, "storage")
		filter.beforeLineageID, err = b.graphSelectorEnd(w.ctx)
		end()
		if err != nil {
			return err
		}
	}
	stoppedAtNodeLimit := false
	err := scanRecallPages(w.ctx.Err, func(after string, n int) ([]MemoryRecord, error) {
		defer graphtrace.Start(w.ctx, "storage")()
		filter.AfterLineageID, filter.Limit = after, n
		return w.r.MemoryEditorPage(w.ctx, filter)
	}, func(r MemoryRecord) string { return r.LineageID }, func(r MemoryRecord) (bool, error) {
		if err := w.tick(); err != nil {
			return false, err
		}
		if !w.matches(r) || !w.allowed(r, false) {
			return true, nil
		}
		// The ordered page already supplies the current head in this pinned
		// authority view. External admission and the forget fence still apply.
		w.heads[r.LineageID] = r.ID
		w.records[graphProof{r.ID, false}] = r
		added := w.addNode(graphRecordNode("lineage", r, false))
		stoppedAtNodeLimit = !added
		return added, nil
	})
	if err != nil {
		return err
	}
	if filter.beforeLineageID != "" && !stoppedAtNodeLimit {
		return ErrGraphResourceLimit
	}
	if b, ok := w.r.(*SQLiteBackend); ok && len(w.page.Nodes) > 0 {
		if err := w.loadInducedCandidates(b); err != nil {
			return err
		}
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
	rows, err := b.graphEditorDB(ctx).QueryContext(ctx, `SELECT id FROM memory_records WHERE lineage_id=? AND id>? ORDER BY id LIMIT ?`, lineage, after, limit)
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
	s := g.graphEditorSnapshot(ctx)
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
