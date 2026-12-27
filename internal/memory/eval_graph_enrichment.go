package memory

import "time"

type GraphEvalResolution struct {
	Mentions       int     `json:"mentions"`
	Assigned       int     `json:"assigned"`
	Correct        int     `json:"correct_assignments"`
	Abstained      int     `json:"abstained"`
	Precision      float64 `json:"precision"`
	AbstentionRate float64 `json:"abstention_rate"`
}

type GraphEvalScore struct {
	TruePositives  int     `json:"true_positives"`
	FalsePositives int     `json:"false_positives"`
	FalseNegatives int     `json:"false_negatives"`
	Precision      float64 `json:"precision"`
	Recall         float64 `json:"recall"`
}

func evalRatio(n, d int) float64 {
	if d == 0 {
		return 0
	}
	return float64(n) / float64(d)
}

// Independent authored gold and replayed model responses. The production
// validators and adjudicator decide what the pipeline would propose/assign.
// A wrong label counts against the predicted predicate and misses the gold one.
func evalGraphEnrichment() (GraphEvalResolution, map[LinkKind]GraphEvalScore, error) {
	var res GraphEvalResolution
	input := enrichmentInput{
		source: MemoryRecord{ID: "source", LineageID: "src", Text: "Orion telemetry supports the rollout decision. Vega deploy is part of the release. Alex logged the fault caused by the expired key."},
		records: []MemoryRecord{
			{ID: "decision", LineageID: "decision", Text: "Approve rollout when telemetry is green."},
			{ID: "release", LineageID: "release", Text: "The release comprises the Vega deploy and migration."},
			{ID: "key", LineageID: "key", Text: "The expired key triggered the fault."},
			{ID: "fault", LineageID: "fault", Text: "The new fault report narrows the earlier failure to authentication."},
			{ID: "unrelated", LineageID: "unrelated", Text: "An unrelated maintenance window ended yesterday."},
		},
		aliases: []enrichmentAlias{
			{EntityID: "orion", RecordID: "telemetry", MentionID: "alias-1", Label: "Orion", Kind: EntityProject},
			{EntityID: "vega", RecordID: "deploy", MentionID: "alias-2", Label: "Vega", Kind: EntityProject},
			{EntityID: "alex-1", RecordID: "alex-notes", MentionID: "alias-3", Label: "Alex", Kind: EntityPerson},
			{EntityID: "alex-2", RecordID: "alex-journal", MentionID: "alias-4", Label: "Alex", Kind: EntityPerson},
		},
	}
	type predicate struct {
		kind   LinkKind
		target string
	}
	gold := map[predicate]bool{
		{LinkSupports, "decision"}: true, {LinkPartOf, "release"}: true, {LinkCausedBy, "key"}: true, {LinkRefines, "fault"}: true,
	}
	entities := map[string]string{"Orion": "orion", "Vega": "vega", "Alex": ""}
	// The replay includes one wrong predicate, one spurious proposal, and a
	// model choice that would merge homonyms without the production guard.
	ex, err := input.validateExtraction(`{"mentions":[
   {"start":0,"end":5,"kind":"project","confidence":0.99},
   {"start":47,"end":51,"kind":"project","confidence":0.97},
   {"start":83,"end":87,"kind":"person","confidence":0.96}],"links":[
   {"target":"decision","kind":"supports","confidence":0.9,"evidence":["source","decision"]},
   {"target":"release","kind":"part_of","confidence":0.9,"evidence":["source","release"]},
   {"target":"key","kind":"caused_by","confidence":0.9,"evidence":["source","key"]},
   {"target":"fault","kind":"supports","confidence":0.9,"evidence":["source","fault"]},
   {"target":"unrelated","kind":"refines","confidence":0.9,"evidence":["source","unrelated"]}]}`)
	if err != nil {
		return res, nil, err
	}
	offers := input.candidates(ex.Mentions)
	input.resolvePayload(ex.Mentions, offers) // applies the same offer cap as the worker
	choices, err := input.validateResolution(`{"choices":[
  {"mention":0,"choice":"orion","confidence":0.99,"evidence":["source","telemetry"]},
  {"mention":1,"choice":"vega","confidence":0.97,"evidence":["source","deploy"]},
  {"mention":2,"choice":"alex-1","confidence":0.96,"evidence":["source","alex-notes"]}]}`, ex.Mentions, offers)
	if err != nil {
		return res, nil, err
	}
	changes, err := input.changes(ex, choices, time.Unix(1700000000, 0).UTC())
	if err != nil {
		return res, nil, err
	}
	scores := map[LinkKind]GraphEvalScore{}
	for _, change := range changes {
		switch c := change.(type) {
		case PutGraphMentions:
			res.Mentions++
			entity := c.Assignments[0].EntityID
			if entity == "" {
				res.Abstained++
				continue
			}
			res.Assigned++
			if entity == entities[c.Mentions[0].Label] {
				res.Correct++
			}
		case PutGraphLink:
			score := scores[c.Link.Kind]
			p := predicate{c.Link.Kind, c.Link.DstLineageID}
			if c.Link.SrcLineageID == input.source.LineageID && gold[p] {
				score.TruePositives++
				delete(gold, p)
			} else {
				score.FalsePositives++
			}
			scores[c.Link.Kind] = score
		}
	}
	for p := range gold {
		score := scores[p.kind]
		score.FalseNegatives++
		scores[p.kind] = score
	}
	for kind, score := range scores {
		score.Precision = evalRatio(score.TruePositives, score.TruePositives+score.FalsePositives)
		score.Recall = evalRatio(score.TruePositives, score.TruePositives+score.FalseNegatives)
		scores[kind] = score
	}
	res.Precision = evalRatio(res.Correct, res.Assigned)
	res.AbstentionRate = evalRatio(res.Abstained, res.Mentions)
	return res, scores, nil
}
