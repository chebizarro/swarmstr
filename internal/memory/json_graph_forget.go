package memory

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"slices"
	"strings"
	"time"
)

// Opaque edges keep erasure transitive after local_only removes the source
// row and assertion payload. They are never graph facts or sync payloads.
type graphErasureEdge struct {
	Kind string `json:"kind"`
	From string `json:"from"`
	To   string `json:"to"`
}

func (s *jsonGraphSnapshot) rememberErasureEdges(edges map[graphErasureEdge]bool) {
	for _, old := range s.ErasureEdges {
		delete(edges, old)
	}
	fresh := make([]graphErasureEdge, 0, len(edges))
	for edge := range edges {
		if edge.From != "" && edge.To != "" {
			fresh = append(fresh, edge)
		}
	}
	slices.SortFunc(fresh, func(a, b graphErasureEdge) int {
		if n := strings.Compare(a.Kind, b.Kind); n != 0 {
			return n
		}
		if n := strings.Compare(a.From, b.From); n != 0 {
			return n
		}
		return strings.Compare(a.To, b.To)
	})
	s.ErasureEdges = append(s.ErasureEdges, fresh...)
}

// Session guards and the dependency purge are committed as one snapshot.
func (g *JSONGraph) purgeForgotten(ctx context.Context, entry forgetEntry) ([]string, error) {
	g.writer.Lock()
	defer g.writer.Unlock()
	s := g.current.Load()
	if s == nil {
		return nil, os.ErrClosed
	}
	if g.lock == nil {
		return nil, &GraphUnavailableError{"read-only authority"}
	}
	next := s.copy()
	ids := map[string]bool{}
	sessions := map[string]bool{}
	for _, id := range entry.IDs {
		if id != "" {
			ids[id] = true
		}
	}
	for _, alias := range entry.Aliases {
		if alias == "" {
			continue
		}
		sessions[alias] = true
		if !s.forgotten[alias] {
			next.ForgottenSessions = append(next.ForgottenSessions, alias)
		}
	}
	for id, r := range s.Records {
		if sessions[r.Source.SessionID] {
			ids[id] = true
		}
	}
	// Follow trusted evidence, including revisions of a derived record. The
	// graph evidence is collected before deleting any of its payloads.
	for {
		count := len(ids)
		for _, edge := range s.ErasureEdges {
			if (edge.Kind == "session" && sessions[edge.From]) || (edge.Kind == "record" && ids[edge.From]) {
				ids[edge.To] = true
			}
		}
		lineages := map[string]bool{}
		for id := range ids {
			if r, ok := s.Records[id]; ok {
				lineages[r.LineageID] = true
			}
		}
		for id, r := range s.Records {
			if lineages[r.LineageID] {
				ids[id] = true
			}
		}
		derived := map[string]bool{}
		for _, row := range s.Evidence {
			if row.ObjectKind == "link" && ids[row.RecordID] && row.Role != EvidenceSource && s.Links[s.LinkRevisions[row.RevisionID].LinkID].Kind == LinkDerivedFrom {
				derived[row.RevisionID] = true
			}
		}
		for _, row := range s.Evidence {
			if row.ObjectKind == "link" && row.Role == EvidenceSource && derived[row.RevisionID] {
				ids[row.RecordID] = true
			}
		}
		if count == len(ids) {
			break
		}
	}
	e := jsonGraphExecutor{s: next, actor: GraphActor{Now: time.Now().UTC()}}
	e.purgeRecords(ids, sessions)
	members := map[graphErasureEdge]bool{}
	var denied []string
	for id := range ids {
		members[graphErasureEdge{"session", entry.SessionID, id}] = true
		denied = append(denied, id)
	}
	next.rememberErasureEdges(members)
	if s.Generation == math.MaxUint64 {
		return nil, errors.New("JSON graph generation exhausted")
	}
	p := g.syncPublisher
	forget := syncForget{records: ids}
	var published bool
	if p != nil {
		var err error
		published, err = p.commitWork(ctx, next, GraphReceipt{}, e.actor, forget)
		if err != nil {
			return nil, err
		}
	}
	if err := stageDetachedJSONRevocations(ctx, next, p, GraphReceipt{}, e.actor, forget); err != nil {
		return nil, err
	}
	next.Generation++
	err := g.commit(ctx, next)
	var uncertain *JSONGraphDurabilityError
	if published && (err == nil || errors.As(err, &uncertain)) {
		g.writer.afterCommit(p.wake)
	}
	if err != nil {
		return nil, err
	}
	return denied, nil
}

// Work has a bounded JSON payload. Match exact identifiers, not substrings
// of arbitrary text, and do not retain a job for an erased revision.
func workReferences(w GraphWork, blocked func(string) bool) bool {
	if blocked(w.Key) || (isMemoryProjectionWork(w) && blocked(projectionWorkID(w.Key))) {
		return true
	}
	var body any
	if json.Unmarshal(w.Payload, &body) != nil {
		return false
	}
	var contains func(any) bool
	contains = func(v any) bool {
		switch x := v.(type) {
		case string:
			return blocked(x)
		case []any:
			return slices.ContainsFunc(x, contains)
		case map[string]any:
			for k, v := range x {
				if blocked(k) || contains(v) {
					return true
				}
			}
		}
		return false
	}
	return contains(body)
}

// A hard forget drops affected payloads and never promotes an older version.
func (e *jsonGraphExecutor) deny(kind, id string) {
	key := [2]string{kind, id}
	if !e.s.denials[key] {
		e.s.denials[key] = true
		e.s.Denials = append(e.s.Denials, jsonGraphDenial{kind, id, graphTime(e.actor.Now)})
	}
}

func (e *jsonGraphExecutor) purgeRecords(ids, sessions map[string]bool) {
	s := e.s
	for id, c := range s.Candidates {
		erased := func(record string) bool { return ids[record] }
		if sessions[c.SourceSessionID] || ids[c.AppliedRecordID] || slices.ContainsFunc(c.SourceIDs, erased) || slices.ContainsFunc(c.TargetIDs, erased) {
			delete(s.Candidates, id)
		}
	}
	if len(sessions) == 0 {
		s.rememberLocalErasureEdges(ids)
	}
	remember := func(part, kind, id string) {
		if !validGraphPartition(part) || part == QuarantinePartitionKey {
			return
		}
		key := [3]string{part, kind, id}
		if !s.scopedDenied[key] {
			if s.scopedDenied == nil {
				s.scopedDenied = map[[3]string]bool{}
			}
			s.scopedDenied[key] = true
			s.ScopedDenials = append(s.ScopedDenials, scopedGraphDenial{part, jsonGraphDenial{kind, id, graphTime(e.actor.Now)}})
		}
	}
	links := map[string]bool{}
	keys := map[string]bool{}
	for id := range sessions {
		keys[id] = true
	}
	for id := range ids {
		keys[id] = true
		e.deny("record", id)
		r, found := s.Records[id]
		if found {
			remember(r.PartitionKey, "record", id)
			if sessions[r.Source.SessionID] {
				for session := range sessions {
					remember(r.PartitionKey, "session", session)
				}
			}
			l := s.Lineages[r.LineageID]
			if l.HeadRecordID == id {
				e.deny("lineage", l.ID)
				remember(l.PartitionKey, "lineage", l.ID)
				keys[l.ID] = true
				l.HeadRecordID = ""
				l.RetiredAt = graphOptionalTime(&e.actor.Now)
				l.Pinned, l.PinnedAt, l.PinnedBy = false, nil, ""
				s.Lineages[l.ID] = l
			}
			delete(s.Records, id)
		}
	}
	for id, v := range s.Records {
		if ids[v.SupersededBy] {
			v.SupersededBy = ""
			// A former version must not regain visibility if its lineage has no head.
			if s.Lineages[v.LineageID].HeadRecordID != v.ID {
				t := recordSecond(e.actor.Now)
				v.DeletedAt = &t
			}
		}
		v.Supersedes = slices.DeleteFunc(slices.Clone(v.Supersedes), func(id string) bool { return ids[id] })
		s.Records[id] = v
	}
	for _, row := range s.Evidence {
		if !ids[row.RecordID] {
			continue
		}
		keys[row.RevisionID] = true
		switch row.ObjectKind {
		case "link":
			links[s.LinkRevisions[row.RevisionID].LinkID] = true
		case "mention":
			delete(s.Mentions, row.RevisionID)
		case "assignment":
			delete(s.Assignments, row.RevisionID)
		case "entity":
			delete(s.Entities, row.RevisionID)
		case "entity_decision":
			delete(s.Decisions, row.RevisionID)
		}
	}
	for id, a := range s.Assignments {
		if (a.EntityID != "" && s.Entities[a.EntityID].ID == "") || s.Mentions[a.MentionID].ID == "" {
			keys[id] = true
			delete(s.Assignments, id)
		}
	}
	for {
		pruned := false
		for id, a := range s.Assignments {
			if a.PreviousRevisionID != "" && s.Assignments[a.PreviousRevisionID].RevisionID == "" {
				keys[id] = true
				delete(s.Assignments, id)
				pruned = true
			}
		}
		if !pruned {
			break
		}
	}
	for id, m := range s.Mentions {
		if m.HeadAssignmentID != "" && s.Assignments[m.HeadAssignmentID].RevisionID == "" {
			m.HeadAssignmentID = "" // unresolved, not the previous assignment
			s.Mentions[id] = m
		}
	}
	for id, d := range s.Decisions {
		if slices.ContainsFunc(d.Changes, func(c MentionAssignmentChange) bool {
			return s.Assignments[c.After.RevisionID].RevisionID == "" ||
				(c.Before.RevisionID != "" && s.Assignments[c.Before.RevisionID].RevisionID == "")
		}) {
			keys[id] = true
			delete(s.Decisions, id)
		}
	}
	for id, l := range s.Links {
		if links[id] || s.denials[[2]string{"lineage", l.SrcLineageID}] || s.denials[[2]string{"lineage", l.DstLineageID}] {
			e.deny("assertion", id)
			remember(l.PartitionKey, "assertion", id)
			keys[id] = true
			delete(s.Links, id)
		}
	}
	for id, v := range s.LinkRevisions {
		if s.Links[v.LinkID].LinkID == "" {
			keys[id] = true
			delete(s.LinkRevisions, id)
		}
	}
	s.Evidence = slices.DeleteFunc(s.Evidence, func(row jsonGraphEvidence) bool {
		switch row.ObjectKind {
		case "link":
			return s.LinkRevisions[row.RevisionID].RevisionID == ""
		case "mention":
			return s.Mentions[row.RevisionID].ID == ""
		case "assignment":
			return s.Assignments[row.RevisionID].RevisionID == ""
		case "entity":
			return s.Entities[row.RevisionID].ID == ""
		case "entity_decision":
			return s.Decisions[row.RevisionID].ID == ""
		}
		return true
	})
	s.QuarantinedAssertions = slices.DeleteFunc(s.QuarantinedAssertions, func(a jsonQuarantinedAssertion) bool {
		return ids[a.Src] || ids[a.Dst] || slices.ContainsFunc(a.Evidence, func(ev GraphEvidence) bool { return ids[ev.RecordID] })
	})
	s.LegacyConflicts = slices.DeleteFunc(slices.Clone(s.LegacyConflicts), func(c JSONLegacyConflict) bool { return ids[c.RecordID] })
	for id, l := range s.Lineages {
		if l.HeadRecordID == "" && s.denials[[2]string{"lineage", id}] {
			retained := false
			for _, rec := range s.Records {
				if rec.LineageID == id {
					retained = true
					break
				}
			}
			if !retained {
				delete(s.Lineages, id)
			}
		}
	}
	workDenials := map[graphErasureEdge]bool{}
	for id := range keys {
		workDenials[graphErasureEdge{"work", id, id}] = true
		s.erasedWork[id] = true
	}
	s.rememberErasureEdges(workDenials)
	s.dropErasedWork(keys)
}

func (s *jsonGraphSnapshot) rememberLocalErasureEdges(ids map[string]bool) {
	edges := map[graphErasureEdge]bool{}
	for id := range ids {
		if r, ok := s.Records[id]; ok {
			edges[graphErasureEdge{"session", r.Source.SessionID, id}] = true
			for _, sibling := range s.Records {
				if sibling.LineageID == r.LineageID && sibling.ID != id {
					edges[graphErasureEdge{"record", id, sibling.ID}] = true
					edges[graphErasureEdge{"record", sibling.ID, id}] = true
				}
			}
		}
	}
	// Keep both incoming and outgoing dependencies across an erased version.
	sources := map[string][]string{}
	for _, row := range s.Evidence {
		if row.ObjectKind == "link" && row.Role == EvidenceSource && s.Links[s.LinkRevisions[row.RevisionID].LinkID].Kind == LinkDerivedFrom {
			sources[row.RevisionID] = append(sources[row.RevisionID], row.RecordID)
		}
	}
	for _, row := range s.Evidence {
		if row.ObjectKind != "link" || row.Role == EvidenceSource {
			continue
		}
		for _, to := range sources[row.RevisionID] {
			if ids[row.RecordID] || ids[to] {
				edges[graphErasureEdge{"record", row.RecordID, to}] = true
			}
		}
	}
	s.rememberErasureEdges(edges)
}

func (s *jsonGraphSnapshot) dropErasedWork(keys map[string]bool) {
	s.Work = slices.DeleteFunc(s.Work, func(w GraphWork) bool {
		return !(w.Kind == GraphWorkMarkdown && strings.HasPrefix(w.Key, recordForgetPrefix)) && workReferences(w, func(id string) bool { return keys[id] })
	})
	// putWork can run in this same mutation; indices must refer to the new slice.
	clear(s.workKeys)
	for i, w := range s.Work {
		s.workKeys[[2]string{string(w.Kind), w.Key}] = i
	}
}
