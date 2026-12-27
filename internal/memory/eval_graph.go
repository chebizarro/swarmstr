package memory

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// GraphEvalRun contains authored fixture evidence, not live provider scores.
type GraphEvalRun struct {
	Resolution GraphEvalResolution         `json:"entity_resolution"`
	Predicates map[LinkKind]GraphEvalScore `json:"predicates"`
	Recall     []GraphEvalRecall           `json:"recall"`
	Latency    []GraphEvalLatency          `json:"latency_by_hub_degree"`
}

type GraphEvalRecall struct {
	Backend                string  `json:"backend"`
	RecallAt5              float64 `json:"multi_hop_recall_at_5"`
	RecallAt10             float64 `json:"multi_hop_recall_at_10"`
	LexicalFoundAnswer     bool    `json:"lexical_found_answer"`
	UnreviewedInjections   int     `json:"unreviewed_edge_injections"`
	UnauthorizedInjections int     `json:"unauthorized_edge_injections"`
	HiddenPathLeakage      int     `json:"hidden_path_leakage"`
	TokenCapPassed         bool    `json:"token_cap_passed"`
	DeadlinePassed         bool    `json:"deadline_passed"`
}

func (r GraphEvalRecall) Passed() bool {
	return r.RecallAt5 == 1 && r.RecallAt10 == 1 && !r.LexicalFoundAnswer && r.UnreviewedInjections == 0 && r.UnauthorizedInjections == 0 && r.HiddenPathLeakage == 0 && r.TokenCapPassed && r.DeadlinePassed
}

type GraphEvalLatency struct {
	Backend         string  `json:"backend"`
	HubDegree       int     `json:"hub_degree"`
	Samples         int     `json:"samples"`
	DegradedSamples int     `json:"degraded_samples"`
	P95LatencyMS    float64 `json:"p95_latency_ms"`
}

// RunGraphMemoryEvals uses disposable authorities, never the caller's profile.
func RunGraphMemoryEvals(ctx context.Context) (GraphEvalRun, error) {
	var run GraphEvalRun
	var err error
	run.Resolution, run.Predicates, err = evalGraphEnrichment()
	if err != nil {
		return run, err
	}
	root, err := os.MkdirTemp("", "metiq-graph-eval-*")
	if err != nil {
		return run, err
	}
	defer os.RemoveAll(root)
	for _, backend := range []string{"json", "sqlite"} {
		r, err := runGraphRecallEval(ctx, root, backend)
		if err != nil {
			return run, fmt.Errorf("%s recall: %w", backend, err)
		}
		run.Recall = append(run.Recall, r)
		degrees := []int{16, 128}
		if backend == "sqlite" {
			degrees = append(degrees, 10000)
		}
		for _, degree := range degrees {
			l, err := runGraphLatencyEval(ctx, root, backend, degree)
			if err != nil {
				return run, fmt.Errorf("%s degree %d: %w", backend, degree, err)
			}
			run.Latency = append(run.Latency, l)
		}
	}
	return run, nil
}

type graphEvalAuthority interface {
	GraphStore
	graphRecallReader
	ExplainMemoryQuery(context.Context, MemoryQuery) (MemoryQueryExplanation, error)
	Close() error
}

type graphEvalFixture struct {
	graphEvalAuthority
	binding PartitionBinding
	actor   GraphActor
}

func openGraphEvalFixture(ctx context.Context, root, backend, name string) (graphEvalFixture, error) {
	binding := PartitionBinding{OwnerPubKey: "79be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798", AgentID: "eval", SessionID: "visible"}
	part, err := binding.Key(MemoryRecordScopeUser)
	if err != nil {
		return graphEvalFixture{}, err
	}
	var store graphEvalAuthority
	if backend == "sqlite" {
		store, err = OpenSQLiteBackendWithRecoveryOptions(filepath.Join(root, name+".sqlite"), SQLiteRecoveryOptions{BackupEnabledSet: true})
	} else {
		store, err = OpenJSONGraph(ctx, filepath.Join(root, name+".json"), JSONGraphLegacySources{})
	}
	return graphEvalFixture{store, binding, GraphActor{ID: "agent:eval", AgentID: "eval", PartitionKey: part, Now: time.Now().UTC().Add(-time.Hour)}}, err
}

func (f graphEvalFixture) access(ctx context.Context, prompt bool) context.Context {
	return WithMemoryAccess(ctx, NewMemoryAccess(AccessBinding{PartitionBinding: f.binding, Prompt: prompt,
		SessionAllows: func(_ context.Context, id string) bool { return id != "hidden" }}))
}

func (f graphEvalFixture) record(ctx context.Context, id, text, session string) (MemoryRecord, error) {
	m, actor := f.recordMutation(id, text, session)
	_, err := f.ApplyGraphMutation(ctx, m, actor)
	if err != nil {
		return MemoryRecord{}, err
	}
	r, ok, err := f.recallRecord(ctx, id)
	if err == nil && !ok {
		err = fmt.Errorf("fixture record %q not found", id)
	}
	return r, err
}

func (f graphEvalFixture) recordMutation(id, text, session string) (GraphMutation, GraphActor) {
	actor := f.actor
	actor.SessionID = session
	return GraphMutation{Change: CreateGraphRecord{MemoryRecord{
		ID: id, Text: text, Scope: MemoryRecordScopeUser, Type: MemoryRecordTypeFact,
		OriginClass: MemoryOriginAgent, SessionKind: MemorySessionInteractive, Confidence: .9, Salience: .5,
	}}}, actor
}

func (f graphEvalFixture) link(ctx context.Context, id string, a, b MemoryRecord, state LinkState) error {
	_, err := f.ApplyGraphMutation(ctx, f.linkMutation(id, a, b, state), f.actor)
	return err
}

func (f graphEvalFixture) linkMutation(id string, a, b MemoryRecord, state LinkState) GraphMutation {
	return GraphMutation{Change: PutGraphLink{
		Link: MemoryLink{LinkID: id, PartitionKey: f.actor.PartitionKey, Kind: LinkRelatedTo, SrcLineageID: a.LineageID, DstLineageID: b.LineageID, Producer: f.actor.ID, AssertionKey: id},
		Revision: MemoryLinkRevision{RevisionID: id + "-rev", LinkID: id, State: state, Confidence: .8, CreatedAt: f.actor.Now,
			Provenance: GraphProvenance{SourceClass: GraphSourceAgent, ActorID: f.actor.ID, Evidence: []GraphEvidence{{a.ID, EvidenceSource}, {b.ID, EvidenceTarget}}}},
	}}
}

func runGraphRecallEval(ctx context.Context, root, backend string) (GraphEvalRecall, error) {
	r := GraphEvalRecall{Backend: backend}
	f, err := openGraphEvalFixture(ctx, root, backend, "recall")
	if err != nil {
		return r, err
	}
	defer f.Close()
	records := make([]MemoryRecord, 6)
	for i, row := range [][3]string{
		{"seed", "cinnamon signal", "visible"}, {"bridge", "waypoint", "visible"}, {"answer", "destination payload", "visible"},
		{"restricted-record", "private breadcrumb", "hidden"}, {"restricted-answer", "private destination", "visible"}, {"unreviewed-record", "unreviewed payload", "visible"},
	} {
		records[i], err = f.record(ctx, row[0], row[1], row[2])
		if err != nil {
			return r, err
		}
	}
	for n, pair := range [][2]int{{0, 1}, {1, 2}, {0, 3}, {3, 4}, {0, 5}} {
		state := LinkActive
		if pair[1] == 5 {
			state = LinkProposed
		}
		if err := f.link(ctx, fmt.Sprintf("edge-%d", n), records[pair[0]], records[pair[1]], state); err != nil {
			return r, err
		}
	}
	query := MemoryQuery{Query: "cinnamon", Mode: "fast", Limit: 10, IncludeDebug: true}
	bound := f.access(ctx, false)
	lexical, err := f.ExplainMemoryQuery(bound, query)
	if err != nil {
		return r, err
	}
	r.LexicalFoundAnswer = evalHit(lexical.Results, MemoryEvalCase{ExpectedIDs: []string{records[2].ID}}, 10)
	query.Mode, query.GraphDepth = MemoryQueryGraph, 2
	explicit, err := f.ExplainMemoryQuery(bound, query)
	if err != nil {
		return r, err
	}
	for i, card := range explicit.Results {
		if card.ID == records[2].ID && card.Why != nil && card.Why.Graph != nil && card.Why.Graph.Hops == 2 {
			r.RecallAt10 = 1
			if i < 5 {
				r.RecallAt5 = 1
			}
		}
	}
	promptCtx := f.access(ctx, true)
	prompt, err := f.ExplainMemoryQuery(promptCtx, query)
	if err != nil {
		return r, err
	}
	if prompt.Graph == nil || prompt.Graph.Depth != 1 || prompt.Graph.DegradedReason != "" ||
		!slices.ContainsFunc(prompt.graphPromptItems, func(item IndexedMemory) bool { return item.MemoryID == records[1].ID }) {
		return r, fmt.Errorf("prompt positive control did not reach the permitted one-hop neighbour")
	}
	for _, item := range prompt.graphPromptItems {
		switch item.MemoryID {
		case records[5].ID:
			r.UnreviewedInjections++
		case records[3].ID, records[4].ID:
			r.UnauthorizedInjections++
		}
	}
	for _, out := range []MemoryQueryExplanation{explicit, prompt} {
		// Search explain metadata as well as returned cards for hidden fixture markers.
		payload, err := json.Marshal(out)
		if err != nil {
			return r, err
		}
		markers := []string{records[3].ID, records[3].LineageID, records[3].Text, records[4].ID, records[4].LineageID, records[4].Text, "edge-2", "edge-3"}
		// Count explanations with leakage, not repeated appearances of one marker.
		if slices.ContainsFunc(markers, func(s string) bool { return strings.Contains(string(payload), s) }) {
			r.HiddenPathLeakage++
		}
	}
	query.TokenBudget = 1
	capped, err := f.ExplainMemoryQuery(promptCtx, query)
	if err != nil {
		return r, err
	}
	r.TokenCapPassed = capped.Graph != nil && capped.Graph.Truncated && capped.Graph.DegradedReason == "" &&
		capped.TokenCost <= query.TokenBudget && EstimateMemoryCardsTokenCost(capped.Results) <= query.TokenBudget && len(capped.graphPromptItems) == 0
	query.TokenBudget = 0
	// Advance the graph clock at the adjacency read, not by sleeping.
	now := time.Now()
	clockCtx := context.WithValue(promptCtx, graphRecallClockKey{}, func() time.Time { return now })
	reader := graphEvalDeadlineReader{f.graphEvalAuthority, func() { now = now.Add(graphRecallBudget) }}
	deadline, err := explainGraphRecall(clockCtx, reader, query, nil)
	if err != nil {
		return r, err
	}
	r.DeadlinePassed = deadline.Graph != nil && deadline.Graph.Truncated && deadline.Graph.DegradedReason == "deadline" &&
		len(deadline.Results) == 1 && deadline.Results[0].ID == records[0].ID && len(deadline.graphPromptItems) == 0
	return r, nil
}

type graphEvalDeadlineReader struct {
	graphRecallReader
	advance func()
}

func (r graphEvalDeadlineReader) recallLinks(ctx context.Context, id string, kind LinkKind, incoming bool, after string, limit int) ([]MemoryLink, error) {
	r.advance()
	return r.graphRecallReader.recallLinks(ctx, id, kind, incoming, after, limit)
}

// seedGraphEvalHub shares the skewed topology between recall and receive fixtures.
func seedGraphEvalHub(degree int, record func(id, text string) (MemoryRecord, error), link func(id string, hub, leaf MemoryRecord) error) error {
	hub, err := record("hub", "cinnamon marker")
	if err != nil {
		return err
	}
	for i := 0; i < degree; i++ {
		id := fmt.Sprintf("leaf-%05d", i)
		leaf, err := record(id, "unrelated payload")
		if err != nil {
			return err
		}
		if err := link(id+"-edge", hub, leaf); err != nil {
			return err
		}
	}
	return nil
}

func runGraphLatencyEval(ctx context.Context, root, backend string, degree int) (GraphEvalLatency, error) {
	r := GraphEvalLatency{Backend: backend, HubDegree: degree}
	f, err := openGraphEvalFixture(ctx, root, backend, fmt.Sprintf("hub-%d", degree))
	if err != nil {
		return r, err
	}
	defer f.Close()
	if err := seedGraphEvalHub(degree, func(id, text string) (MemoryRecord, error) {
		return f.record(ctx, id, text, "visible")
	}, func(id string, hub, leaf MemoryRecord) error {
		return f.link(ctx, id, hub, leaf, LinkActive)
	}); err != nil {
		return r, err
	}
	bound := f.access(ctx, false)
	query := MemoryQuery{Query: "cinnamon", Mode: MemoryQueryGraph, Limit: 50}
	const samples = 40
	latencies := make([]float64, 0, samples)
	for range samples {
		start := time.Now()
		out, err := f.ExplainMemoryQuery(bound, query)
		latencies = append(latencies, float64(time.Since(start))/float64(time.Millisecond))
		if err != nil {
			return r, err
		}
		if out.Graph == nil {
			return r, fmt.Errorf("missing graph explanation")
		}
		if out.Graph.DegradedReason != "" {
			r.DegradedSamples++
		} else if len(out.Results) != min(degree, graphFanout)+1 || (degree > graphFanout && !out.Graph.Truncated) {
			return r, fmt.Errorf("hub query did not exercise fan-out: results=%d truncated=%v", len(out.Results), out.Graph.Truncated)
		}
	}
	slices.Sort(latencies)
	r.Samples = len(latencies)
	// Nearest-rank p95 (the 38th of 40 observations).
	r.P95LatencyMS = latencies[(95*r.Samples+99)/100-1]
	return r, nil
}
