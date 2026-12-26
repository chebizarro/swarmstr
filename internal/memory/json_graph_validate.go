package memory

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"
)

func decodeJSONGraph(raw []byte) (*jsonGraphSnapshot, error) {
	if !utf8.Valid(raw) {
		return nil, invalidGraph("invalid UTF-8 in JSON authority")
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	if err := rejectDuplicateGraphKeys(d); err != nil {
		return nil, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, err
	}
	var version int
	if err := json.Unmarshal(fields["schema_version"], &version); err != nil {
		return nil, err
	}
	if version < 1 || version > jsonGraphSchemaVersion {
		return nil, fmt.Errorf("unsupported JSON memory schema version %d", version)
	}
	// V1 has no candidate collection. Keep strict field validation for both
	// versions and migrate in memory; the next commit writes the current envelope.
	_, hasCandidates := fields["candidates"]
	if version == 1 && hasCandidates {
		return nil, invalidGraph("unknown JSON authority field candidates in schema v1")
	}
	// Null and missing collections are corrupt, not empty.
	typ := reflect.TypeFor[jsonGraphSnapshot]()
	for i := 0; i < typ.NumField(); i++ {
		name, option, _ := strings.Cut(typ.Field(i).Tag.Get("json"), ",")
		if name == "" || (version == 1 && name == "candidates") {
			continue
		}
		b, ok := fields[name]
		if !ok && option == "omitempty" {
			continue
		} // Compatible additive collections may be absent in older envelopes.
		if !ok || bytes.Equal(b, []byte("null")) {
			return nil, invalidGraph("missing JSON authority field " + name)
		}
	}
	var s jsonGraphSnapshot
	if err := decodeJSONGraphValue(raw, &s); err != nil {
		return nil, err
	}
	if version == 1 {
		s.Candidates = map[string]ReflectionCandidate{}
	}
	if version < jsonGraphSchemaVersion {
		s.migrateWorkRefs()
		s.SchemaVersion = jsonGraphSchemaVersion
	}
	if err := s.validate(); err != nil {
		return nil, err
	}
	s.indexLineageIDs()
	return &s, nil
}

func rejectDuplicateGraphKeys(d *json.Decoder) error {
	tok, err := d.Token()
	if err != nil {
		return err
	}
	switch tok {
	case json.Delim('{'):
		seen := map[string]bool{}
		for d.More() {
			token, err := d.Token()
			if err != nil {
				return err
			}
			key, ok := token.(string)
			if !ok || seen[key] {
				return invalidGraph("duplicate JSON authority key")
			}
			seen[key] = true
			if err := rejectDuplicateGraphKeys(d); err != nil {
				return err
			}
		}
		_, err = d.Token()
	case json.Delim('['):
		for d.More() {
			if err := rejectDuplicateGraphKeys(d); err != nil {
				return err
			}
		}
		_, err = d.Token()
	}
	return err
}

func (s *jsonGraphSnapshot) validate() error {
	for id, c := range s.Candidates {
		if err := validateStoredReflectionCandidate(id, c); err != nil {
			return err
		}
	}
	if err := validateReplicaLedger(s); err != nil {
		return err
	}
	if !validateSyncObjects(s.SyncObjects) {
		return invalidGraph("invalid sync object mapping")
	}
	publications := map[[2]string]bool{}
	for _, p := range s.SyncPublications {
		key := [2]string{p.Space, p.OperationID}
		if publications[key] || !p.valid() {
			return invalidGraph("invalid memory sync publication")
		}
		publications[key] = true
	}
	s.forgotten = map[string]bool{}
	for _, id := range s.ForgottenSessions {
		if !validGraphDiskID(id) || s.forgotten[id] {
			return invalidGraph("invalid or duplicate forgotten session")
		}
		s.forgotten[id] = true
	}
	edges := map[graphErasureEdge]bool{}
	s.erasedWork = map[GraphWorkRef]bool{}
	for _, edge := range s.ErasureEdges {
		if (edge.Kind != "record" && edge.Kind != "session" && edge.Kind != "work") || !validGraphDiskID(edge.From) || !validGraphDiskID(edge.To) || edges[edge] {
			return invalidGraph("invalid erasure edge")
		}
		edges[edge] = true
		if edge.Kind == "work" {
			kind, _ := strings.CutPrefix(edge.To, "ref:")
			if edge.To == edge.From {
				kind = ""
			}
			s.erasedWork[GraphWorkRef{kind, edge.From}] = true
		}
	}
	s.denials = map[[2]string]bool{}
	for _, d := range s.Denials {
		k := [2]string{d.Kind, d.ID}
		if !validGraphDiskID(d.ID) || s.denials[k] {
			return invalidGraph("invalid or duplicate graph denial")
		}
		switch d.Kind {
		case "record", "lineage", "assertion", "replica_object":
		default:
			return invalidGraph("invalid graph denial kind")
		}
		s.denials[k] = true
	}
	s.scopedDenied = map[[3]string]bool{}
	for _, d := range s.ScopedDenials {
		key := [3]string{d.PartitionKey, d.Kind, d.ID}
		if !validGraphPartition(d.PartitionKey) || d.PartitionKey == QuarantinePartitionKey || !validGraphDiskID(d.ID) || s.scopedDenied[key] {
			return invalidGraph("invalid scoped denial")
		}
		switch d.Kind {
		case "record", "lineage", "assertion", "session", "replica_object":
		default:
			return invalidGraph("invalid scoped denial kind")
		}
		s.scopedDenied[key] = true
	}
	for id, l := range s.Lineages {
		if !validGraphDiskID(id) || id != l.ID || !validGraphPartition(l.PartitionKey) || l.CreatedAt.IsZero() {
			return invalidGraph("invalid lineage identity, partition or time")
		}
		if l.HeadRecordID == "" {
			if l.RetiredAt == nil {
				return invalidGraph("active lineage has no head")
			}
		} else if head, ok := s.Records[l.HeadRecordID]; !ok || head.LineageID != id || head.PartitionKey != l.PartitionKey ||
			(l.RetiredAt == nil && (head.DeletedAt != nil || head.SupersededBy != "")) {
			return invalidGraph("inconsistent lineage head")
		}
	}
	for id, r := range s.Records {
		l := s.Lineages[r.LineageID]
		if !validGraphDiskID(id) || r.ID != id || l.ID == "" || r.PartitionKey != l.PartitionKey || strings.TrimSpace(r.Text) == "" ||
			r.CreatedAt.IsZero() || r.UpdatedAt.IsZero() || !(r.Confidence >= 0 && r.Confidence <= 1) || !(r.Salience >= 0 && r.Salience <= 1) ||
			NormalizeMemoryRecordScope(r.Scope) != r.Scope || NormalizeMemoryRecordType(r.Type) != r.Type ||
			(r.OriginClass != "" && !IsMemoryOriginClassValid(r.OriginClass)) || (r.SessionKind != "" && !IsMemorySessionKindValid(r.SessionKind)) ||
			s.forgotten[r.Source.SessionID] || s.denials[[2]string{"record", r.ID}] || s.scopedDenied[[3]string{r.PartitionKey, "record", r.ID}] || s.scopedDenied[[3]string{r.PartitionKey, "session", r.Source.SessionID}] {
			return invalidGraph("invalid record or inconsistent record lineage")
		}
		if r.ValidUntil != nil && r.ValidUntil.Unix() <= r.ValidFrom.Unix() {
			return invalidGraph("invalid record validity interval")
		}
		if r.PartitionKey == QuarantinePartitionKey {
			if reason, ok := r.Metadata["quarantine_reason"].(string); !ok || reason == "" {
				return invalidGraph("missing record quarantine reason")
			}
		} else if parts := diskPartitionParts(r.PartitionKey); parts[0] != r.Scope {
			return invalidGraph("record scope does not match partition")
		}
		for _, v := range append(slices.Clone(r.Supersedes), r.SupersededBy) {
			if v == "" {
				continue
			}
			if other, ok := s.Records[v]; !ok || other.PartitionKey != r.PartitionKey {
				return invalidGraph("invalid record lifecycle pointer")
			}
		}
	}
	s.linkKeys = map[jsonLinkKey]string{}
	for id, l := range s.Links {
		key := linkKey(l)
		src, dst := s.Lineages[l.SrcLineageID], s.Lineages[l.DstLineageID]
		if !validGraphDiskID(id) || l.LinkID != id || !validGraphDiskID(l.Producer) || !validGraphDiskID(l.AssertionKey) ||
			!l.Kind.Valid() || l.Kind == LinkMentions || l.PartitionKey == QuarantinePartitionKey || (l.Kind != LinkSupersedes && src.ID == dst.ID) ||
			(l.Kind == LinkContradicts && l.SrcLineageID > l.DstLineageID) || src.ID == "" || dst.ID == "" ||
			src.PartitionKey != l.PartitionKey || dst.PartitionKey != l.PartitionKey || s.linkKeys[key] != "" ||
			s.LinkRevisions[l.HeadRevisionID].LinkID != id || s.denials[[2]string{"assertion", id}] || s.scopedDenied[[3]string{l.PartitionKey, "assertion", id}] {
			return invalidGraph("invalid or duplicate link")
		}
		s.linkKeys[key] = id
	}
	for id, r := range s.LinkRevisions {
		l := s.Links[r.LinkID]
		if !validGraphDiskID(id) || r.RevisionID != id || l.LinkID == "" || !r.State.Valid() || !(r.Confidence >= 0 && r.Confidence <= 1) ||
			r.CreatedAt.IsZero() || (r.ValidFrom != nil && r.ValidUntil != nil && !r.ValidFrom.Before(*r.ValidUntil)) ||
			(r.PreviousRevisionID != "" && (r.PreviousRevisionID == id || s.LinkRevisions[r.PreviousRevisionID].LinkID != r.LinkID)) {
			return invalidGraph("invalid link revision")
		}
		if err := s.validateProvenance(r.Provenance, l.PartitionKey); err != nil {
			return err
		}
		if err := validateGraphLinkEvidence(l, r, func(id string) (graphRecordRef, error) {
			rec := s.Records[id]
			return graphRecordRef{rec.LineageID, rec.Text, taintBits(rec.Taint)}, nil
		}); err != nil {
			return err
		}
	}
	for id, v := range s.Entities {
		if !validGraphDiskID(id) || id != v.ID || !v.Kind.Valid() || !validGraphPartition(v.PartitionKey) || v.PartitionKey == QuarantinePartitionKey || v.CreatedAt.IsZero() {
			return invalidGraph("invalid entity")
		}
		if err := s.validateProvenance(v.Provenance, v.PartitionKey); err != nil {
			return err
		}
	}
	s.mentionKeys = map[jsonMentionKey]string{}
	s.aliases = map[string][]EntityAlias{}
	for id, m := range s.Mentions {
		r := s.Records[m.RecordID]
		key := mentionKey(m)
		if !validGraphDiskID(id) || m.ID != id || r.ID == "" || r.PartitionKey == QuarantinePartitionKey || !m.Kind.Valid() ||
			!(m.Confidence >= 0 && m.Confidence <= 1) || m.NormalizedLabel != graphNormalizeLabel(m.Label) || m.NormalizedLabel == "" ||
			m.ByteStart < 0 || m.ByteEnd <= m.ByteStart || m.ByteEnd > len(r.Text) || r.Text[m.ByteStart:m.ByteEnd] != m.Label ||
			s.mentionKeys[key] != "" {
			return invalidGraph("invalid or duplicate mention")
		}
		s.mentionKeys[key] = id
		if err := s.validateProvenance(m.Provenance, r.PartitionKey); err != nil {
			return err
		}
		if m.HeadAssignmentID != "" {
			a := s.Assignments[m.HeadAssignmentID]
			if a.MentionID != id {
				return invalidGraph("invalid mention assignment head")
			}
			if a.EntityID != "" && r.DeletedAt == nil && s.Lineages[r.LineageID].RetiredAt == nil &&
				!slices.ContainsFunc(a.Provenance.Evidence, func(e GraphEvidence) bool {
					dep := s.Records[e.RecordID]
					return dep.DeletedAt != nil || s.Lineages[dep.LineageID].RetiredAt != nil
				}) {
				s.aliases[a.EntityID] = append(s.aliases[a.EntityID], EntityAlias{a.EntityID, m.ID, m.NormalizedLabel, m.Label})
			}
		}
	}
	for _, aliases := range s.aliases {
		sort.Slice(aliases, func(i, j int) bool {
			a, b := s.Records[s.Mentions[aliases[i].MentionID].RecordID], s.Records[s.Mentions[aliases[j].MentionID].RecordID]
			if !a.CreatedAt.Equal(b.CreatedAt) {
				return a.CreatedAt.Before(b.CreatedAt)
			}
			return aliases[i].MentionID < aliases[j].MentionID
		})
	}
	for id, a := range s.Assignments {
		m := s.Mentions[a.MentionID]
		part := s.Records[m.RecordID].PartitionKey
		if !validGraphDiskID(id) || a.RevisionID != id || m.ID == "" || a.CreatedAt.IsZero() ||
			(a.EntityID != "" && (s.Entities[a.EntityID].Kind != m.Kind || s.Entities[a.EntityID].PartitionKey != part)) ||
			(a.PreviousRevisionID != "" && (a.PreviousRevisionID == id ||
				(s.Assignments[a.PreviousRevisionID].RevisionID != "" && s.Assignments[a.PreviousRevisionID].MentionID != a.MentionID))) {
			return invalidGraph("invalid assignment")
		}
		if err := s.validateProvenance(a.Provenance, part); err != nil {
			return err
		}
	}
	// Local-only erasure may leave an opaque predecessor ID whose payload
	// was purged. Never reinterpret it or select a different historical head.
	if hasRevisionCycle(s.LinkRevisions, func(v MemoryLinkRevision) string { return v.PreviousRevisionID }) ||
		hasRevisionCycle(s.Assignments, func(v MentionAssignment) string { return v.PreviousRevisionID }) {
		return invalidGraph("cyclic graph revision history")
	}
	for id, d := range s.Decisions {
		if !validGraphDiskID(id) || id != d.ID || !d.Operation.Valid() || !validGraphPartition(d.PartitionKey) || d.CreatedAt.IsZero() ||
			len(d.Changes) == 0 || len(d.Changes) > 200 || (d.Operation == EntityUndo) != (d.InverseOf != "") || d.InverseOf == id {
			return invalidGraph("invalid entity decision")
		}
		if err := s.validateProvenance(d.Provenance, d.PartitionKey); err != nil {
			return err
		}
		for _, c := range d.Changes {
			if c.After.DecisionID != id || c.After.PreviousRevisionID != c.Before.RevisionID || !reflect.DeepEqual(s.Assignments[c.After.RevisionID], c.After) ||
				(c.Before.RevisionID != "" && !reflect.DeepEqual(s.Assignments[c.Before.RevisionID], c.Before)) ||
				s.Records[s.Mentions[c.After.MentionID].RecordID].PartitionKey != d.PartitionKey {
				return invalidGraph("invalid entity decision assignment")
			}
		}
	}
	if err := s.validateEvidence(); err != nil {
		return err
	}
	s.workKeys = map[[2]string]int{}
	for i, w := range s.Work {
		k := [2]string{string(w.Kind), w.Key}
		if _, ok := s.workKeys[k]; ok || w.Attempts < 0 {
			return invalidGraph("invalid or duplicate graph work")
		}
		probe := w
		probe.Attempts, probe.LastError = 0, ""
		if _, err := normalizeGraphWork(probe); err != nil {
			return err
		}
		s.workKeys[k] = i
	}
	s.indexWork()
	s.indexSignerWork()
	seenAssertion := map[string]bool{}
	for _, a := range s.QuarantinedAssertions {
		if !validGraphDiskID(a.ID) || seenAssertion[a.ID] || a.Src == "" || a.Dst == "" || a.Origin == "" || a.Reason == "" ||
			(a.Kind != LinkSupersedes && a.Kind != LinkDerivedFrom) ||
			!slices.Equal(a.Evidence, []GraphEvidence{{a.Src, EvidenceSource}, {a.Dst, EvidenceTarget}}) {
			return invalidGraph("invalid quarantined legacy assertion")
		}
		seenAssertion[a.ID] = true
	}
	s.buildRecallIndex()
	return nil
}

func (s *jsonGraphSnapshot) validateProvenance(p GraphProvenance, partition string) error {
	if _, err := normalizeGraphProvenance(p); err != nil {
		return err
	}
	for _, ev := range p.Evidence {
		if s.Records[ev.RecordID].PartitionKey != partition || partition == QuarantinePartitionKey {
			return invalidGraph("invalid graph provenance partition")
		}
	}
	return nil
}

// The evidence rows must match the exact authoritative provenance and implied
// sources, including history. Never admit an orphan, extra or missing row.
func (s *jsonGraphSnapshot) validateEvidence() error {
	expected := map[jsonGraphEvidence]bool{}
	add := func(k, id string, p GraphProvenance, source ...string) {
		for _, ev := range graphEvidenceEntries(p, source...) {
			expected[jsonGraphEvidence{k, id, ev}] = true
		}
	}
	for id, v := range s.LinkRevisions {
		add("link", id, v.Provenance)
	}
	for id, v := range s.Entities {
		add("entity", id, v.Provenance)
	}
	for id, v := range s.Mentions {
		add("mention", id, v.Provenance, v.RecordID)
	}
	for id, v := range s.Assignments {
		add("assignment", id, v.Provenance, s.Mentions[v.MentionID].RecordID)
	}
	for id, v := range s.Decisions {
		var src []string
		for _, c := range v.Changes {
			src = append(src, s.Mentions[c.After.MentionID].RecordID)
		}
		add("entity_decision", id, v.Provenance, src...)
	}
	for _, row := range s.Evidence {
		if !expected[row] {
			return invalidGraph("unexpected graph evidence row")
		}
		delete(expected, row)
	}
	if len(expected) > 0 {
		return invalidGraph("missing graph evidence row")
	}
	return nil
}

func validGraphDiskID(s string) bool { return s != "" && graphID(s) == s }

func diskPartitionParts(key string) []string {
	raw, ok := strings.CutPrefix(key, "mg1:")
	var parts []string
	if !ok || json.Unmarshal([]byte(raw), &parts) != nil || len(parts) < 2 {
		return nil
	}
	expected, err := encodePartitionKey(parts[0], parts[1:]...)
	if err != nil || expected != key {
		return nil
	}
	switch parts[0] {
	case MemoryRecordScopeUser, MemoryRecordScopeTeam, MemoryRecordScopeSession, MemoryRecordScopeLocal:
		if len(parts) == 2 {
			return parts
		}
	case MemoryRecordScopeProject, MemoryRecordScopeAgent:
		if len(parts) == 3 {
			return parts
		}
	}
	return nil
}
func validGraphPartition(key string) bool {
	return key == QuarantinePartitionKey || diskPartitionParts(key) != nil
}

// Iterative O(n) walk avoids stack growth on arbitrary on-disk histories.
func hasRevisionCycle[T any](revisions map[string]T, prev func(T) string) bool {
	done := make(map[string]bool, len(revisions))
	for id := range revisions {
		if done[id] {
			continue
		}
		seen := map[string]bool{}
		for id != "" && !done[id] {
			if seen[id] {
				return true
			}
			r, ok := revisions[id]
			if !ok {
				break
			}
			seen[id] = true
			id = prev(r)
		}
		for id := range seen {
			done[id] = true
		}
	}
	return false
}
