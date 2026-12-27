package memory

import (
	"os"
	"testing"
	"time"
)

func TestGraphEvalRecallFixtures(t *testing.T) {
	for _, backend := range []string{"json", "sqlite"} {
		t.Run(backend, func(t *testing.T) {
			r, err := runGraphRecallEval(t.Context(), t.TempDir(), backend)
			if err != nil || !r.Passed() {
				t.Fatalf("recall fixture: %+v, %v", r, err)
			}
		})
	}
}

func TestGraphEvalEnrichmentFixtures(t *testing.T) {
	r, scores, err := evalGraphEnrichment()
	if err != nil {
		t.Fatal(err)
	}
	if want := (GraphEvalResolution{Mentions: 3, Assigned: 2, Correct: 2, Abstained: 1, Precision: 1, AbstentionRate: 1.0 / 3}); r != want {
		t.Fatalf("resolution: got %+v, want %+v", r, want)
	}
	want := map[LinkKind]GraphEvalScore{
		LinkSupports: {TruePositives: 1, FalsePositives: 1, Precision: .5, Recall: 1},
		LinkRefines:  {FalsePositives: 1, FalseNegatives: 1},
		LinkPartOf:   {TruePositives: 1, Precision: 1, Recall: 1},
		LinkCausedBy: {TruePositives: 1, Precision: 1, Recall: 1},
	}
	for k, v := range want {
		if scores[k] != v {
			t.Errorf("%s: got %+v, want %+v", k, scores[k], v)
		}
	}
}

func TestGraphEvalBaselineLeavesOrdinaryBaselineByteIdentical(t *testing.T) {
	home := t.TempDir()
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	const ordinary = `{
  "schema_version": 1,
  "dataset_version": "synthetic-v1",
  "recorded_at": "2026-12-26T12:00:00Z",
  "run": {
    "case_count": 60,
    "recall_at_5": 0.8,
    "recall_at_10": 0.9,
    "no_result_rate": 0.1,
    "stale_hit_rate": 0.02,
    "superseded_hit_rate": 0.03,
    "duplicate_hit_rate": 0.04,
    "token_cost": 42,
    "p50_latency_ms": 1,
    "p95_latency_ms": 2,
    "p99_latency_ms": 3,
    "reflection_precision": 0.75,
    "promotion_acceptance": 0.85,
    "failed_case_ids": [
      "case-a"
    ]
  }
}`
	baseline := NewMemoryEvalBaseline(MemoryEvalRun{CaseCount: 60, RecallAt5: .8, RecallAt10: .9, NoResultRate: .1, StaleHitRate: .02,
		SupersededHitRate: .03, DuplicateRate: .04, TokenCost: 42, P50LatencyMS: 1, P95LatencyMS: 2, P99LatencyMS: 3,
		ReflectionPrecision: .75, PromotionAcceptance: .85, FailedCaseIDs: []string{"case-a"}})
	baseline.RecordedAt = now.Format(time.RFC3339)
	path, err := SaveMemoryEvalBaseline(BaselineDir(home), baseline, now)
	if err != nil {
		t.Fatal(err)
	}
	graphPath, err := SaveGraphEvalBaseline(GraphEvalBaselineDir(home), NewGraphEvalBaseline(GraphEvalRun{}, now))
	if err != nil || graphPath == path {
		t.Fatalf("graph path = %q, ordinary path = %q, err = %v", graphPath, path, err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != ordinary {
		t.Fatalf("ordinary baseline changed: got %q, want %q", got, ordinary)
	}
}
