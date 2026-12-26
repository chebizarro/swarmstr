package memory

import "slices"

// Implement the existing phase-1 local_only record mutation, not session
// erasure or external cleanup. A removal drops affected evidence payloads and
// fences replay; it never advances a retired lineage to an older version.
func (e *jsonGraphExecutor) purgeRecord(r MemoryRecord) {
	s := e.s
	deny := func(kind, id string) {
		key := [2]string{kind, id}
		if !s.denials[key] {
			s.denials[key] = true
			s.Denials = append(s.Denials, jsonGraphDenial{kind, id, graphTime(e.actor.Now)})
		}
	}
	deny("record", r.ID)
	l := s.Lineages[r.LineageID]
	if l.HeadRecordID == r.ID {
		deny("lineage", l.ID)
		l.HeadRecordID = ""
		s.Lineages[l.ID] = l
	}
	delete(s.Records, r.ID)
	for id, v := range s.Records {
		if v.SupersededBy == r.ID {
			v.SupersededBy = ""
			// A former version must not regain visibility if its lineage has no head.
			if s.Lineages[v.LineageID].HeadRecordID != v.ID {
				t := recordSecond(e.actor.Now)
				v.DeletedAt = &t
			}
		}
		v.Supersedes = slices.DeleteFunc(slices.Clone(v.Supersedes), func(id string) bool { return id == r.ID })
		s.Records[id] = v
	}
	for _, row := range s.Evidence {
		if row.RecordID != r.ID {
			continue
		}
		switch row.ObjectKind {
		case "link":
			deny("assertion", s.LinkRevisions[row.RevisionID].LinkID)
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
			delete(s.Assignments, id)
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
			delete(s.Decisions, id)
		}
	}
	for id := range s.Links {
		if s.denials[[2]string{"assertion", id}] {
			delete(s.Links, id)
		}
	}
	for id, v := range s.LinkRevisions {
		if s.Links[v.LinkID].LinkID == "" {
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
	s.QuarantinedAssertions = slices.DeleteFunc(s.QuarantinedAssertions, func(a jsonQuarantinedAssertion) bool { return a.Src == r.ID || a.Dst == r.ID })
	s.LegacyConflicts = slices.DeleteFunc(slices.Clone(s.LegacyConflicts), func(c JSONLegacyConflict) bool { return c.RecordID == r.ID })
	s.Work = slices.DeleteFunc(s.Work, func(w GraphWork) bool {
		return s.denials[[2]string{"record", w.Key}] || s.denials[[2]string{"lineage", w.Key}] || s.denials[[2]string{"assertion", w.Key}]
	})
	// putWork can run in this same mutation; indices must refer to the new slice.
	clear(s.workKeys)
	for i, w := range s.Work {
		s.workKeys[[2]string{string(w.Kind), w.Key}] = i
	}
}
