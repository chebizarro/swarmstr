package memory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

type enrichmentFixtureModel func(context.Context, string, any) (string, error)

func (f enrichmentFixtureModel) completeEnrichment(ctx context.Context, stage string, in any) (string, error) {
	return f(ctx, stage, in)
}

const enrichmentPartition = `mg1:["user","owner"]`
const noGraphExtraction = `{"mentions":[],"links":[]}`

func eachEnrichmentAuthority(t *testing.T, run func(*testing.T, graphContractFixture, enrichmentStore)) {
	t.Helper()
	t.Run("sqlite", func(t *testing.T) { f, b := sqliteGraphFixture(t); run(t, f, b) })
	t.Run("json", func(t *testing.T) { f := jsonGraphContractFixture(t); run(t, f, f.GraphStore.(*JSONGraph)) })
}

func enrichmentWrite(t *testing.T, f graphContractFixture, id, text, part string, at time.Time) MemoryRecord {
	t.Helper()
	a := GraphActor{ID: "agent:main", PartitionKey: part, SessionID: "Interactive", Now: at}
	_, err := f.ApplyGraphMutation(t.Context(), GraphMutation{Change: CreateGraphRecord{Record: MemoryRecord{
		ID: id, Text: text, Type: MemoryRecordTypeFact, OriginClass: MemoryOriginOwner, SessionKind: MemorySessionInteractive,
	}}}, a)
	if err != nil {
		t.Fatal(err)
	}
	r, ok, err := f.read(t.Context(), id)
	if err != nil || !ok {
		t.Fatalf("read %q: %v %v", id, ok, err)
	}
	return r
}
func runEnrichmentStep(t *testing.T, w *enrichmentWorker) time.Time {
	t.Helper()
	next, err := w.step(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return next
}
func seedEnrichmentTest(t *testing.T, s enrichmentStore) {
	t.Helper()
	if err := s.seedEnrichment(t.Context()); err != nil {
		t.Fatal(err)
	}
}
func resolveNewFixture(id string) string {
	return fmt.Sprintf(`{"choices":[{"mention":0,"choice":"new","confidence":0.97,"evidence":[%q]}]}`, id)
}

func TestGraphEnrichmentCommitsProposalsAndReversibleAssignments(t *testing.T) {
	eachEnrichmentAuthority(t, func(t *testing.T, f graphContractFixture, s enrichmentStore) {
		now := time.Now().UTC().Truncate(time.Second)
		seedEnrichmentTest(t, s)
		other := enrichmentWrite(t, f, "Target", "Appliance Z from the same lab.", enrichmentPartition, now.Add(-2*time.Second))
		first := enrichmentWrite(t, f, "First", "Piano supports the Appliance.", enrichmentPartition, now.Add(-time.Second))
		second := enrichmentWrite(t, f, "Second", "Organ is an instrument.", enrichmentPartition, now)
		enrichmentWrite(t, f, "Private", "local-canary", `mg1:["local","Interactive"]`, now)
		enrichmentWrite(t, f, "Session", "session-canary", `mg1:["session","Interactive"]`, now)
		enrichmentWrite(t, f, "WrongPartition", "foreign-canary", `mg1:["user","OtherOwner"]`, now.Add(-3*time.Second))
		var calls []string
		w := enrichmentWorker{s: s, now: func() time.Time { return now }, limit: 24, model: enrichmentFixtureModel(func(ctx context.Context, stage string, input any) (string, error) {
			d, ok := ctx.Deadline()
			if !ok || time.Until(d) > 10*time.Second {
				t.Error("provider without bounded deadline")
			}
			body, _ := json.Marshal(input)
			if strings.Contains(string(body), "canary") {
				t.Errorf("unexpected candidate exposure: %s", body)
			}
			switch input := input.(type) {
			case enrichmentExtractInput:
				calls = append(calls, stage+":"+input.Source.ID)
				switch input.Source.ID {
				case second.ID:
					return `{"mentions":[{"start":0,"end":5,"kind":"tool","confidence":0.99}],"links":[]}`, nil
				case first.ID:
					return `{"mentions":[{"start":0,"end":5,"kind":"tool","confidence":0.99}],"links":[{"target":"Target","kind":"supports","confidence":0.9,"evidence":["First","Target"]}]}`, nil
				}
			case enrichmentResolveInput:
				calls = append(calls, stage+":"+input.Source.ID)
				return resolveNewFixture(input.Source.ID), nil
			}
			return noGraphExtraction, nil
		})}
		for range 4 {
			runEnrichmentStep(t, &w)
		}
		if got := strings.Join(calls, " "); got != "extract:Second resolve:Second extract:First resolve:First" {
			t.Fatalf("dispatch %s", got)
		}
		link, err := f.head(StableMemoryRecordID("graph-enrichment-link", first.ID, other.ID, string(LinkSupports)))
		if err != nil || link.State != LinkProposed || link.Provenance.SourceClass != GraphSourceModel {
			t.Fatalf("proposal %#v %v", link, err)
		}
		m1 := StableMemoryRecordID("graph-mention", first.ID, "0", "5", "tool")
		m2 := StableMemoryRecordID("graph-mention", second.ID, "0", "5", "tool")
		a, err := f.assignment(m1)
		if err != nil || a.EntityID == "" {
			t.Fatalf("first assignment %#v %v", a, err)
		}
		b, err := f.assignment(m2)
		if err != nil || b.EntityID == "" || b.EntityID == a.EntityID {
			t.Fatalf("second assignment %#v %v", b, err)
		}
		actor := GraphActor{ID: "operator:fixture", PartitionKey: enrichmentPartition, Admin: true, Now: now}
		p := GraphProvenance{SourceClass: GraphSourceOperator, ActorID: actor.ID}
		apply := func(id string, op EntityDecisionOperation, inverse string, before MentionAssignment, target string, entity *MemoryEntity) MentionAssignment {
			t.Helper()
			after := MentionAssignment{RevisionID: id + "-revision", MentionID: before.MentionID, PreviousRevisionID: before.RevisionID,
				EntityID: target, DecisionID: id, Provenance: p, CreatedAt: now}
			_, err := f.ApplyGraphMutation(t.Context(), GraphMutation{Change: ResolveGraphAssignments{Decision: EntityDecision{ID: id, PartitionKey: enrichmentPartition,
				Operation: op, InverseOf: inverse, CreatedAt: now, Provenance: p, Changes: []MentionAssignmentChange{{Before: before, After: after}}}, NewEntity: entity}}, actor)
			if err != nil {
				t.Fatal(err)
			}
			got, err := f.assignment(before.MentionID)
			if err != nil || got.EntityID != target {
				t.Fatalf("%s result: %#v %v", op, got, err)
			}
			return got
		}
		merged := apply("merge", EntityMerge, "", a, b.EntityID, nil)
		reverted := apply("undo-merge", EntityUndo, "merge", merged, a.EntityID, nil)
		splitEntity := &MemoryEntity{ID: "split-entity", Kind: EntityTool, PartitionKey: enrichmentPartition, CreatedAt: now, Provenance: p}
		split := apply("split", EntitySplit, "", reverted, splitEntity.ID, splitEntity)
		apply("undo-split", EntityUndo, "split", split, a.EntityID, nil)
	})
}

func TestGraphEnrichmentInvalidAndExplicitRetry(t *testing.T) {
	eachEnrichmentAuthority(t, func(t *testing.T, f graphContractFixture, s enrichmentStore) {
		now := time.Now().UTC().Truncate(time.Second)
		seedEnrichmentTest(t, s)
		own := enrichmentWrite(t, f, "Own", "Éditor one", enrichmentPartition, now)
		enrichmentWrite(t, f, "Hidden", "Protected data", `mg1:["session","Interactive"]`, now)
		responses := []string{
			`{"mentions":[{"start":1,"end":7,"kind":"tool","confidence":0.99}],"links":[]}`,
			`{"mentions":[],"links":[{"target":"Hidden","kind":"supports","confidence":1,"evidence":["Own","Hidden"]}]}`,
			`{"mentions":[{"start":0,"end":7,"kind":"tool","confidence":0.99}],"links":[]}`,
			`{"choices":[{"mention":0,"choice":"Unknown","confidence":1,"evidence":["Own","Hidden"]}]}`,
			resolveNewFixture(own.ID),
		}
		w := enrichmentWorker{s: s, now: func() time.Time { return now }, limit: 24, model: enrichmentFixtureModel(func(_ context.Context, stage string, input any) (string, error) {
			if len(responses) == 1 && stage != "resolve" {
				t.Fatal("explicit resolution retry repeated extraction")
			}
			result := responses[0]
			responses = responses[1:]
			return result, nil
		})}
		mention := StableMemoryRecordID("graph-mention", own.ID, "0", "7", "tool")
		for _, reason := range []string{"invalid_span", "unknown_or_hidden_evidence", "unknown_or_hidden_evidence"} {
			runEnrichmentStep(t, &w)
			if len(responses) == 2 {
				runEnrichmentStep(t, &w)
			}
			if _, err := f.assignment(mention); err == nil {
				t.Fatal("invalid response changed assignments")
			}
			status, err := f.GraphStatus(t.Context())
			if err != nil || status.EnrichmentInvalid[reason] != 1 {
				t.Fatalf("invalid status %#v %v", status, err)
			}
			if next := runEnrichmentStep(t, &w); !next.IsZero() {
				t.Fatal("invalid work retried automatically")
			}
			if ok, err := s.retryInvalidEnrichment(t.Context(), own.ID, now); err != nil || !ok {
				t.Fatalf("retry: %v %v", ok, err)
			}
		}
		runEnrichmentStep(t, &w)
		if a, err := f.assignment(mention); err != nil || a.EntityID == "" {
			t.Fatalf("valid retry: %#v %v", a, err)
		}
	})
}

func TestGraphEnrichmentHomonymAbstains(t *testing.T) {
	eachEnrichmentAuthority(t, func(t *testing.T, f graphContractFixture, s enrichmentStore) {
		now := time.Now().UTC().Truncate(time.Second)
		seedEnrichmentTest(t, s)
		enrichmentWrite(t, f, "Jane1", "Jane builds cars.", enrichmentPartition, now)
		ret := `{"mentions":[{"start":0,"end":4,"kind":"person","confidence":1}],"links":[]}`
		w := enrichmentWorker{s: s, now: func() time.Time { return now }, limit: 24, model: enrichmentFixtureModel(func(_ context.Context, stage string, input any) (string, error) {
			if stage == "extract" {
				return ret, nil
			}
			i := input.(enrichmentResolveInput)
			if i.Source.ID == "Jane1" {
				return resolveNewFixture(i.Source.ID), nil
			}
			c := i.Mentions[0].Candidates
			if len(c) != 1 || c[0].Evidence != "Jane1" {
				t.Fatalf("candidate mismatch: %#v", c)
			}
			return fmt.Sprintf(`{"choices":[{"mention":0,"choice":%q,"confidence":1,"evidence":["Jane1","Jane2"]}]}`, c[0].Entity), nil
		})}
		runEnrichmentStep(t, &w)
		runEnrichmentStep(t, &w)
		now = now.Add(time.Second)
		enrichmentWrite(t, f, "Jane2", "Jane paints murals.", enrichmentPartition, now)
		runEnrichmentStep(t, &w)
		runEnrichmentStep(t, &w)
		a, err := f.assignment(StableMemoryRecordID("graph-mention", "Jane2", "0", "4", "person"))
		if err != nil || a.EntityID != "" {
			t.Fatalf("homonym assigned: %#v %v", a, err)
		}
	})
}

func TestGraphEnrichmentCancelsAndObeysRate(t *testing.T) {
	eachEnrichmentAuthority(t, func(t *testing.T, f graphContractFixture, s enrichmentStore) {
		now := time.Now().UTC().Truncate(time.Second)
		seedEnrichmentTest(t, s)
		enrichmentWrite(t, f, "Cancelable", "Piano concerto", enrichmentPartition, now)
		entered := make(chan struct{})
		provider := enrichmentFixtureModel(func(ctx context.Context, _ string, _ any) (string, error) {
			close(entered)
			<-ctx.Done()
			return "", ctx.Err()
		})
		stop := startEnrichment(t.Context(), s, provider, 1, func() time.Time { return now })
		defer stop()
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("missing provider frame")
		}
		stop()
		calls := 0
		w := enrichmentWorker{s: s, now: func() time.Time { return now }, limit: 1, model: enrichmentFixtureModel(func(context.Context, string, any) (string, error) {
			calls++
			return noGraphExtraction, nil
		})}
		if due := runEnrichmentStep(t, &w); !due.Equal(now.Add(time.Minute)) || calls != 0 {
			t.Fatalf("canceled attempt didn't back off: %v %d", due, calls)
		}
		now = now.Add(time.Minute)
		runEnrichmentStep(t, &w)
		runEnrichmentStep(t, &w)
		if calls != 1 {
			t.Fatalf("shutdown retry count %d", calls)
		}
		now = now.Add(time.Second)
		enrichmentWrite(t, f, "Queued", "Later version", enrichmentPartition, now)
		if next := runEnrichmentStep(t, &w); !next.Equal(now.Add(time.Hour-time.Second)) || calls != 1 {
			t.Fatalf("rate wait %v, calls %d", next, calls)
		}
	})
}

func TestGraphEnrichmentHeadReplacementDuringCall(t *testing.T) {
	eachEnrichmentAuthority(t, func(t *testing.T, f graphContractFixture, s enrichmentStore) {
		now := time.Now().UTC().Truncate(time.Second)
		seedEnrichmentTest(t, s)
		old := enrichmentWrite(t, f, "OldHead", "Piano concerto", enrichmentPartition, now)
		calls := 0
		w := enrichmentWorker{s: s, now: func() time.Time { return now }, limit: 24, model: enrichmentFixtureModel(func(_ context.Context, stage string, input any) (string, error) {
			calls++
			if calls == 1 {
				now = now.Add(time.Second)
				_, err := f.ApplyGraphMutation(t.Context(), GraphMutation{Change: ReviseGraphRecord{ExpectedRecordID: old.ID, Patch: map[string]any{"text": "New concerto"}}},
					GraphActor{ID: "agent:main", AgentID: "main", SessionID: "Interactive", PartitionKey: enrichmentPartition, Now: now})
				if err != nil {
					t.Fatal(err)
				}
			} else if input.(enrichmentExtractInput).Source.ID == old.ID {
				t.Fatal("stale head dispatched")
			}
			return noGraphExtraction, nil
		})}
		if _, err := w.step(t.Context()); !errors.Is(err, errEnrichmentSuperseded) {
			t.Fatalf("replacement not observed: %v", err)
		}
		runEnrichmentStep(t, &w)
		if calls != 2 {
			t.Fatalf("new head not queued; calls %d", calls)
		}
	})
}

type enrichmentStoreHook struct {
	enrichmentStore
	beforeUpdate func(context.Context, GraphWork, *GraphWork, *enrichmentCommit) error
}

func (s enrichmentStoreHook) updateEnrichment(ctx context.Context, old GraphWork, next *GraphWork, c *enrichmentCommit) error {
	if err := s.beforeUpdate(ctx, old, next, c); err != nil {
		return err
	}
	return s.enrichmentStore.updateEnrichment(ctx, old, next, c)
}

func TestGraphEnrichmentRechecksOfferedEvidenceBeforeDispatch(t *testing.T) {
	eachEnrichmentAuthority(t, func(t *testing.T, f graphContractFixture, s enrichmentStore) {
		now := time.Now().UTC().Truncate(time.Second)
		seedEnrichmentTest(t, s)
		candidate := enrichmentWrite(t, f, "Candidate", "Withdrawn evidence", enrichmentPartition, now.Add(-time.Second))
		enrichmentWrite(t, f, "Source", "A legitimate source", enrichmentPartition, now)
		withdrawn := false
		wrapped := enrichmentStoreHook{enrichmentStore: s, beforeUpdate: func(ctx context.Context, _ GraphWork, _ *GraphWork, c *enrichmentCommit) error {
			if withdrawn || c == nil || c.checkDispatch == nil {
				return nil
			}
			withdrawn = true
			_, err := f.ApplyGraphMutation(ctx, GraphMutation{Change: ForgetGraphRecord{RecordID: candidate.ID}},
				GraphActor{ID: "operator:fixture", Admin: true, PartitionKey: enrichmentPartition, Now: now})
			return err
		}}
		calls := 0
		w := enrichmentWorker{s: wrapped, limit: 24, now: func() time.Time { return now }, model: enrichmentFixtureModel(func(_ context.Context, _ string, v any) (string, error) {
			calls++
			if len(v.(enrichmentExtractInput).Targets) != 0 {
				t.Fatal("withdrawn evidence dispatched")
			}
			return noGraphExtraction, nil
		})}
		if _, err := w.step(t.Context()); !errors.Is(err, errEnrichmentSuperseded) || calls != 0 {
			t.Fatalf("withdrawal not observed: %v, calls %d", err, calls)
		}
		runEnrichmentStep(t, &w)
		if calls != 1 {
			t.Fatalf("rebuilt dispatch count %d", calls)
		}
	})
}

func TestGraphEnrichmentCheckpointFailureDoesNotRepeatSuccess(t *testing.T) {
	eachEnrichmentAuthority(t, func(t *testing.T, f graphContractFixture, s enrichmentStore) {
		now := time.Now().UTC().Truncate(time.Second)
		seedEnrichmentTest(t, s)
		enrichmentWrite(t, f, "Source", "A legitimate source", enrichmentPartition, now)
		injected := errors.New("checkpoint unavailable")
		failed := false
		wrapped := enrichmentStoreHook{enrichmentStore: s, beforeUpdate: func(ctx context.Context, _ GraphWork, next *GraphWork, c *enrichmentCommit) error {
			if failed || c != nil || next == nil {
				return nil
			}
			j, _ := decodeEnrichmentJob(*next)
			if j.Extract == nil {
				return nil
			}
			failed = true
			return injected
		}}
		calls := 0
		w := enrichmentWorker{s: wrapped, limit: 24, now: func() time.Time { return now }, model: enrichmentFixtureModel(func(_ context.Context, _ string, v any) (string, error) {
			calls++
			return noGraphExtraction, nil
		})}
		if _, err := w.step(t.Context()); !errors.Is(err, injected) {
			t.Fatalf("fault not exposed: %v", err)
		}
		runEnrichmentStep(t, &w)
		runEnrichmentStep(t, &w)
		if calls != 1 {
			t.Fatalf("checkpoint retry reissued provider call: %d", calls)
		}
	})
}
