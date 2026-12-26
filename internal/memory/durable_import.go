package memory

import (
	"context"
	"fmt"
	"io/fs"
	"maps"
	"path/filepath"
	"reflect"
	"slices"
)

// IngestDurableGraph restores only matching versions from a bound root. A
// missing or changed topic is not a delete and cannot implicitly edit a head.
func IngestDurableGraph(ctx context.Context, store any, binding DurableRootBinding) (DurableGraphReport, error) {
	incoming, report, err := loadDurableGraph(binding)
	if err != nil || incoming == nil {
		return report, err
	}
	switch a := store.(type) {
	case *HybridIndex:
		return a.importDurableGraph(ctx, binding, incoming, report)
	case *SQLiteBackend:
		err = a.importDurableGraph(ctx, binding, incoming, &report)
	case *JSONGraph:
		err = a.importDurableGraph(ctx, binding, incoming, &report)
	default:
		err = fmt.Errorf("durable graph authority unavailable")
	}
	return report, err
}

func (h *HybridIndex) importDurableGraph(ctx context.Context, b DurableRootBinding, s *jsonGraphSnapshot, r DurableGraphReport) (DurableGraphReport, error) {
	var err error
	switch a := h.authority.(type) {
	case *SQLiteBackend:
		err = a.importDurableGraph(ctx, b, s, &r)
	case *JSONGraph:
		err = a.importDurableGraph(ctx, b, s, &r)
	default:
		err = fmt.Errorf("durable graph authority unavailable")
	}
	return r, err
}

func (g *JSONGraph) importDurableGraph(ctx context.Context, b DurableRootBinding, incoming *jsonGraphSnapshot, report *DurableGraphReport) error {
	return g.editProjectionWork(ctx, func(current *jsonGraphSnapshot) bool {
		delta := durableDelta(current, incoming, b, report)
		if !mergeDurableSnapshot(current, delta) {
			return false
		}
		for id, r := range delta.Records {
			if r.DeletedAt == nil && r.SupersededBy == "" {
				current.enqueueProjection(projectionRecordKey(id, false), r.UpdatedAt)
			}
		}
		return true
	})
}

// ApplyDurableTopicEdit is explicit compare-and-set admission of an edited
// local topic. Only text-edit fields are taken from the file; identity, trust,
// lifecycle and pinning continue to come from the authority.
func ApplyDurableTopicEdit(ctx context.Context, authority GraphStore, binding DurableRootBinding, path, expectedHead string, actor GraphActor) (GraphReceipt, error) {
	if err := binding.validate(); err != nil {
		return GraphReceipt{}, err
	}
	if !actor.Admin || actor.PartitionKey != binding.PartitionKey || expectedHead == "" {
		return GraphReceipt{}, ErrGraphForbidden
	}
	path = filepath.Clean(path)
	var r MemoryRecord
	err := func() error {
		fileMemorySnapshotMu.Lock()
		defer fileMemorySnapshotMu.Unlock()
		paths, err := graphTopics(binding)
		if err != nil {
			return err
		}
		if paths[expectedHead] != path {
			return fs.ErrNotExist
		}
		var ok bool
		r, ok, err = ParseDurableMemoryFile(path)
		if err == nil && (!ok || r.ID != expectedHead || r.PartitionKey != binding.PartitionKey || r.DeletedAt != nil || r.SupersededBy != "") {
			return ErrGraphConflict
		}
		return err
	}()
	if err != nil {
		return GraphReceipt{}, err
	}
	actor.ManualOperator = false // Inherit admission and taint; file cannot grant a new origin.
	return authority.ApplyGraphMutation(ctx, GraphMutation{Change: ReviseGraphRecord{ExpectedRecordID: expectedHead, Patch: map[string]any{"text": r.Text, "summary": r.Summary, "subject": r.Subject, "tags": r.Tags, "confidence": r.Confidence}}}, actor)
}

func filterDurableDenials(s *jsonGraphSnapshot) {
	denied := map[[2]string]bool{}
	for _, m := range s.ScopedDenials {
		denied[[2]string{m.Kind, m.ID}] = true
	}
	forgotten := map[string]bool{}
	for _, id := range s.ForgottenSessions {
		forgotten[id] = true
	}
	for id, r := range s.Records {
		if denied[[2]string{"record", id}] || denied[[2]string{"lineage", r.LineageID}] || (forgotten[r.Source.SessionID] || denied[[2]string{"session", r.Source.SessionID}]) {
			delete(s.Records, id)
		}
	}
	for id, l := range s.Lineages {
		if denied[[2]string{"lineage", id}] && l.RetiredAt == nil {
			delete(s.Lineages, id)
		}
	}
	for id := range s.Links {
		if denied[[2]string{"assertion", id}] {
			delete(s.Links, id)
		}
	}
}

// Incoming object identities never replace existing ones. In particular, on an
// existing lineage an unknown version is not an implicit successor, even if
// the manifest claims it is the head. Drop assertions whose exact supporting
// versions cannot be admitted together.
func durableDelta(current, in *jsonGraphSnapshot, b DurableRootBinding, report *DurableGraphReport) *jsonGraphSnapshot {
	d := in.copy()
	denied := map[[2]string]bool{}
	for _, m := range current.Denials {
		denied[[2]string{m.Kind, m.ID}] = true
	}
	for _, m := range current.ScopedDenials {
		if m.PartitionKey == b.PartitionKey {
			denied[[2]string{m.Kind, m.ID}] = true
		}
	}
	forgotten := map[string]bool{}
	for _, id := range current.ForgottenSessions {
		forgotten[id] = true
	}
	liveSessions := map[string]bool{}
	for _, r := range current.Records {
		if r.PartitionKey == b.PartitionKey {
			liveSessions[r.Source.SessionID] = true
		}
	}
	d.ScopedDenials = slices.DeleteFunc(d.ScopedDenials, func(m scopedGraphDenial) bool {
		key := [2]string{m.Kind, m.ID}
		if m.PartitionKey != b.PartitionKey || denied[key] {
			return true
		}
		var conflict bool
		switch m.Kind {
		case "record":
			conflict = current.Records[m.ID].PartitionKey == b.PartitionKey
		case "lineage":
			l := current.Lineages[m.ID]
			conflict = l.PartitionKey == b.PartitionKey && l.RetiredAt == nil
		case "assertion":
			conflict = current.Links[m.ID].PartitionKey == b.PartitionKey
		case "session":
			conflict = liveSessions[m.ID]
		}
		if conflict {
			report.Rejected++
			return true
		}
		denied[key] = true
		return false
	})
	for id, r := range d.Records {
		old, exists := current.Records[id]
		blocked := forgotten[r.Source.SessionID] || denied[[2]string{"session", r.Source.SessionID}] || denied[[2]string{"record", id}] || denied[[2]string{"lineage", r.LineageID}]
		if blocked || (exists && !sameDurableVersion(old, r)) || (!exists && current.Lineages[r.LineageID].ID != "") {
			report.Conflicts++
			delete(d.Records, id)
		}
	}
	for id, l := range d.Lineages {
		old := current.Lineages[id]
		if (old.ID != "" && (old.PartitionKey != l.PartitionKey || old.HeadRecordID != l.HeadRecordID || !reflect.DeepEqual(old.RetiredAt, l.RetiredAt))) || (denied[[2]string{"lineage", id}] && l.RetiredAt == nil) {
			delete(d.Lineages, id)
		}
	}
	for id := range d.Links {
		if (current.Links[id].LinkID != "" && current.Links[id] != d.Links[id]) || denied[[2]string{"assertion", id}] {
			delete(d.Links, id)
		}
	}
	dropDifferent(d.LinkRevisions, current.LinkRevisions)
	dropDifferent(d.Entities, current.Entities)
	dropDifferent(d.Mentions, current.Mentions)
	dropDifferent(d.Assignments, current.Assignments)
	dropDifferent(d.Decisions, current.Decisions)
	report.Omitted += closeDurableGraph(d, b.PartitionKey)
	// Matching local objects participate in dependency validation, but are
	// not written again. A later explicit ingestion can finish a closure.
	dropKnown(d.Records, current.Records)
	dropKnown(d.Lineages, current.Lineages)
	dropKnown(d.Links, current.Links)
	dropKnown(d.LinkRevisions, current.LinkRevisions)
	dropKnown(d.Entities, current.Entities)
	dropKnown(d.Mentions, current.Mentions)
	dropKnown(d.Assignments, current.Assignments)
	dropKnown(d.Decisions, current.Decisions)
	d.Evidence = slices.DeleteFunc(d.Evidence, func(e jsonGraphEvidence) bool { return slices.Contains(current.Evidence, e) })
	report.Records = len(d.Records)
	return d
}

func sameDurableVersion(a, b MemoryRecord) bool {
	a.Pinned, b.Pinned = false, false
	// The imported record has a local projection path and a non-portable sync
	// guard. Compare the portable representation, not those derived fields.
	ah, ae := durableDigest(a)
	bh, be := durableDigest(b)
	return ae == nil && be == nil && ah == bh
}

func dropDifferent[T any](d, current map[string]T) {
	for id, v := range d {
		if old, ok := current[id]; ok && !reflect.DeepEqual(old, v) {
			delete(d, id)
		}
	}
}

func dropKnown[T any](d, current map[string]T) {
	for id := range d {
		if _, ok := current[id]; ok {
			delete(d, id)
		}
	}
}

func mergeDurableSnapshot(s, d *jsonGraphSnapshot) bool {
	maps.Copy(s.Records, d.Records)
	maps.Copy(s.Lineages, d.Lineages)
	maps.Copy(s.Links, d.Links)
	maps.Copy(s.LinkRevisions, d.LinkRevisions)
	maps.Copy(s.Entities, d.Entities)
	maps.Copy(s.Mentions, d.Mentions)
	maps.Copy(s.Assignments, d.Assignments)
	maps.Copy(s.Decisions, d.Decisions)
	s.Evidence = append(s.Evidence, d.Evidence...)
	s.ScopedDenials = append(s.ScopedDenials, d.ScopedDenials...)
	return len(d.Records)+len(d.Lineages)+len(d.Links)+len(d.LinkRevisions)+len(d.Entities)+len(d.Mentions)+len(d.Assignments)+len(d.Decisions)+len(d.ScopedDenials) > 0
}

func durableDataChanged(a, b *jsonGraphSnapshot) bool {
	return !reflect.DeepEqual(a.Records, b.Records) || !reflect.DeepEqual(a.Lineages, b.Lineages) || !reflect.DeepEqual(a.Links, b.Links) || !reflect.DeepEqual(a.LinkRevisions, b.LinkRevisions) || !reflect.DeepEqual(a.Entities, b.Entities) || !reflect.DeepEqual(a.Mentions, b.Mentions) || !reflect.DeepEqual(a.Assignments, b.Assignments) || !reflect.DeepEqual(a.Decisions, b.Decisions) || !slices.Equal(a.ScopedDenials, b.ScopedDenials) || !slices.Equal(a.Denials, b.Denials) || !slices.Equal(a.ForgottenSessions, b.ForgottenSessions)
}
