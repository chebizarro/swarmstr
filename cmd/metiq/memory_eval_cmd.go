package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"time"

	"metiq/internal/memory"
)

func runGraphMemoryEval(jsonOut, updateBaseline, approved bool) error {
	if updateBaseline && !approved {
		return fmt.Errorf("memory eval: --update-baseline requires --approve-baseline-update")
	}
	run, err := memory.RunGraphMemoryEvals(context.Background())
	if err != nil {
		return fmt.Errorf("memory graph eval: %w", err)
	}
	report := memory.NewGraphEvalBaseline(run, time.Now())
	var failed bool
	for _, r := range run.Recall {
		failed = failed || !r.Passed()
	}
	var baselinePath string
	if updateBaseline && !failed {
		home, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		baselinePath, err = memory.SaveGraphEvalBaseline(memory.GraphEvalBaselineDir(home), report)
		if err != nil {
			return fmt.Errorf("memory graph eval: save baseline: %w", err)
		}
	}
	if jsonOut {
		out := struct {
			memory.GraphEvalBaseline
			Passed       bool   `json:"passed"`
			BaselinePath string `json:"baseline_path,omitempty"`
		}{report, !failed, baselinePath}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(out); err != nil {
			return err
		}
	} else {
		fmt.Printf("Memory Graph Eval (%s; offline fixture responses only)\n", report.DatasetVersion)
		e := run.Resolution
		fmt.Printf("entity resolution: precision %.3f (%d/%d assigned), abstention %.3f (%d/%d mentions)\n", e.Precision, e.Correct, e.Assigned, e.AbstentionRate, e.Abstained, e.Mentions)
		for _, k := range []memory.LinkKind{memory.LinkSupports, memory.LinkRefines, memory.LinkPartOf, memory.LinkCausedBy} {
			p := run.Predicates[k]
			fmt.Printf("%s: precision %.3f, recall %.3f (TP=%d FP=%d FN=%d)\n", k, p.Precision, p.Recall, p.TruePositives, p.FalsePositives, p.FalseNegatives)
		}
		for _, r := range run.Recall {
			fmt.Printf("%s: multi-hop recall@5/@10 %.3f/%.3f, lexical found answer=%v, unreviewed/unauthorized injections=%d/%d, hidden-path leakage=%d, token cap=%v, deadline=%v\n", r.Backend, r.RecallAt5, r.RecallAt10, r.LexicalFoundAnswer, r.UnreviewedInjections, r.UnauthorizedInjections, r.HiddenPathLeakage, r.TokenCapPassed, r.DeadlinePassed)
		}
		for _, l := range run.Latency {
			fmt.Printf("%s: hub degree %d, p95 %.3f ms (%d samples, %d degraded)\n", l.Backend, l.HubDegree, l.P95LatencyMS, l.Samples, l.DegradedSamples)
		}
		if baselinePath != "" {
			fmt.Printf("graph baseline: %s\n", baselinePath)
		}
	}
	if failed {
		return fmt.Errorf("memory graph eval: required recall fixture outcomes failed")
	}
	return nil
}
