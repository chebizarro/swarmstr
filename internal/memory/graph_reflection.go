package memory

import (
	"strings"
)

type reflectionGraphWriter interface {
	createRecord(MemoryRecord) error
	advanceRecord(MemoryRecord, MemoryRecord) error
	loadRecord(string) (MemoryRecord, error)
	putLink(PutGraphLink) error
}

// loadReflectionEvidence rechecks lifecycle and partition under the writer's
// transaction. Generation may infer a partition from the first stored source.
func loadReflectionEvidence(c ReflectionCandidate, actor *GraphActor, lookup func(string) (MemoryRecord, bool, error), record func(string, bool) (MemoryRecord, error), extraTargets ...string) (map[string]MemoryRecord, error) {
	if len(c.SourceIDs) == 0 {
		return nil, ErrGraphNotFound
	}
	inputs := make(map[string]MemoryRecord)
	for i, ids := range [][]string{c.SourceIDs, c.TargetIDs, extraTargets} {
		for _, id := range ids {
			if _, loaded := inputs[id]; loaded {
				continue
			}
			if actor.PartitionKey == "" {
				r, found, err := lookup(id)
				if err != nil {
					return nil, err
				}
				if !found || r.PartitionKey == "" || r.PartitionKey == QuarantinePartitionKey {
					return nil, ErrGraphNotFound
				}
				actor.PartitionKey = r.PartitionKey
			}
			r, err := record(id, true)
			if err != nil {
				return nil, err
			}
			if r.SupersededBy != "" {
				return nil, ErrGraphNotFound
			}
			if i < 2 {
				inputs[id] = r
			}
		}
	}
	return inputs, nil
}

func applyReflectionChange(e reflectionGraphWriter, actor GraphActor, c ReflectionCandidate, sources map[string]MemoryRecord, action, durableRoot string) (MemoryApplyReflectionResult, error) {
	if action == ReflectionActionIgnore {
		c.Status = ReflectionCandidateStatusIgnored
		c.UpdatedAt = actor.Now
		return MemoryApplyReflectionResult{Candidate: c, Action: action, Applied: true}, nil
	}
	var out MemoryApplyReflectionResult
	var err error
	src := sources[c.SourceIDs[0]]
	next := MemoryRecord{ID: NewMemoryRecordID(), Type: c.Type, Scope: src.Scope, Subject: c.Subject, Text: c.Text, Summary: c.Summary,
		Confidence: c.Confidence, Salience: c.Salience, Tags: appendUniqueStrings(c.Tags, "reflection-approved"),
		Source: MemorySource{Kind: "reflection", Ref: c.ID, SessionID: src.Source.SessionID}, OriginClass: MemoryOriginAgent,
		CreatedAt: actor.Now, UpdatedAt: actor.Now, Pinned: c.Pinned,
		Metadata: map[string]any{"durable": c.Durable, "reflection_candidate_id": c.ID, "reflection_source_ids": c.SourceIDs, "reflection_action": action, "reflection_reasons": c.Reasons},
	}
	status := ReflectionCandidateStatusPromoted
	if action == ReflectionActionSupersede {
		next.Supersedes = c.TargetIDs
		status = ReflectionCandidateStatusSuperseded
	}
	var predecessor MemoryRecord
	if action == ReflectionActionMerge {
		if len(c.TargetIDs) == 0 {
			return out, invalidGraph("reflection merge requires a target")
		}
		predecessor = sources[c.TargetIDs[0]]
		if !IsMemoryPromotionEligible(predecessor) {
			return out, ErrGraphForbidden
		}
		next = predecessor
		next.ID = NewMemoryRecordID()
		next.CreatedAt, next.UpdatedAt = actor.Now, actor.Now
		next.Supersedes = []string{predecessor.ID}
		next.Tags = appendUniqueStrings(append(append([]string{}, predecessor.Tags...), c.Tags...), "reflection-approved")
		if !strings.Contains(strings.ToLower(next.Text), strings.ToLower(c.Text)) && normalizedTextHash(next.Text) != normalizedTextHash(c.Text) {
			next.Text += "\n\nReflection note: " + strings.TrimSpace(c.Text)
			next.Summary = summarizeMemoryText(next.Text, 220)
			next.EmbeddingModel, next.EmbeddingVersion = "", ""
		}
		next.Confidence = maxFloat(next.Confidence, c.Confidence)
		next.Salience = maxFloat(next.Salience, c.Salience)
		next.Metadata = cloneMetadata(next.Metadata)
		if next.Metadata == nil {
			next.Metadata = make(map[string]any)
		}
		next.Metadata["durable"] = c.Durable || isDurableMemory(predecessor)
		next.Metadata["reflection_merged_candidate_id"] = c.ID
		next.Metadata["reflection_source_ids"] = uniqueTrimmedStrings(append(reflectionSourceIDs(predecessor), c.SourceIDs...))
		status = ReflectionCandidateStatusMerged
	}
	for _, source := range sources {
		next.Taint.ExternalTool = next.Taint.ExternalTool || source.Taint.ExternalTool
		next.Taint.Network = next.Taint.Network || source.Taint.Network
	}
	if root := firstNonEmpty(durableRoot, durableRootFromRecordFile(next.Source.FilePath)); root != "" && (next.Pinned || isDurableMemory(next)) {
		next.Source.FilePath = durableMemoryPath(root, next)
	}
	if predecessor.ID != "" {
		next, err = NormalizeMemoryRecord(next)
		if err == nil {
			err = e.advanceRecord(predecessor, next)
		}
	} else {
		// Evidence supplies inherited source identity. The reviewer is the actor,
		// but their unrelated review session is not the source of the result.
		inherited := actor
		inherited.SessionID = src.Source.SessionID
		if src.AgentID != "" {
			inherited.AgentID = src.AgentID
		}
		next, err = normalizeNewGraphRecord(next, inherited)
		if err == nil {
			err = e.createRecord(next)
		}
	}
	if err != nil {
		return out, err
	}
	next, err = e.loadRecord(next.ID)
	if err != nil {
		return out, err
	}
	for _, id := range c.SourceIDs {
		source := sources[id]
		if source.LineageID != next.LineageID {
			if err := e.putLink(graphDerivation(next, source, GraphSourceReflection, actor)); err != nil {
				return out, err
			}
		}
	}
	c.Status, c.ProposedAction, c.AppliedRecordID, c.UpdatedAt = status, action, next.ID, actor.Now
	return MemoryApplyReflectionResult{Candidate: c, Action: action, Applied: true, Record: &next}, nil
}
