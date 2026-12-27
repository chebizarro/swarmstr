package memory

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

func graphID(s string) string         { return strings.TrimSpace(s) }
func graphTime(t time.Time) time.Time { return time.UnixMilli(t.UnixMilli()).UTC() }
func graphOptionalTime(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	v := graphTime(*t)
	return &v
}

func invalidGraph(reason string) error { return fmt.Errorf("%w: %s", ErrGraphInvalid, reason) }

func normalizeGraphProvenance(p GraphProvenance) (GraphProvenance, error) {
	p.ActorID = graphID(p.ActorID)
	p.AssertionKey = graphID(p.AssertionKey)
	if !p.SourceClass.Valid() || p.ActorID == "" {
		return p, invalidGraph("provenance")
	}
	p.Evidence = slices.Clone(p.Evidence)
	for i := range p.Evidence {
		e := &p.Evidence[i]
		e.RecordID = graphID(e.RecordID)
		if !e.Role.Valid() || e.RecordID == "" {
			return p, invalidGraph("evidence")
		}
	}
	slices.SortFunc(p.Evidence, func(a, b GraphEvidence) int {
		if c := strings.Compare(a.RecordID, b.RecordID); c != 0 {
			return c
		}
		return strings.Compare(string(a.Role), string(b.Role))
	})
	p.Evidence = slices.Compact(p.Evidence)
	if len(p.Evidence) == 0 {
		p.Evidence = nil
	}
	return p, nil
}

func normalizeGraphEntity(e *MemoryEntity, actor GraphActor) (*MemoryEntity, error) {
	if e == nil {
		return nil, nil
	}
	v := *e
	v.ID = graphID(v.ID)
	v.CreatedAt = graphTime(v.CreatedAt)
	if v.ID == "" || !v.Kind.Valid() || v.PartitionKey != actor.PartitionKey || e.CreatedAt.IsZero() {
		return nil, invalidGraph("entity identity, kind, partition or time")
	}
	var err error
	v.Provenance, err = normalizeGraphProvenance(v.Provenance)
	if err == nil && v.Provenance.ActorID != actor.ID {
		err = ErrGraphForbidden
	}
	return &v, err
}

func normalizeGraphAssignment(a MentionAssignment) (MentionAssignment, error) {
	a.RevisionID = graphID(a.RevisionID)
	a.MentionID = graphID(a.MentionID)
	a.PreviousRevisionID = graphID(a.PreviousRevisionID)
	a.EntityID = graphID(a.EntityID)
	a.DecisionID = graphID(a.DecisionID)
	if a.RevisionID == "" || a.MentionID == "" || a.RevisionID == a.PreviousRevisionID || a.CreatedAt.IsZero() {
		return a, invalidGraph("assignment identity or time")
	}
	a.CreatedAt = graphTime(a.CreatedAt)
	var err error
	a.Provenance, err = normalizeGraphProvenance(a.Provenance)
	return a, err
}

func normalizeGraphChange(c GraphChange, actor GraphActor) (GraphChange, error) {
	switch v := c.(type) {
	case nil:
		return nil, nil
	case CreateGraphRecord:
		r, err := normalizeNewGraphRecord(v.Record, actor)
		return CreateGraphRecord{Record: r}, err
	case ReviseGraphRecord:
		v.ExpectedRecordID = graphID(v.ExpectedRecordID)
		if v.ExpectedRecordID == "" {
			return nil, invalidGraph("expected record ID required")
		}
		return v, nil
	case ForgetGraphRecord:
		v.RecordID = graphID(v.RecordID)
		v.Mode = strings.ToLower(strings.TrimSpace(v.Mode))
		if v.Mode == "" {
			v.Mode = "soft_delete"
		}
		if v.RecordID == "" || (v.Mode != "soft_delete" && v.Mode != "local_only") {
			return nil, invalidGraph("forget record identity or mode")
		}
		return v, nil
	case PutGraphLink:
		l, r := &v.Link, &v.Revision
		l.LinkID = graphID(l.LinkID)
		l.SrcLineageID = graphID(l.SrcLineageID)
		l.DstLineageID = graphID(l.DstLineageID)
		l.Producer = graphID(l.Producer)
		l.AssertionKey = graphID(l.AssertionKey)
		l.HeadRevisionID = graphID(l.HeadRevisionID)
		r.RevisionID = graphID(r.RevisionID)
		r.LinkID = graphID(r.LinkID)
		r.PreviousRevisionID = graphID(r.PreviousRevisionID)
		if l.HeadRevisionID == "" {
			l.HeadRevisionID = r.RevisionID
		}
		if l.Kind == LinkContradicts && l.SrcLineageID > l.DstLineageID {
			l.SrcLineageID, l.DstLineageID = l.DstLineageID, l.SrcLineageID
			// The source/target roles name the corresponding canonical endpoints.
			r.Provenance.Evidence = slices.Clone(r.Provenance.Evidence)
			for i := range r.Provenance.Evidence {
				e := &r.Provenance.Evidence[i]
				switch e.Role {
				case EvidenceSource:
					e.Role = EvidenceTarget
				case EvidenceTarget:
					e.Role = EvidenceSource
				}
			}
		}
		if l.LinkID == "" || r.LinkID != l.LinkID || r.RevisionID == "" || l.HeadRevisionID != r.RevisionID ||
			r.RevisionID == r.PreviousRevisionID || l.PartitionKey != actor.PartitionKey ||
			l.SrcLineageID == "" || l.DstLineageID == "" || l.Producer == "" || l.AssertionKey == "" ||
			!l.Kind.Valid() || l.Kind == LinkMentions || (l.Kind != LinkSupersedes && l.SrcLineageID == l.DstLineageID) ||
			!r.State.Valid() || !(r.Confidence >= 0 && r.Confidence <= 1) || r.CreatedAt.IsZero() {
			return nil, invalidGraph("link or revision")
		}
		r.CreatedAt = graphTime(r.CreatedAt)
		r.ValidFrom, r.ValidUntil = graphOptionalTime(r.ValidFrom), graphOptionalTime(r.ValidUntil)
		if r.ValidFrom != nil && r.ValidUntil != nil && !r.ValidFrom.Before(*r.ValidUntil) {
			return nil, invalidGraph("link validity interval")
		}
		var err error
		r.Provenance, err = normalizeGraphProvenance(r.Provenance)
		return v, err
	case RemoveGraphLink:
		v.LinkID = graphID(v.LinkID)
		v.ExpectedRevisionID = graphID(v.ExpectedRevisionID)
		v.RevisionID = graphID(v.RevisionID)
		if v.LinkID == "" || v.ExpectedRevisionID == "" || (v.RevisionID == "") != v.CreatedAt.IsZero() {
			return nil, invalidGraph("remove link identity or time")
		}
		if !v.CreatedAt.IsZero() {
			v.CreatedAt = graphTime(v.CreatedAt)
		}
		return v, nil
	case PutGraphMentions:
		var err error
		v.Entity, err = normalizeGraphEntity(v.Entity, actor)
		if err != nil {
			return nil, err
		}
		if len(v.Mentions) == 0 && len(v.Assignments) == 0 && v.Entity == nil {
			return nil, invalidGraph("empty mention mutation")
		}
		v.Mentions = slices.Clone(v.Mentions)
		for i := range v.Mentions {
			m := &v.Mentions[i]
			m.ID, m.RecordID = graphID(m.ID), graphID(m.RecordID)
			if m.ID == "" || m.RecordID == "" || !m.Kind.Valid() || !utf8.ValidString(m.Label) ||
				m.ByteStart < 0 || m.ByteEnd <= m.ByteStart || !(m.Confidence >= 0 && m.Confidence <= 1) || m.HeadAssignmentID != "" {
				return nil, invalidGraph("mention identity, span, confidence or head")
			}
			m.NormalizedLabel = graphNormalizeLabel(m.Label)
			if m.NormalizedLabel == "" {
				return nil, invalidGraph("empty normalized mention label")
			}
			m.Provenance, err = normalizeGraphProvenance(m.Provenance)
			if err != nil {
				return nil, err
			}
			if m.Provenance.ActorID != actor.ID {
				return nil, ErrGraphForbidden
			}
		}
		v.Assignments = slices.Clone(v.Assignments)
		for i, a := range v.Assignments {
			a, err = normalizeGraphAssignment(a)
			if err != nil {
				return nil, err
			}
			if a.DecisionID != "" {
				return nil, invalidGraph("assignment decision outside decision batch")
			}
			if a.Provenance.ActorID != actor.ID {
				return nil, ErrGraphForbidden
			}
			v.Assignments[i] = a
		}
		return v, nil
	case ResolveGraphAssignments:
		if !actor.Admin {
			return nil, ErrGraphForbidden
		}
		d := &v.Decision
		d.ID, d.InverseOf = graphID(d.ID), graphID(d.InverseOf)
		if d.ID == "" || !d.Operation.Valid() || d.PartitionKey != actor.PartitionKey || d.CreatedAt.IsZero() ||
			len(d.Changes) == 0 || len(d.Changes) > 200 || (d.Operation == EntityUndo) != (d.InverseOf != "") ||
			(d.Operation == EntitySplit) != (v.NewEntity != nil) || d.ID == d.InverseOf {
			return nil, invalidGraph("decision identity, operation or batch")
		}
		var err error
		v.NewEntity, err = normalizeGraphEntity(v.NewEntity, actor)
		if err != nil {
			return nil, err
		}
		d.CreatedAt = graphTime(d.CreatedAt)
		d.Provenance, err = normalizeGraphProvenance(d.Provenance)
		if err != nil {
			return nil, err
		}
		if d.Provenance.ActorID != actor.ID {
			return nil, ErrGraphForbidden
		}
		d.Changes = slices.Clone(d.Changes)
		seen := make(map[string]bool, len(d.Changes))
		for i := range d.Changes {
			c := &d.Changes[i]
			if c.Before.RevisionID == "" {
				if !reflect.DeepEqual(c.Before, MentionAssignment{}) {
					return nil, invalidGraph("missing before revision must be empty")
				}
			} else {
				c.Before, err = normalizeGraphAssignment(c.Before)
				if err != nil {
					return nil, err
				}
			}
			c.After, err = normalizeGraphAssignment(c.After)
			if err != nil {
				return nil, err
			}
			if seen[c.After.MentionID] || c.After.DecisionID != d.ID ||
				c.After.PreviousRevisionID != c.Before.RevisionID ||
				(c.Before.RevisionID != "" && c.After.MentionID != c.Before.MentionID) {
				return nil, invalidGraph("decision assignment identity")
			}
			if c.After.Provenance.ActorID != actor.ID {
				return nil, ErrGraphForbidden
			}
			seen[c.After.MentionID] = true
		}
		slices.SortFunc(d.Changes, func(a, b MentionAssignmentChange) int { return strings.Compare(a.After.MentionID, b.After.MentionID) })
		return v, nil
	default:
		return nil, invalidGraph("unknown change")
	}
}

func normalizeGraphWork(w GraphWork) (GraphWork, error) {
	switch w.Kind {
	case GraphWorkProjection, GraphWorkMarkdown, GraphWorkEnrichment, GraphWorkCuration, GraphWorkSigner:
	default:
		return w, invalidGraph("work kind")
	}
	w.Key = graphID(w.Key)
	if w.Key == "" || w.DueAt.IsZero() || w.Attempts != 0 || w.LastError != "" || !json.Valid(w.Payload) {
		return w, invalidGraph("work identity, due time or payload")
	}
	w.Refs = sortWorkRefs(slices.Clone(w.Refs))
	for _, ref := range w.Refs {
		if !ref.valid() {
			return w, invalidGraph("work reference")
		}
	}
	w.DueAt = graphTime(w.DueAt)
	d := json.NewDecoder(bytes.NewReader(w.Payload))
	d.UseNumber()
	var payload any
	if err := d.Decode(&payload); err != nil {
		return w, err
	}
	var err error
	w.Payload, err = json.Marshal(payload)
	return w, err
}

func prepareGraphMutation(ctx context.Context, m GraphMutation, actor *GraphActor) (GraphChange, []GraphWork, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	switch m.Change.(type) {
	case ApplyGraphImport:
		return nil, nil, &GraphUnavailableError{"import mutation"}
	}
	actor.ID = graphID(actor.ID)
	if actor.ID == "" || actor.PartitionKey == "" || actor.PartitionKey == QuarantinePartitionKey {
		return nil, nil, ErrGraphForbidden
	}
	if actor.Now.IsZero() {
		actor.Now = time.Now()
	}
	change, err := normalizeGraphChange(m.Change, *actor)
	if err != nil {
		return nil, nil, err
	}
	queue := make([]GraphWork, len(m.Work))
	for i, w := range m.Work {
		if strings.HasPrefix(graphID(w.Key), recordForgetPrefix) {
			return nil, nil, invalidGraph("reserved lifecycle work key")
		}
		queue[i], err = normalizeGraphWork(w)
		if err != nil {
			return nil, nil, err
		}
	}
	if change == nil && len(queue) == 0 {
		return nil, nil, invalidGraph("empty operation")
	}
	return change, queue, nil
}

func isAgentLinkActor(actor GraphActor) bool {
	return actor.AgentID != "" && actor.ID == "agent:"+actor.AgentID
}

func canWriteGraphLink(actor GraphActor, link MemoryLink, rev MemoryLinkRevision) bool {
	if actor.Admin {
		return true
	}
	if link.Producer == string(GraphSourceAgent) {
		return isAgentLinkActor(actor) && link.Kind.Editable() && rev.Provenance.SourceClass == GraphSourceAgent &&
			rev.Provenance.ActorID == actor.ID && (rev.State == LinkActive || rev.State == LinkRemoved)
	}
	return link.Producer == actor.ID
}

func validateGraphLinkAdvance(l MemoryLink, r, previous MemoryLinkRevision, actor GraphActor) error {
	if previous.RevisionID != r.PreviousRevisionID {
		return ErrGraphConflict
	}
	if previous.State == LinkRemoved || l.Kind == LinkSupersedes || l.Kind == LinkDerivedFrom ||
		!reflect.DeepEqual(previous.Provenance, r.Provenance) || taintBits(previous.Taint)&^taintBits(r.Taint) != 0 {
		return ErrGraphConflict
	}
	if previous.State != r.State && r.State != LinkRemoved {
		if previous.State != LinkProposed || (r.State != LinkActive && r.State != LinkRejected) {
			return ErrGraphConflict
		}
		if !actor.Admin {
			return ErrGraphForbidden
		}
	}
	return nil
}
func validateGraphLinkEvidence(l MemoryLink, r MemoryLinkRevision, lookup func(string) (graphRecordRef, error)) error {
	var sourceID, targetID string
	var distinctVersions bool
	for _, ev := range r.Provenance.Evidence {
		ref, err := lookup(ev.RecordID)
		if err != nil {
			return err
		}
		if ref.taint&^taintBits(r.Taint) != 0 {
			return invalidGraph("link taint omits evidence taint")
		}
		if ev.Role == EvidenceSource && ref.lineage == l.SrcLineageID {
			sourceID = ev.RecordID
			distinctVersions = distinctVersions || (targetID != "" && targetID != sourceID)
		}
		if ev.Role == EvidenceTarget && ref.lineage == l.DstLineageID {
			targetID = ev.RecordID
			distinctVersions = distinctVersions || (sourceID != "" && sourceID != targetID)
		}
	}
	if (l.Kind == LinkDerivedFrom && targetID == "") || (l.Kind == LinkSupersedes && !distinctVersions) {
		return invalidGraph("structural link requires exact endpoint evidence")
	}
	return nil
}

func validateGraphDecision(v ResolveGraphAssignments, lookup func(string) (EntityDecision, error)) error {
	d := v.Decision
	target := d.Changes[0].After.EntityID
	if d.Operation != EntityUndo {
		if target == "" || (v.NewEntity != nil && target != v.NewEntity.ID) {
			return invalidGraph("decision target")
		}
		for _, change := range d.Changes {
			if change.After.EntityID != target {
				return invalidGraph("mixed decision targets")
			}
		}
	} else {
		old, err := lookup(d.InverseOf)
		if err != nil {
			return err
		}
		if old.PartitionKey != d.PartitionKey {
			return ErrGraphNotFound
		}
		if len(old.Changes) != len(d.Changes) {
			return invalidGraph("undo must cover the decision batch")
		}
		for i, c := range d.Changes {
			if !reflect.DeepEqual(c.Before, old.Changes[i].After) || c.After.EntityID != old.Changes[i].Before.EntityID {
				return ErrGraphConflict
			}
		}
	}
	return nil
}

func graphNormalizeLabel(s string) string {
	return strings.Join(strings.Fields(cases.Fold().String(norm.NFKC.String(s))), " ")
}
