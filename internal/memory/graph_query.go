package memory

import (
	"context"
	"errors"
	"slices"
	"sort"
	"strings"
	"time"
)

const (
	MemoryQueryGraph      = "graph"
	graphRecallBudget     = 1500 * time.Millisecond
	graphRecallReserve    = 50 * time.Millisecond
	graphRecordSeeds      = 16
	graphEntitySeeds      = 8
	graphFanout           = 16
	graphNodeLimit        = 128
	graphTransitionLimit  = 256
	graphReadBatch        = 16
	graphRawPerNode       = 64
	graphRawLimit         = 1024
	graphVectorCandidates = 64
)

type MemoryGraphRecallExplanation struct {
	Depth          int    `json:"depth"`
	VectorStatus   string `json:"vector_status"`
	DegradedReason string `json:"degraded_reason,omitempty"`
	Truncated      bool   `json:"truncated"`
}

type MemoryGraphPath struct {
	Seed      string  `json:"seed"`
	Hops      int     `json:"hops"`
	Base      float64 `json:"base"`
	PathScore float64 `json:"path_score"`
}

// Raw storage reads are bounded; consumers must admit all records and evidence.
type graphRecallReader interface {
	MemoryEditorStore
	recallRecord(context.Context, string) (MemoryRecord, bool, error)
	recallLexical(context.Context, MemoryQuery, string, QueryIntent, time.Time) ([]memoryRankedRecord, error)
	recallLinks(context.Context, string, LinkKind, bool, string, int) ([]MemoryLink, error)
	recallLink(context.Context, MemoryLink) (MemoryLinkRevision, bool, error)
	recallMentions(context.Context, recallMentionSelector, string, string, int) ([]recallMention, error)
}
type recallMentionSelector uint8

const (
	mentionByRecord recallMentionSelector = iota
	mentionByEntity
	mentionByLabel
	mentionByID
)

type recallMention struct {
	key, mentionID, record, entity, partition string
	confidence                                float64
	label, assignment                         string
	entityKind                                EntityKind
	provenance                                GraphProvenance
	evidence                                  []GraphEvidence
}
type recallVectorSource func(context.Context, MemoryQuery, string, int) ([]memoryVectorCandidate, error)
type graphRecallClockKey struct{}

// RecallGraphPrompt returns only successful graph-lane hits, with their
// daemon-only session attribution. Public explain cards redact that field.
func RecallGraphPrompt(ctx context.Context, store Store, q MemoryQuery) ([]IndexedMemory, error) {
	access, ok := MemoryAccessFromContext(ctx)
	if !ok {
		return nil, ErrGraphForbidden
	}
	q.Mode, q.GraphDepth = MemoryQueryGraph, 1
	// Slots and rendered token budget are enforced after prompt dedupe.
	q.TokenBudget, q.Limit = 0, 50
	out, err := ExplainAdmittedMemory(WithMemoryAccess(ctx, access.ForPrompt()), store, q)
	if err != nil || out.Graph == nil || out.Graph.DegradedReason != "" {
		return nil, err
	}
	return out.graphPromptItems, nil
}

func explainGraphRecall(parent context.Context, reader graphRecallReader, q MemoryQuery, vectors recallVectorSource) (MemoryQueryExplanation, error) {
	access, ok := MemoryAccessFromContext(parent)
	if !ok || access.binding == nil {
		return MemoryQueryExplanation{}, ErrGraphForbidden
	}
	access = access.ForHistory(false)
	if q.GraphDepth < 0 || q.GraphDepth > 2 {
		return MemoryQueryExplanation{}, invalidGraph("graph_depth must be 1 or 2")
	}
	depth := 1
	if q.GraphDepth == 2 && !access.binding.Prompt {
		depth = 2
	}
	now := time.Now
	if clock, ok := parent.Value(graphRecallClockKey{}).(func() time.Time); ok {
		now = clock
	}
	start := now()
	hard, stop := context.WithTimeout(parent, graphRecallBudget)
	defer stop()
	ctx, cancel := context.WithTimeout(hard, graphRecallBudget-graphRecallReserve)
	defer cancel()
	routed, intent := applyQueryIntentRouting(q)
	q = normalizeMemoryQuery(routed)
	search := strings.TrimSpace(intent.SearchQuery)
	if search == "" {
		search = q.Query
	}
	report := &MemoryGraphRecallExplanation{Depth: depth, VectorStatus: "not_configured"}
	if vectors != nil {
		report.VectorStatus = "not_attempted"
	}
	out := MemoryQueryExplanation{Query: q.Query, SearchQuery: search, Mode: q.Mode, Intent: intent, Graph: report,
		Filters: map[string]any{"scope": q.Scopes, "types": q.Types, "tags": q.Tags}, Weights: normalizeRankingWeights(q.RankingWeights),
		TokenBudget: q.TokenBudget, CandidateSet: MemoryCandidateSetSummary{CandidateLimit: graphRecordSeeds, ReturnedLimit: q.Limit, VectorEnabled: vectors != nil}}
	store, _ := ctx.Value(admittedQueryStoreKey{}).(Store)
	walk := recallWalk{ctx: ctx, access: access, store: store, reader: reader, q: q, now: start, depth: depth,
		working: func() error {
			if err := ctx.Err(); err != nil {
				return err
			}
			if !now().Before(start.Add(graphRecallBudget - graphRecallReserve)) {
				return context.DeadlineExceeded
			}
			return nil
		}, best: make(map[recallNode]*recallPath), shortest: make(map[recallNode]int), records: make(map[string]MemoryRecord), admittedRecords: make(map[string]MemoryRecord), fanout: make(map[recallNode][]recallStep)}
	var lexical []memoryRankedRecord
	degraded := func(reason string, err error) (MemoryQueryExplanation, error) {
		if parent.Err() != nil {
			return MemoryQueryExplanation{}, parent.Err()
		}
		report.DegradedReason = reason
		report.Truncated = report.Truncated || reason == "deadline" || errors.Is(err, context.DeadlineExceeded) || walk.working() != nil
		// Reserve time to re-admit cached lexical results without running a
		// new search or delivering data after an overlapping revoke/forget.
		safe := lexical[:0]
		check := walk
		check.ctx, check.working = hard, hard.Err
		check.admittedRecords = make(map[string]MemoryRecord)
		for _, item := range lexical {
			r, ok, err := check.admitted(item.Record.ID)
			if err != nil {
				break
			}
			if ok {
				item.Record = r
				safe = append(safe, item)
			}
		}
		if err := parent.Err(); err != nil {
			return MemoryQueryExplanation{}, err
		}
		return finishGraphRecall(out, q, safe), nil
	}
	stopped := func(err error) (MemoryQueryExplanation, error) {
		if errors.Is(err, context.DeadlineExceeded) || walk.working() != nil {
			return degraded("deadline", err)
		}
		return degraded("graph_unavailable", err)
	}
	if search != "" {
		candidates, err := reader.recallLexical(ctx, q, search, intent, start)
		if err != nil {
			return stopped(err)
		}
		for _, item := range candidates {
			if len(lexical) >= max(graphRecordSeeds, q.Limit) {
				break
			}
			if err := walk.working(); err != nil {
				return stopped(err)
			}
			r, ok, err := walk.record(item.Record.ID)
			if err != nil {
				return stopped(err)
			}
			if ok {
				item.Record = r
				lexical = append(lexical, item)
			}
		}
	}
	out.CandidateSet.Candidates = min(len(lexical), graphRecordSeeds)
	ranks := make(map[string]float64, graphRecordSeeds)
	seeds := lexical[:min(len(lexical), graphRecordSeeds)]
	low, high := 1.0, 0.0
	for _, seed := range seeds {
		v := BM25RankToScore(seed.Rank)
		low = min(low, v)
		high = max(high, v)
	}
	for _, seed := range seeds {
		r := seed.Record
		ranks[r.LineageID] = seed.Rank
		strength := 1.0 // Equal-scoring lexical seeds share full strength.
		if high > low {
			strength = (BM25RankToScore(seed.Rank) - low) / (high - low)
		}
		walk.enqueue(recallPath{node: recallNode{id: r.LineageID}, seed: "lexical", score: strength})
	}
	if vectors != nil && search != "" {
		candidates, err := vectors(ctx, q, search, graphVectorCandidates)
		if err != nil || walk.working() != nil {
			report.VectorStatus = "unavailable"
			out.CandidateSet.VectorFallback = true
			return degraded("embeddings_unavailable", err)
		}
		report.VectorStatus = "available"
		for _, candidate := range candidates[:min(len(candidates), graphVectorCandidates)] {
			if out.CandidateSet.VectorCandidates == graphRecordSeeds {
				break
			}
			r, ok, err := walk.record(candidate.Record.ID)
			if err != nil {
				return stopped(err)
			}
			if ok {
				out.CandidateSet.VectorCandidates++
				walk.enqueue(recallPath{node: recallNode{id: r.LineageID}, seed: "vector", score: clamp01(candidate.Similarity)})
			}
		}
	}
	if err := walk.seedEntities(); err != nil {
		return stopped(err)
	}
	if len(walk.best) == 0 {
		return degraded("no_graph_seeds", nil)
	}
	if err := walk.expand(); err != nil {
		return stopped(err)
	}
	// One fresh authorization pass over the selected paths. Endpoints
	// often repeat as edge evidence and as ancestors of many results.
	clear(walk.admittedRecords)
	ranked := make([]memoryRankedRecord, 0, len(walk.best))
	for node, path := range walk.best {
		if node.entity {
			continue
		}
		r, ok, err := walk.head(node.id)
		if err != nil {
			return stopped(err)
		}
		if !ok || r.ID != path.record {
			continue
		}
		// Re-admit every record on the selected path, not only the result.
		ok, err = walk.pathCurrent(path)
		if err != nil {
			return stopped(err)
		}
		if !ok {
			continue
		}
		var lexicalRank []float64
		if rank, ok := ranks[node.id]; ok {
			lexicalRank = []float64{rank}
		}
		item := rankMemoryRecords([]MemoryRecord{r}, lexicalRank, q, intent, start)[0]
		item.Why.Graph = &MemoryGraphPath{Seed: path.seed, Hops: path.depth, Base: item.Score, PathScore: path.score}
		item.Score = 0.75*item.Score + 0.25*path.score
		ranked = append(ranked, item)
	}
	sort.Slice(ranked, func(i, j int) bool {
		if ranked[i].Score != ranked[j].Score {
			return ranked[i].Score > ranked[j].Score
		}
		return ranked[i].Record.LineageID < ranked[j].Record.LineageID
	})
	report.Truncated = walk.truncated || len(ranked) > q.Limit
	if err := walk.working(); err != nil {
		return stopped(err)
	}
	result := finishGraphRecall(out, q, ranked)
	if err := walk.working(); err != nil {
		return stopped(err)
	}
	return result, nil
}

func finishGraphRecall(out MemoryQueryExplanation, q MemoryQuery, ranked []memoryRankedRecord) MemoryQueryExplanation {
	if q.MMR != nil && q.MMR.Enabled && out.Graph.DegradedReason == "" {
		ranked = MMRRerank(ranked, *q.MMR)
	}
	cards := make([]MemoryCard, 0, min(len(ranked), q.Limit))
	for _, item := range ranked[:min(len(ranked), q.Limit)] {
		card := MemoryCardFromRecord(RedactMemoryRecord(item.Record), item.Score, q.IncludeSources)
		if q.IncludeDebug || item.Why.Graph != nil {
			why := item.Why
			card.Why = &why
		}
		cards = append(cards, card)
	}
	used := 0
	n := 0
	for _, card := range cards {
		cost := EstimateMemoryCardsTokenCost([]MemoryCard{card})
		if q.TokenBudget > 0 && used+cost > q.TokenBudget {
			out.Graph.Truncated = true
			break
		}
		n++
		used += cost
	}
	cards = cards[:n]
	out.TokenCost = used
	out.Results = cards
	out.ResultCount = len(cards)
	if out.Graph.DegradedReason == "" {
		out.graphPromptItems = make([]IndexedMemory, 0, len(cards))
		for _, item := range ranked[:len(cards)] {
			out.graphPromptItems = append(out.graphPromptItems, indexedMemoryFromDoc(item.Record.ToDoc()))
		}
	}
	return out
}

func recallMatches(r MemoryRecord, q MemoryQuery) bool {
	return r.LineageID != "" && r.PartitionKey != "" && matchesFilter(r.Scope, q.Scopes) && matchesFilter(r.Type, q.Types) &&
		(q.SessionID == "" || (r.Scope != MemoryRecordScopeSession && r.Scope != MemoryRecordScopeLocal) || r.Source.SessionID == q.SessionID) &&
		!slices.ContainsFunc(q.Tags, func(tag string) bool { return !slices.Contains(r.Tags, tag) && !slices.Contains(r.Keywords, tag) })
}

type recallNode struct {
	id     string
	entity bool
}
type recallPath struct {
	node         recallNode
	record, seed string
	depth        int
	score        float64
	previous     *recallPath
	verify       func() (bool, error)
}
type recallStep struct {
	node       recallNode
	confidence float64
	verify     func() (bool, error)
}
type recallWalk struct {
	ctx             context.Context
	access          MemoryAccess
	store           Store
	reader          graphRecallReader
	q               MemoryQuery
	now             time.Time
	depth           int
	working         func() error
	best            map[recallNode]*recallPath
	shortest        map[recallNode]int
	records         map[string]MemoryRecord
	admittedRecords map[string]MemoryRecord
	fanout          map[recallNode][]recallStep
	queue           []*recallPath
	transitions     int
	rawRows         int
	truncated       bool
}

func (w *recallWalk) admitted(id string) (MemoryRecord, bool, error) {
	if err := w.working(); err != nil {
		return MemoryRecord{}, false, err
	}
	if r, ok := w.admittedRecords[id]; ok {
		return r, !MemoryEditorBlocked(w.store, r), nil
	}
	r, ok, err := readAdmittedMemory(w.ctx, w.access, id, w.reader.recallRecord, w.reader, func(r MemoryRecord) bool {
		return MemoryEditorBlocked(w.store, r) || !recallMatches(r, w.q)
	})
	if ok && err == nil {
		w.admittedRecords[id] = r
	}
	return r, ok, err
}
func (w *recallWalk) record(id string) (MemoryRecord, bool, error) {
	r, ok, err := w.admitted(id)
	if ok {
		w.records[r.LineageID] = r
	}
	return r, ok, err
}
func (w *recallWalk) head(id string) (MemoryRecord, bool, error) {
	if err := w.working(); err != nil {
		return MemoryRecord{}, false, err
	}
	if r, ok := w.records[id]; ok {
		return w.admitted(r.ID)
	}
	r, ok, err := w.reader.MemoryEditorHead(w.ctx, id)
	if !ok || err != nil {
		return r, ok, err
	}
	return w.record(r.ID)
}
func (w *recallWalk) evidence(partition string, evidence []GraphEvidence) (bool, error) {
	for _, e := range evidence {
		r, ok, err := w.admitted(e.RecordID)
		if !ok || err != nil || r.PartitionKey != partition {
			return false, err
		}
	}
	return true, nil
}
func (w *recallWalk) pathCurrent(p *recallPath) (bool, error) {
	for ; p != nil; p = p.previous {
		if p.record != "" {
			if _, ok, err := w.admitted(p.record); !ok || err != nil {
				return false, err
			}
		}
		if p.verify != nil {
			if ok, err := p.verify(); !ok || err != nil {
				return false, err
			}
		}
	}
	return true, nil
}
func (w *recallWalk) enqueue(p recallPath) {
	old := w.best[p.node]
	if old != nil && p.score <= old.score {
		return
	}
	if old == nil && len(w.best) >= graphNodeLimit {
		w.truncated = true
		return
	}
	if !p.node.entity {
		p.record = w.records[p.node.id].ID
	}
	w.best[p.node] = &p
	if d, ok := w.shortest[p.node]; !ok || p.depth <= d {
		w.shortest[p.node] = p.depth
		w.queue = append(w.queue, &p)
	}
}

// scanRecallPages closes storage rows before calling admission, which can
// re-enter the authority. Raw rejects do not consume the admitted fan-out.
func scanRecallPages[T any](check func() error, read func(string, int) ([]T, error), key func(T) string, visit func(T) (bool, error)) error {
	after := ""
	for {
		if err := check(); err != nil {
			return err
		}
		rows, err := read(after, graphReadBatch)
		if err != nil {
			return err
		}
		for _, row := range rows {
			if err := check(); err != nil {
				return err
			}
			if more, err := visit(row); !more || err != nil {
				return err
			}
			after = key(row)
		}
		if len(rows) < graphReadBatch {
			return nil
		}
	}
}
func (w *recallWalk) countRaw(perNode *int) bool {
	if *perNode >= graphRawPerNode || w.rawRows >= graphRawLimit {
		w.truncated = true
		return false
	}
	*perNode++
	w.rawRows++
	return true
}

func (w *recallWalk) mentions(selector recallMentionSelector, id string, visit func(recallMention) (bool, error)) error {
	return scanRecallPages(w.working, func(after string, n int) ([]recallMention, error) {
		return w.reader.recallMentions(w.ctx, selector, id, after, n)
	}, func(m recallMention) string { return m.key }, visit)
}
func (w *recallWalk) admitMention(m recallMention) (MemoryRecord, bool, error) {
	r, ok, err := w.record(m.record)
	if !ok || err != nil || r.PartitionKey != m.partition {
		return MemoryRecord{}, false, err
	}
	ok, err = w.evidence(m.partition, m.evidence)
	return r, ok, err
}
func (w *recallWalk) mentionProof(m recallMention) func() (bool, error) {
	return func() (bool, error) {
		rows, err := w.reader.recallMentions(w.ctx, mentionByID, m.mentionID, "", 1)
		if err != nil || len(rows) == 0 || rows[0].entity != m.entity || rows[0].record != m.record {
			return false, err
		}
		_, ok, err := w.admitMention(rows[0])
		return ok, err
	}
}
func (w *recallWalk) seedEntities() error {
	words := strings.Fields(graphNormalizeLabel(w.q.Query))
	seen, entities := map[string]bool{}, map[string]bool{}
	inspected := map[string]int{}
	raw := 0
	for size := len(words); size > 0; size-- {
		for i := 0; i+size <= len(words); i++ {
			if err := w.working(); err != nil {
				return err
			}
			label := strings.Trim(strings.Join(words[i:i+size], " "), ".,;:?!\"'()[]{}")
			if label == "" || seen[label] {
				continue
			}
			seen[label] = true
			err := w.mentions(mentionByLabel, label, func(m recallMention) (bool, error) {
				if !w.countRaw(&raw) {
					return false, nil
				}
				if entities[m.entity] || inspected[m.entity] >= graphFanout {
					return true, nil
				}
				inspected[m.entity]++
				_, ok, err := w.admitMention(m)
				if !ok || err != nil {
					return err == nil, err
				}
				if len(entities) == graphEntitySeeds {
					w.truncated = true
					return false, nil
				}
				entities[m.entity] = true
				w.enqueue(recallPath{node: recallNode{id: m.entity, entity: true}, seed: "entity", score: 1, verify: w.mentionProof(m)})
				return true, nil
			})
			if err != nil {
				return err
			}
			if len(entities) == graphEntitySeeds || raw >= graphRawPerNode {
				return nil
			}
		}
	}
	return nil
}

var recallLinkKinds = []LinkKind{LinkCausedBy, LinkDerivedFrom, LinkPartOf, LinkRefines, LinkRelatedTo, LinkSupports}

func (w *recallWalk) expand() error {
	for i := 0; i < len(w.queue); i++ {
		p := w.queue[i]
		if err := w.working(); err != nil {
			return err
		}
		if p.depth == w.depth || w.shortest[p.node] != p.depth {
			continue
		}
		// A later path of equal depth replaces this weaker queue entry.
		if best := w.best[p.node]; best.depth == p.depth && best != p {
			continue
		}
		ok, err := w.pathCurrent(p)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		steps, ok := w.fanout[p.node]
		if !ok {
			steps, err = w.neighbours(p.node)
			if err != nil {
				return err
			}
			w.fanout[p.node] = steps
		}
		for _, step := range steps {
			w.enqueue(recallPath{node: step.node, seed: p.seed, depth: p.depth + 1, score: p.score * step.confidence * 0.6, previous: p, verify: step.verify})
		}
	}
	return nil
}

func (w *recallWalk) neighbours(node recallNode) ([]recallStep, error) {
	var steps []recallStep
	raw := 0
	if w.transitions >= graphTransitionLimit {
		w.truncated = true
		return nil, nil
	}
	add := func(next recallNode, confidence float64, verify func() (bool, error)) (bool, error) {
		steps = append(steps, recallStep{next, confidence, verify})
		w.transitions++
		more := len(steps) < graphFanout && w.transitions < graphTransitionLimit
		w.truncated = w.truncated || !more
		return more, nil
	}
	selector, id := mentionByEntity, node.id
	if !node.entity {
		root, ok, err := w.head(node.id)
		if !ok || err != nil {
			return nil, err
		}
		id, selector = root.ID, mentionByRecord
		for _, kind := range recallLinkKinds {
			for _, incoming := range []bool{false, true} {
				err := scanRecallPages(w.working, func(after string, n int) ([]MemoryLink, error) {
					return w.reader.recallLinks(w.ctx, node.id, kind, incoming, after, n)
				}, func(l MemoryLink) string { return l.LinkID }, func(l MemoryLink) (bool, error) {
					if !w.countRaw(&raw) {
						return false, nil
					}
					other := l.DstLineageID
					if incoming {
						other = l.SrcLineageID
					}
					if other == node.id || root.PartitionKey != l.PartitionKey {
						return true, nil
					}
					rev, ok, err := w.reader.recallLink(w.ctx, l)
					if !ok || err != nil {
						return err == nil, err
					}
					if rev.State != LinkActive || (rev.ValidFrom != nil && w.now.Before(*rev.ValidFrom)) || (rev.ValidUntil != nil && !w.now.Before(*rev.ValidUntil)) || rev.Taint != (MemoryTaint{}) {
						return true, nil
					}
					r, ok, err := w.head(other)
					if !ok || err != nil || r.PartitionKey != l.PartitionKey {
						return err == nil, err
					}
					ok, err = w.evidence(l.PartitionKey, rev.Provenance.Evidence)
					if !ok || err != nil {
						return err == nil, err
					}
					return add(recallNode{id: other}, rev.Confidence, func() (bool, error) {
						_, ok, err := w.reader.recallLink(w.ctx, l)
						if !ok || err != nil {
							return false, err
						}
						return w.evidence(l.PartitionKey, rev.Provenance.Evidence)
					})
				})
				if err != nil || len(steps) >= graphFanout || w.transitions >= graphTransitionLimit || raw >= graphRawPerNode || w.rawRows >= graphRawLimit {
					return steps, err
				}
			}
		}
	}
	// A mention is one record↔entity hop, never a record↔record shortcut.
	inspected := 0
	err := w.mentions(selector, id, func(m recallMention) (bool, error) {
		if !w.countRaw(&raw) {
			return false, nil
		}
		if node.entity && inspected == graphFanout {
			w.truncated = true
			return false, nil
		}
		inspected++
		r, ok, err := w.admitMention(m)
		if !ok || err != nil {
			return err == nil, err
		}
		next := recallNode{id: m.entity, entity: true}
		if node.entity {
			next = recallNode{id: r.LineageID}
		}
		return add(next, m.confidence, w.mentionProof(m))
	})
	return steps, err
}
