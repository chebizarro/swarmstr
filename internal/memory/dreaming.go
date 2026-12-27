package memory

import (
	"fmt"
	"sort"
	"strings"
	"time"
)

// DreamingPhase identifies a consolidation pass. Light sleep handles recent,
// high-confidence promotion candidates; REM can perform broader consolidation
// and narrative synthesis.
type DreamingPhase string

const (
	DreamingPhaseLight DreamingPhase = "light"
	DreamingPhaseREM   DreamingPhase = "rem"
)

// DreamingConfig configures phased memory promotion.
type DreamingConfig struct {
	Enabled           bool `json:"enabled"`
	LightLimit        int  `json:"light_limit,omitempty"`
	REMLimit          int  `json:"rem_limit,omitempty"`
	Narratives        bool `json:"narratives,omitempty"`
	NarrativeMaxChars int  `json:"narrative_max_chars,omitempty"`
}

// DreamingPhaseResult reports one phase of a dreaming run.
type DreamingPhaseResult struct {
	Phase        DreamingPhase         `json:"phase"`
	Candidates   int                   `json:"candidates"`
	Promoted     int                   `json:"promoted"`
	CandidateIDs []string              `json:"candidate_ids,omitempty"`
	PromotedIDs  []string              `json:"promoted_ids,omitempty"`
	Narrative    string                `json:"narrative,omitempty"`
	StartedUnix  int64                 `json:"started_unix"`
	EndedUnix    int64                 `json:"ended_unix"`
	Batches      []DreamingBatchResult `json:"batches,omitempty"`

	partitions []*dreamingPartitionReport
}

// DreamingBatchResult describes one topic/partition batch without exposing its
// partition key, topic, or source records in diagnostics.
type DreamingBatchResult struct {
	Candidates int `json:"candidates"`
	Promoted   int `json:"promoted"`
}

type dreamingPartitionReport struct {
	key         string
	candidates  []PromotionCandidate
	promotedIDs []string
	narrative   string
	batches     int
}

// DreamingResult reports a complete phased dreaming run.
type DreamingResult struct {
	Phases     []DreamingPhaseResult `json:"phases"`
	Promoted   int                   `json:"promoted"`
	Narrative  string                `json:"narrative,omitempty"`
	DurationMS int64                 `json:"duration_ms"`
}

// DreamingNarrativeBuilder can replace the deterministic built-in narrative.
type DreamingNarrativeBuilder func(phase DreamingPhase, candidates []PromotionCandidate, promoted int) (string, error)

// RunDreamingPhases executes light and REM promotion phases using the existing
// PromotionManager. It is deterministic and event-free; schedulers can call it
// from cron without changing hot search paths.
//
// It is a store-mutating promotion writer, so it self-gates on the store
// maintenance mutex (swarmstr-r34j) before acquiring PromotionManager.mu,
// respecting the lock order maintenanceMu → PromotionManager.mu → b.mu. Every
// scheduled/background caller (PromotionJob.Run, cron.DreamingJob.Run,
// RunModelAssistedDreaming) therefore runs serialized against other maintenance
// without any extra wiring. The ONE caller that already owns the gate —
// RunDreamingCycleWithDiary, which holds it across sweep + diary persistence —
// must call the ungated core runDreamingPhasesLocked instead (this is
// non-reentrant; calling RunDreamingPhases there would self-deadlock).
func RunDreamingPhases(manager *PromotionManager, cfg DreamingConfig, builder DreamingNarrativeBuilder) (*DreamingResult, error) {
	if manager == nil || !cfg.Enabled {
		return &DreamingResult{}, nil
	}
	var result *DreamingResult
	var runErr error
	gateErr := manager.runUnderMaintenanceGate(func() error {
		result, runErr = runDreamingPhasesLocked(manager, cfg, builder)
		return runErr
	})
	if result == nil {
		result = &DreamingResult{}
	}
	if runErr != nil {
		return result, runErr
	}
	return result, gateErr
}

// runDreamingPhasesLocked is the ungated core of RunDreamingPhases. The caller
// MUST already hold the store maintenance gate. It acquires PromotionManager.mu.
func runDreamingPhasesLocked(manager *PromotionManager, cfg DreamingConfig, builder DreamingNarrativeBuilder) (*DreamingResult, error) {
	start := time.Now()
	result := &DreamingResult{}
	if manager == nil || !cfg.Enabled {
		return result, nil
	}
	manager.mu.Lock()
	defer manager.mu.Unlock()
	if manager.tracker != nil {
		if err := manager.tracker.Flush(); err != nil {
			return result, err
		}
	}
	if cfg.LightLimit <= 0 {
		cfg.LightLimit = 25
	}
	if cfg.REMLimit <= 0 {
		cfg.REMLimit = 100
	}
	if cfg.NarrativeMaxChars <= 0 {
		cfg.NarrativeMaxChars = 1200
	}
	phases := []struct {
		phase DreamingPhase
		limit int
	}{
		{DreamingPhaseLight, cfg.LightLimit},
		{DreamingPhaseREM, cfg.REMLimit},
	}
	partitions := make(map[string]struct{})
	for _, phaseCfg := range phases {
		phaseResult, err := runDreamingPhase(manager, phaseCfg.phase, phaseCfg.limit, cfg, builder, true)
		if err != nil {
			return result, err
		}
		result.Phases = append(result.Phases, phaseResult)
		result.Promoted += phaseResult.Promoted
		for _, partition := range phaseResult.partitions {
			partitions[partition.key] = struct{}{}
		}
	}
	if cfg.Narratives {
		parts := make([]string, 0, len(result.Phases))
		for _, phase := range result.Phases {
			if len(partitions) > 1 {
				parts = append(parts, dreamingNarrativeCounts(phase.Phase, phase.Candidates, phase.Promoted))
			} else if strings.TrimSpace(phase.Narrative) != "" {
				parts = append(parts, phase.Narrative)
			}
		}
		result.Narrative = truncateDreamingNarrative(strings.Join(parts, "\n\n"), cfg.NarrativeMaxChars)
	}
	result.DurationMS = time.Since(start).Milliseconds()
	return result, nil
}

func runDreamingPhase(manager *PromotionManager, phase DreamingPhase, limit int, cfg DreamingConfig, builder DreamingNarrativeBuilder, apply bool) (DreamingPhaseResult, error) {
	out := DreamingPhaseResult{Phase: phase, StartedUnix: manager.now().Unix()}
	originalMax := manager.cfg.MaxBatchSize
	if limit > 0 && (manager.cfg.MaxBatchSize <= 0 || limit < manager.cfg.MaxBatchSize) {
		manager.cfg.MaxBatchSize = limit
	}
	candidates, err := manager.FindCandidates()
	manager.cfg.MaxBatchSize = originalMax
	if err != nil {
		out.EndedUnix = manager.now().Unix()
		return out, err
	}
	candidates = filterDreamingCandidates(phase, candidates, limit)
	out.Candidates = len(candidates)
	// Group only after applying the global phase cap. Dreaming retains the
	// legacy unbound batch path, separate from bound graph partitions.
	batches, _ := manager.promotionBatches(candidates, true)
	byPartition := make(map[string]*dreamingPartitionReport)
	byCandidate := make(map[string]*dreamingPartitionReport, len(candidates))
	promoted := make(map[string]bool, len(candidates))
	for _, batch := range batches {
		report := byPartition[batch.partition]
		if report == nil {
			report = &dreamingPartitionReport{key: batch.partition}
			byPartition[batch.partition] = report
		}
		report.batches++
		for _, candidate := range batch.candidates {
			byCandidate[candidate.Memory.MemoryID] = report
		}
		var committed []string
		if apply {
			// Count committed IDs even if a best-effort file mirror failed.
			committed, _ = manager.promoteGroup(batch.topic, batch.candidates, out.StartedUnix)
		}
		for _, id := range committed {
			promoted[id] = true
		}
		out.Batches = append(out.Batches, DreamingBatchResult{Candidates: len(batch.candidates), Promoted: len(committed)})
	}
	// Preserve candidate rank in phase totals and within each partition report.
	for _, candidate := range candidates {
		id := candidate.Memory.MemoryID
		out.CandidateIDs = append(out.CandidateIDs, id)
		report := byCandidate[id]
		if report == nil {
			continue
		}
		if len(report.candidates) == 0 {
			out.partitions = append(out.partitions, report)
		}
		report.candidates = append(report.candidates, candidate)
		if promoted[id] {
			out.PromotedIDs = append(out.PromotedIDs, id)
			report.promotedIDs = append(report.promotedIDs, id)
		}
	}
	out.Promoted = len(out.PromotedIDs)
	if cfg.Narratives {
		for _, report := range out.partitions {
			if builder != nil {
				report.narrative, err = builder(phase, report.candidates, len(report.promotedIDs))
				if err != nil {
					return out, err
				}
			}
			if strings.TrimSpace(report.narrative) == "" {
				report.narrative = BuildDreamingNarrative(phase, report.candidates, len(report.promotedIDs), cfg.NarrativeMaxChars)
			}
		}
		out.Narrative = truncateDreamingNarrative(dreamingNarrativeCounts(phase, out.Candidates, out.Promoted), cfg.NarrativeMaxChars)
		if len(out.partitions) == 1 && len(out.partitions[0].candidates) == out.Candidates {
			out.Narrative = out.partitions[0].narrative
		} else if len(candidates) == 0 && builder != nil {
			narrative, err := builder(phase, nil, 0)
			if err != nil {
				return out, err
			}
			if strings.TrimSpace(narrative) != "" {
				out.Narrative = narrative
			}
		}
	}
	out.EndedUnix = manager.now().Unix()
	return out, nil
}

func filterDreamingCandidates(phase DreamingPhase, candidates []PromotionCandidate, limit int) []PromotionCandidate {
	if len(candidates) == 0 {
		return nil
	}
	out := make([]PromotionCandidate, len(candidates))
	copy(out, candidates)
	sort.SliceStable(out, func(i, j int) bool {
		if phase == DreamingPhaseLight {
			return out[i].RecallRecord.LastRecallUnix > out[j].RecallRecord.LastRecallUnix
		}
		return out[i].Score > out[j].Score
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

// BuildDreamingNarrative creates a compact transparent report of what a phase
// considered and promoted. It avoids LLM calls while still giving users a
// human-readable sleep report.
func BuildDreamingNarrative(phase DreamingPhase, candidates []PromotionCandidate, promoted int, maxChars int) string {
	if maxChars <= 0 {
		maxChars = 1200
	}
	topics := map[string]int{}
	for _, candidate := range candidates {
		topic := strings.TrimSpace(candidate.Memory.Topic)
		if topic == "" {
			topic = "uncategorized"
		}
		topics[topic]++
	}
	topicPairs := make([]string, 0, len(topics))
	for topic, count := range topics {
		topicPairs = append(topicPairs, fmt.Sprintf("%s=%d", topic, count))
	}
	sort.Strings(topicPairs)
	text := dreamingNarrativeCounts(phase, len(candidates), promoted)
	if len(topicPairs) > 0 {
		text += " Topics: " + strings.Join(topicPairs, ", ") + "."
	}
	return truncateDreamingNarrative(text, maxChars)
}

func dreamingNarrativeCounts(phase DreamingPhase, candidates, promoted int) string {
	return fmt.Sprintf("Dreaming phase %s reviewed %d candidates and promoted %d memories.", phase, candidates, promoted)
}

func truncateDreamingNarrative(text string, maxChars int) string {
	text = strings.TrimSpace(text)
	if maxChars <= 0 || len(text) <= maxChars {
		return text
	}
	if maxChars <= 1 {
		return text[:maxChars]
	}
	return strings.TrimSpace(text[:maxChars-1]) + "…"
}
