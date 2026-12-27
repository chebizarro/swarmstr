package memory

import (
	"cmp"
	"encoding/json"
	"slices"
	"strings"
)

// GraphWorkRef identifies an authority object, independent of the work key and
// payload. A record ID identifies one version; link revisions have their own IDs.
type GraphWorkRef struct {
	Kind string `json:"kind"`
	ID   string `json:"id"`
}

func (r GraphWorkRef) valid() bool {
	switch r.Kind {
	case "record", "lineage", "link", "link_revision", "mention", "assignment", "entity", "entity_decision", "session", "replica_object", "sync_event":
		return validGraphDiskID(r.ID)
	default:
		return false
	}
}

func sortWorkRefs(refs []GraphWorkRef) []GraphWorkRef {
	slices.SortFunc(refs, func(a, b GraphWorkRef) int { return cmp.Or(cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.ID, b.ID)) })
	return slices.Compact(refs)
}

func workRefsJSON(refs []GraphWorkRef) string {
	if len(refs) == 0 {
		return "[]"
	}
	return recordJSON(refs)
}

func (w GraphWork) forgetCleanup() bool {
	return w.Kind == GraphWorkMarkdown && strings.HasPrefix(w.Key, recordForgetPrefix)
}

// Only migration reads opaque payloads. Known producers have unambiguous
// refs; older generic jobs are matched conservatively against known typed IDs.
func legacyWorkRefs(w GraphWork, catalog map[string][]GraphWorkRef) []GraphWorkRef {
	switch {
	case isMemoryProjectionWork(w):
		return []GraphWorkRef{{"record", projectionWorkID(w.Key)}}
	case w.forgetCleanup():
		return []GraphWorkRef{{"record", strings.TrimPrefix(w.Key, recordForgetPrefix)}}
	case w.Kind == GraphWorkEnrichment:
		if j, err := decodeEnrichmentJob(w); err == nil {
			return sortWorkRefs([]GraphWorkRef{{"lineage", w.Key}, {"record", j.Version}})
		}
	case w.Kind == GraphWorkCuration && (w.Key == curationDiagnosticsKey || isCurationSubjectKey(w.Key)), w.Kind == GraphWorkMarkdown && w.Key == durableWorkKey:
		return nil // A subject scan or whole-store rebuild has no object dependency.
	}
	refs := slices.Clone(catalog[w.Key])
	var visit func(any)
	visit = func(v any) {
		switch x := v.(type) {
		case string:
			refs = append(refs, catalog[x]...)
		case []any:
			for _, item := range x {
				visit(item)
			}
		case map[string]any:
			for k, item := range x {
				visit(k)
				visit(item)
			}
		}
	}
	var body any
	if json.Unmarshal(w.Payload, &body) == nil {
		visit(body)
	}
	return sortWorkRefs(refs)
}

func (s *jsonGraphSnapshot) migrateWorkRefs() {
	catalog := map[string][]GraphWorkRef{}
	add := func(kind, id string) { catalog[id] = append(catalog[id], GraphWorkRef{kind, id}) }
	for id, r := range s.Records {
		add("record", id)
		if r.Source.SessionID != "" {
			add("session", r.Source.SessionID)
		}
	}
	for id := range s.Lineages {
		add("lineage", id)
	}
	for id := range s.Links {
		add("link", id)
	}
	for id := range s.LinkRevisions {
		add("link_revision", id)
	}
	for id := range s.Mentions {
		add("mention", id)
	}
	for id := range s.Assignments {
		add("assignment", id)
	}
	for id := range s.Entities {
		add("entity", id)
	}
	for id := range s.Decisions {
		add("entity_decision", id)
	}
	for i, w := range s.Work {
		s.Work[i].Refs = legacyWorkRefs(w, catalog)
	}
	for i, w := range s.SyncSignerWork {
		s.SyncSignerWork[i].Refs = w.dependencyRefs(s)
	}
}

func (s *jsonGraphSnapshot) indexWork() {
	s.workKeys = make(map[[2]string]int, len(s.Work))
	s.workByRef = map[GraphWorkRef][]int{}
	for i, w := range s.Work {
		s.indexWorkRow(i, w)
	}
}

func (s *jsonGraphSnapshot) indexWorkRow(i int, w GraphWork) {
	s.workKeys[[2]string{string(w.Kind), w.Key}] = i
	if !w.forgetCleanup() {
		for _, r := range w.Refs {
			s.workByRef[r] = append(s.workByRef[r], i)
		}
	}
}

func (s *jsonGraphSnapshot) appendWork(w GraphWork) {
	s.indexWorkRow(len(s.Work), w)
	s.Work = append(s.Work, w)
}

func (s *jsonGraphSnapshot) dropErasedWork(refs map[GraphWorkRef]bool) {
	drop := map[int]bool{}
	for ref := range refs {
		for _, i := range s.workByRef[ref] {
			drop[i] = true
		}
	}
	if len(drop) != 0 {
		keep := s.Work[:0]
		for i, w := range s.Work {
			if !drop[i] {
				keep = append(keep, w)
			}
		}
		clear(s.Work[len(keep):])
		s.Work = keep
		s.indexWork()
	}
	s.dropSignerWork(refs)
}

func (s *jsonGraphSnapshot) workBlocked(r GraphWorkRef) bool {
	if s.erasedWork[r] || s.erasedWork[GraphWorkRef{"", r.ID}] {
		return true
	}
	switch r.Kind {
	case "session":
		return s.forgotten[r.ID]
	case "record":
		return s.denials[[2]string{"record", r.ID}] || s.Records[r.ID].DeletedAt != nil
	case "lineage":
		return s.denials[[2]string{"lineage", r.ID}] || s.Lineages[r.ID].RetiredAt != nil
	case "link":
		return s.denials[[2]string{"assertion", r.ID}]
	case "replica_object":
		return s.denials[[2]string{"replica_object", r.ID}]
	}
	return false
}

func evidenceWorkRef(kind, id string) GraphWorkRef {
	if kind == "link" {
		kind = "link_revision"
	}
	return GraphWorkRef{kind, id}
}

// Include objects whose visibility depends on the forgotten version, without
// cancelling jobs for a historical version's still-live lineage head.
func (s *jsonGraphSnapshot) forgottenVersionWorkRefs(id string) map[GraphWorkRef]bool {
	refs := map[GraphWorkRef]bool{{"record", id}: true}
	r := s.Records[id]
	if r.LineageID != "" && s.Lineages[r.LineageID].HeadRecordID == id {
		refs[GraphWorkRef{"lineage", r.LineageID}] = true
	}
	for _, ev := range s.Evidence {
		if ev.RecordID == id {
			refs[evidenceWorkRef(ev.ObjectKind, ev.RevisionID)] = true
		}
	}
	for _, l := range s.Links {
		if refs[GraphWorkRef{"lineage", l.SrcLineageID}] || refs[GraphWorkRef{"lineage", l.DstLineageID}] {
			refs[GraphWorkRef{"link", l.LinkID}] = true
		}
	}
	for id, v := range s.LinkRevisions {
		if refs[GraphWorkRef{"link_revision", id}] {
			refs[GraphWorkRef{"link", v.LinkID}] = true
		}
	}
	for id, v := range s.LinkRevisions {
		if refs[GraphWorkRef{"link", v.LinkID}] {
			refs[GraphWorkRef{"link_revision", id}] = true
		}
	}
	for id, m := range s.Mentions {
		if m.RecordID == r.ID {
			refs[GraphWorkRef{"mention", id}] = true
		}
	}
	for id, a := range s.Assignments {
		if refs[GraphWorkRef{"mention", a.MentionID}] {
			refs[GraphWorkRef{"assignment", id}] = true
		}
	}
	for id, d := range s.Decisions {
		if slices.ContainsFunc(d.Changes, func(c MentionAssignmentChange) bool {
			return refs[GraphWorkRef{"assignment", c.Before.RevisionID}] || refs[GraphWorkRef{"assignment", c.After.RevisionID}]
		}) {
			refs[GraphWorkRef{"entity_decision", id}] = true
		}
	}
	return refs
}

func syncLocalWorkRef(kind, id string) GraphWorkRef {
	if kind == "version" {
		kind = "record"
	}
	return GraphWorkRef{kind, id}
}

// Signer work names the same local graph inputs that the publisher will read;
// sealed receives know only their verified event ID until decryption.
func (w syncSignerWork) dependencyRefs(s *jsonGraphSnapshot) []GraphWorkRef {
	if w.EventID != "" {
		return []GraphWorkRef{{"sync_event", w.EventID}}
	}
	var all []GraphWorkRef
	add := func(kind, id string) {
		r := GraphWorkRef{kind, id}
		if r.valid() {
			all = append(all, r)
		}
	}
	evidence := func(kind, id string) {
		add(kind, id)
		if s != nil {
			for _, e := range s.Evidence {
				if e.ObjectKind == kind && e.RevisionID == id {
					add("record", e.RecordID)
				}
			}
		}
	}
	for _, c := range w.Changes {
		switch c.Kind {
		case "lineage":
			add("lineage", c.ID)
			if s != nil {
				add("record", s.Lineages[c.ID].HeadRecordID)
			}
		case "link":
			add("link", c.ID)
			if s != nil {
				l := s.Links[c.ID]
				add("lineage", l.SrcLineageID)
				add("lineage", l.DstLineageID)
				add("link_revision", l.HeadRevisionID)
				for _, e := range s.Evidence {
					if e.ObjectKind == "link" && e.RevisionID == l.HeadRevisionID {
						add("record", e.RecordID)
					}
				}
			}
		case "assignment", "mention":
			// Assignment change receipts name their mention, not the revision.
			evidence("mention", c.ID)
			if s != nil {
				m := s.Mentions[c.ID]
				add("record", m.RecordID)
				evidence("assignment", m.HeadAssignmentID)
			}
		case "record", "entity", "entity_decision":
			evidence(c.Kind, c.ID)
		}
	}
	return sortWorkRefs(all)
}

func (s *jsonGraphSnapshot) indexSignerWork() {
	s.signerByRef = map[GraphWorkRef][]int{}
	for i, w := range s.SyncSignerWork {
		for _, ref := range w.Refs {
			s.signerByRef[ref] = append(s.signerByRef[ref], i)
		}
	}
}

func (s *jsonGraphSnapshot) dropSignerWork(refs map[GraphWorkRef]bool) {
	drop := map[int]bool{}
	for ref := range refs {
		for _, i := range s.signerByRef[ref] {
			drop[i] = true
		}
	}
	if len(drop) == 0 {
		return
	}
	keep := s.SyncSignerWork[:0]
	for i, w := range s.SyncSignerWork {
		if !drop[i] {
			keep = append(keep, w)
		}
	}
	clear(s.SyncSignerWork[len(keep):])
	s.SyncSignerWork = keep
	s.indexSignerWork()
}

// SQLite sync reducers use a graph snapshot without general work, and apply
// the same targets to their SQL reverse indexes before committing.
func (s *jsonGraphSnapshot) revokeWork(refs map[GraphWorkRef]bool) {
	s.dropErasedWork(refs)
	if !s.sqliteDraft {
		return
	}
	if s.revokedWorkRefs == nil {
		s.revokedWorkRefs = map[GraphWorkRef]bool{}
	}
	for r := range refs {
		s.revokedWorkRefs[r] = true
	}
}

func (r *syncReplica) revokeLinkWork(refs map[GraphWorkRef]bool, id string) {
	if id == "" {
		return
	}
	refs[GraphWorkRef{"link", id}] = true
	if r.load != nil {
		r.load.linkWork(id, refs)
	}
	for rev, v := range r.graph.LinkRevisions {
		if v.LinkID == id {
			refs[GraphWorkRef{"link_revision", rev}] = true
		}
	}
}

func isCurationSubjectKey(key string) bool {
	var fields []string
	return json.Unmarshal([]byte(key), &fields) == nil && len(fields) == 2 && validGraphPartition(fields[0]) && fields[1] != ""
}
