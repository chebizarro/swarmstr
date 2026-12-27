package memory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

type graphRecallFixture struct {
	graphRecallReader
	GraphStore
	explain func(context.Context, MemoryQuery) (MemoryQueryExplanation, error)
	query   func(context.Context, MemoryQuery) ([]MemoryCard, error)
}

func recallFixture(t *testing.T, backend string) graphRecallFixture {
	t.Helper()
	if backend == "sqlite" {
		b := newUnifiedTestSQLiteBackend(t)
		return graphRecallFixture{b, b, b.ExplainMemoryQuery, b.QueryMemoryRecords}
	}
	g, err := OpenJSONGraph(context.Background(), filepath.Join(t.TempDir(), "graph.json"), JSONGraphLegacySources{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = g.Close() })
	return graphRecallFixture{g, g, g.ExplainMemoryQuery, g.QueryMemoryRecords}
}

type recallTestData struct {
	graphRecallFixture
	binding PartitionBinding
	actor   GraphActor
	t       *testing.T
}

func setupRecall(t *testing.T, name string) recallTestData {
	t.Helper()
	binding := PartitionBinding{OwnerPubKey: testResidentPubKey, AgentID: "main", SessionID: "turn"}
	partition, err := binding.Key(MemoryRecordScopeUser)
	if err != nil {
		t.Fatal(err)
	}
	return recallTestData{recallFixture(t, name), binding, GraphActor{ID: "agent:main", AgentID: "main", PartitionKey: partition, Now: time.Now().Add(-time.Hour)}, t}
}
func (f recallTestData) ctx(prompt bool, allow func(context.Context, string) bool) context.Context {
	return WithMemoryAccess(context.Background(), NewMemoryAccess(AccessBinding{PartitionBinding: f.binding, Prompt: prompt, SessionAllows: allow}))
}
func (f recallTestData) mutate(change GraphChange, actor GraphActor) {
	f.t.Helper()
	if _, err := f.ApplyGraphMutation(context.Background(), GraphMutation{Change: change}, actor); err != nil {
		f.t.Fatal(err)
	}
}
func (f recallTestData) record(id, text, session string) MemoryRecord {
	f.t.Helper()
	actor := f.actor
	actor.SessionID = session
	f.mutate(CreateGraphRecord{MemoryRecord{ID: id, Scope: MemoryRecordScopeUser, Type: MemoryRecordTypeFact, Text: text,
		OriginClass: MemoryOriginAgent, SessionKind: MemorySessionInteractive, Confidence: .9, Salience: .5}}, actor)
	r, ok, err := f.recallRecord(context.Background(), id)
	if err != nil || !ok {
		f.t.Fatalf("read %s: %v %v", id, ok, err)
	}
	return r
}
func (f recallTestData) link(id string, a, b MemoryRecord, state LinkState, validUntil *time.Time, taint MemoryTaint) {
	f.t.Helper()
	p := GraphProvenance{SourceClass: GraphSourceAgent, ActorID: f.actor.ID, Evidence: []GraphEvidence{{a.ID, EvidenceSource}, {b.ID, EvidenceTarget}}}
	f.mutate(PutGraphLink{
		Link:     MemoryLink{LinkID: id, PartitionKey: f.actor.PartitionKey, Kind: LinkRelatedTo, SrcLineageID: a.LineageID, DstLineageID: b.LineageID, Producer: f.actor.ID, AssertionKey: id},
		Revision: MemoryLinkRevision{RevisionID: id + "-rev", LinkID: id, State: state, Confidence: .8, CreatedAt: f.actor.Now, Provenance: p, ValidUntil: validUntil, Taint: taint},
	}, f.actor)
}

func TestGraphRecallAuthorities(t *testing.T) {
	for _, backend := range []string{"sqlite", "json"} {
		t.Run(backend, func(t *testing.T) {
			f := setupRecall(t, backend)
			seed := f.record("seed", "cinnamon signal", "turn")
			bridge := f.record("bridge", "north waypoint", "bridge-session")
			answer := f.record("answer", "destination payload", "turn")
			// Take the first edge backward to exercise bidirectional traversal.
			f.link("backward", bridge, seed, LinkActive, nil, MemoryTaint{})
			f.link("onward", bridge, answer, LinkActive, nil, MemoryTaint{})
			for _, bad := range []string{"proposal", "stale", "tainted"} {
				r := f.record(bad, bad+" marker", "turn")
				state := LinkActive
				var until *time.Time
				var taint MemoryTaint
				switch bad {
				case "proposal":
					state = LinkProposed
				case "stale":
					until = &f.actor.Now
				case "tainted":
					taint.Network = true
				}
				f.link(bad, seed, r, state, until, taint)
			}
			ctx := f.ctx(false, nil)
			q := MemoryQuery{Query: "cinnamon", Mode: MemoryQueryGraph, GraphDepth: 2, IncludeDebug: true}
			e, err := f.explain(ctx, q)
			if err != nil || e.Graph == nil || e.Graph.VectorStatus != "not_configured" || len(e.Results) != 3 || hasCard(e.Results, "proposal") || hasCard(e.Results, "stale") || hasCard(e.Results, "tainted") {
				t.Fatalf("graph: %#v %v", e, err)
			}
			var got MemoryCard
			for _, card := range e.Results {
				if card.ID == "answer" {
					got = card
				}
			}
			if got.Why == nil || got.Why.Graph == nil || got.Why.Graph.Seed != "lexical" || got.Why.Graph.Hops != 2 || got.Why.Components["bm25"] != 0 {
				t.Fatalf("answer path: %#v", got.Why)
			}
			path := .8 * .8 * .6 * .6
			if math.Abs(got.Why.Graph.PathScore-path) > 1e-9 || math.Abs(got.Score-(.75*got.Why.Graph.Base+.25*path)) > 1e-9 {
				t.Fatalf("score: %#v", got)
			}
			cards, err := f.query(ctx, q)
			if err != nil || !hasCard(cards, "answer") {
				t.Fatalf("query: %v %v", cards, err)
			}
			lexical, err := f.query(ctx, MemoryQuery{Query: "cinnamon", Mode: "fast"})
			if err != nil || len(lexical) != 1 || lexical[0].ID != "seed" {
				t.Fatalf("lexical baseline: %v %v", lexical, err)
			}
			hidden := f.ctx(false, func(_ context.Context, s string) bool { return s != "bridge-session" })
			e, err = f.explain(hidden, q)
			raw, _ := json.Marshal(e)
			if err != nil || len(e.Results) != 1 || e.Results[0].ID != "seed" || strings.Contains(string(raw), "bridge") || strings.Contains(string(raw), "answer") {
				t.Fatalf("hidden path exposed: %s %v", raw, err)
			}
			prompt, err := f.explain(f.ctx(true, nil), q)
			if err != nil || prompt.Graph.Depth != 1 || len(prompt.Results) != 2 || hasCard(prompt.Results, "answer") {
				t.Fatalf("prompt: %#v %v", prompt, err)
			}
			q.TokenBudget = 1
			e, err = f.explain(ctx, q)
			if err != nil || !e.Graph.Truncated || e.TokenCost > 1 || len(e.Results) != 0 {
				t.Fatalf("token cap: %#v %v", e, err)
			}
			q.TokenBudget = 0
			q.Query = "notinanyrecord"
			e, err = f.explain(ctx, q)
			if err != nil || e.Graph.DegradedReason != "no_graph_seeds" || len(e.Results) != 0 {
				t.Fatalf("no seeds: %#v %v", e, err)
			}
			if _, err = f.explain(context.Background(), q); !errors.Is(err, ErrGraphForbidden) {
				t.Fatalf("missing access: %v", err)
			}
		})
	}
}

func TestGraphRecallEntitySupport(t *testing.T) {
	for _, backend := range []string{"sqlite", "json"} {
		t.Run(backend, func(t *testing.T) {
			f := setupRecall(t, backend)
			source := f.record("label", "Orion beacon", "label-session")
			alias := f.record("alias", "Lighthouse station", "turn")
			p := GraphProvenance{SourceClass: GraphSourceAgent, ActorID: f.actor.ID}
			f.mutate(PutGraphMentions{Entity: &MemoryEntity{ID: "entity", Kind: EntityProject, PartitionKey: f.actor.PartitionKey, CreatedAt: f.actor.Now, Provenance: p}}, f.actor)
			for i, r := range []MemoryRecord{source, alias} {
				label := strings.Fields(r.Text)[0]
				id := []string{"m1", "m2"}[i]
				f.mutate(PutGraphMentions{
					Mentions:    []MemoryMention{{ID: id, RecordID: r.ID, Kind: EntityProject, Label: label, ByteEnd: len(label), Confidence: .5, Provenance: p}},
					Assignments: []MentionAssignment{{RevisionID: id + "-a", MentionID: id, EntityID: "entity", CreatedAt: f.actor.Now, Provenance: p}},
				}, f.actor)
			}
			q := MemoryQuery{Query: "Locate ORION!", Mode: MemoryQueryGraph, IncludeDebug: true}
			e, err := f.explain(f.ctx(false, nil), q)
			if err != nil || !hasCard(e.Results, "alias") {
				t.Fatalf("entity result: %#v %v", e, err)
			}
			for _, card := range e.Results {
				if card.ID == "alias" && (card.Why.Graph.Seed != "entity" || card.Why.Graph.Hops != 1 || card.Why.Graph.PathScore != .3) {
					t.Fatalf("entity path: %+v", card.Why.Graph)
				}
			}
			e, err = f.explain(f.ctx(false, func(_ context.Context, s string) bool { return s != "label-session" }), q)
			if err != nil || hasCard(e.Results, "alias") {
				t.Fatalf("hidden label seeded visible alias: %#v %v", e, err)
			}
		})
	}
}

type recallDeadlineReader struct {
	graphRecallReader
	advance func()
}

func (r recallDeadlineReader) recallLinks(ctx context.Context, id string, k LinkKind, incoming bool, after string, limit int) ([]MemoryLink, error) {
	r.advance()
	return r.graphRecallReader.recallLinks(ctx, id, k, incoming, after, limit)
}

func TestGraphRecallDegradation(t *testing.T) {
	f := setupRecall(t, "sqlite")
	seed := f.record("seed", "cinnamon signal", "turn")
	target := f.record("target", "north waypoint", "turn")
	f.link("active", seed, target, LinkActive, nil, MemoryTaint{})
	ctx := f.ctx(false, nil)
	q := MemoryQuery{Query: "cinnamon", Mode: MemoryQueryGraph}
	now := time.Now()
	deadlineCtx := context.WithValue(ctx, graphRecallClockKey{}, func() time.Time { return now })
	reader := recallDeadlineReader{f.graphRecallReader, func() { now = now.Add(graphRecallBudget) }}
	e, err := explainGraphRecall(deadlineCtx, reader, q, nil)
	if err != nil || e.Graph.DegradedReason != "deadline" || !e.Graph.Truncated || len(e.Results) != 1 || e.Results[0].ID != "seed" {
		t.Fatalf("deadline: %#v %v", e, err)
	}
	b := f.graphRecallReader.(*SQLiteBackend)
	provider := stubEmbeddingProvider{provider: EmbeddingProvider{ID: "stub", Model: "m", Version: "v1"}, err: errors.New("provider offline")}
	if err := b.ConfigureVectorRetrieval(MemoryVectorRetrievalConfig{Enabled: true}, provider); err != nil {
		t.Fatal(err)
	}
	e, err = f.explain(ctx, q)
	if err != nil || e.Graph.DegradedReason != "embeddings_unavailable" || e.Graph.VectorStatus != "unavailable" || len(e.Results) != 1 || e.Results[0].ID != "seed" {
		t.Fatalf("vector fallback: %#v %v", e, err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	e, err = explainGraphRecall(cancelled, f.graphRecallReader, q, func(context.Context, MemoryQuery, string, int) ([]memoryVectorCandidate, error) {
		cancel()
		return nil, context.Canceled
	})
	if !errors.Is(err, context.Canceled) || len(e.Results) != 0 {
		t.Fatalf("caller cancellation: %#v %v", e, err)
	}
}

func TestGraphRecallFanout(t *testing.T) {
	for _, name := range []string{"sqlite", "json"} {
		t.Run(name, func(t *testing.T) {
			// Exercise the real authority and fanout cap without charging host
			// scheduling and race-instrumented SQL to the recall time budget.
			// Deadline and degradation behavior are exercised separately.
			synctest.Test(t, func(t *testing.T) {
				f := setupRecall(t, name)
				root := f.record("seed", "cinnamon marker", "turn")
				for i := 0; i < graphFanout+3; i++ {
					id := fmt.Sprintf("hit-%02d", i)
					r := f.record(id, "unrelated payload", "turn")
					f.link(id, root, r, LinkActive, nil, MemoryTaint{})
				}
				e, err := f.explain(f.ctx(false, nil), MemoryQuery{Query: "cinnamon", Mode: MemoryQueryGraph, Limit: 50})
				if err != nil || e.Graph == nil || e.Graph.DegradedReason != "" || len(e.Results) != graphFanout+1 || !e.Graph.Truncated || hasCard(e.Results, "hit-16") {
					t.Fatalf("fanout: graph=%+v result=%+v err=%v", e.Graph, e, err)
				}
			})
		})
	}
}

func TestGraphRecallVectorDeadlineAndRevocation(t *testing.T) {
	f := setupRecall(t, "sqlite")
	f.record("seed", "cinnamon marker", "turn")
	allowed := true
	base := f.ctx(false, func(context.Context, string) bool { return allowed })
	now := time.Now()
	ctx := context.WithValue(base, graphRecallClockKey{}, func() time.Time { return now })
	q := MemoryQuery{Query: "cinnamon", Mode: MemoryQueryGraph}
	e, err := explainGraphRecall(ctx, f.graphRecallReader, q, func(ctx context.Context, _ MemoryQuery, _ string, _ int) ([]memoryVectorCandidate, error) {
		if _, ok := ctx.Deadline(); !ok {
			t.Fatal("provider got no deadline")
		}
		now = now.Add(graphRecallBudget)
		return nil, nil
	})
	if err != nil || e.Graph.DegradedReason != "embeddings_unavailable" || !e.Graph.Truncated || !hasCard(e.Results, "seed") {
		t.Fatalf("provider deadline: %+v %v", e, err)
	}
	e, err = explainGraphRecall(base, f.graphRecallReader, q, func(context.Context, MemoryQuery, string, int) ([]memoryVectorCandidate, error) {
		allowed = false
		return nil, errRecallVectorUnavailable
	})
	if err != nil || e.Graph.DegradedReason != "embeddings_unavailable" || len(e.Results) != 0 {
		t.Fatalf("revoked fallback: %+v %v", e, err)
	}
}
