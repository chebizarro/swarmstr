package memory

import (
	"bytes"
	"context"
	"reflect"
	"slices"
	"time"
	"unicode/utf8"
)

type jsonLinkKey struct {
	partition                     string
	kind                          LinkKind
	src, dst, producer, assertion string
}

func linkKey(l MemoryLink) jsonLinkKey {
	return jsonLinkKey{l.PartitionKey, l.Kind, l.SrcLineageID, l.DstLineageID, l.Producer, l.AssertionKey}
}

type jsonMentionKey struct {
	record     string
	start, end int
	kind       EntityKind
}

func mentionKey(m MemoryMention) jsonMentionKey {
	return jsonMentionKey{m.RecordID, m.ByteStart, m.ByteEnd, m.Kind}
}

type jsonGraphExecutor struct {
	syncForget syncForget
	ctx        context.Context
	path       string
	s          *jsonGraphSnapshot
	actor      GraphActor
	receipt    GraphReceipt
}

func (e *jsonGraphExecutor) apply(change GraphChange, queue []GraphWork) error {
	var err error
	switch v := change.(type) {
	case nil:
	case CreateGraphRecord:
		err = e.createRecord(v.Record)
	case ReviseGraphRecord:
		err = e.reviseRecord(v.ExpectedRecordID, v.Patch)
	case ForgetGraphRecord:
		err = e.forgetRecord(v.RecordID, v.Mode)
	case PutGraphLink:
		err = e.putLink(v)
	case RemoveGraphLink:
		err = e.removeLink(v)
	case PutGraphMentions:
		if v.Entity != nil {
			_, err = e.putEntity(*v.Entity)
		}
		for _, m := range v.Mentions {
			if err == nil {
				err = e.putMention(m)
			}
		}
		for _, a := range v.Assignments {
			if err == nil {
				err = e.putAssignment(a, false)
			}
		}
	case ResolveGraphAssignments:
		err = e.resolve(v)
	default:
		return invalidGraph("unknown operation")
	}
	if err != nil {
		return err
	}
	if change == nil || len(e.receipt.Changed) > 0 {
		for _, c := range e.receipt.Changed {
			if c.Kind == "record" {
				e.s.enqueueProjection(projectionRecordKey(c.ID, c.After == nil), e.actor.Now)
			}
		}
		for _, w := range queue {
			if workReferences(w, func(id string) bool {
				return e.s.erasedWork[id] || e.s.forgotten[id] || e.s.denials[[2]string{"record", id}] || e.s.denials[[2]string{"lineage", id}] || e.s.denials[[2]string{"assertion", id}] || e.s.Records[id].DeletedAt != nil
			}) {
				return ErrGraphNotFound
			}
			key := [2]string{string(w.Kind), w.Key}
			if n, ok := e.s.workKeys[key]; ok {
				if !bytes.Equal(e.s.Work[n].Payload, w.Payload) {
					return ErrGraphConflict
				}
				continue
			}
			e.s.workKeys[key] = len(e.s.Work)
			e.s.Work = append(e.s.Work, w)
			e.changed("work", w.Key, nil, nil)
		}
	}
	return nil
}

func (e *jsonGraphExecutor) changed(kind, id string, before, after *GraphVisibility) {
	e.receipt.Changed = append(e.receipt.Changed, GraphObjectChange{kind, id, before, after})
}
func (e *jsonGraphExecutor) visibility(ids ...string) *GraphVisibility {
	return &GraphVisibility{PartitionKey: e.actor.PartitionKey, RecordIDs: ids}
}
func recordGraphVisibility(r MemoryRecord) *GraphVisibility {
	return &GraphVisibility{record: admissionFacts(r), PartitionKey: r.PartitionKey, LineageIDs: []string{r.LineageID}, RecordIDs: []string{r.ID}}
}
func (e *jsonGraphExecutor) record(id string, current bool) (MemoryRecord, error) {
	r, ok := e.s.readRecord(id)
	l, linked := e.s.Lineages[r.LineageID]
	now := e.actor.Now.Unix()
	if !ok || !linked || r.PartitionKey != e.actor.PartitionKey || l.PartitionKey != r.PartitionKey ||
		r.DeletedAt != nil || l.RetiredAt != nil || (current && l.HeadRecordID != id) ||
		(!r.ValidFrom.IsZero() && r.ValidFrom.Unix() != 0 && r.ValidFrom.Unix() > now) ||
		(r.ValidUntil != nil && r.ValidUntil.Unix() != 0 && r.ValidUntil.Unix() <= now) ||
		e.s.denials[[2]string{"record", id}] || e.s.denials[[2]string{"lineage", l.ID}] {
		return MemoryRecord{}, ErrGraphNotFound
	}
	return r, nil
}

func (e *jsonGraphExecutor) evidence(p GraphProvenance, kind, id string, sourceIDs ...string) error {
	for _, v := range graphEvidenceEntries(p, sourceIDs...) {
		if _, err := e.record(v.RecordID, false); err != nil {
			return err
		}
		e.s.Evidence = append(e.s.Evidence, jsonGraphEvidence{kind, id, v})
	}
	return nil
}

func (e *jsonGraphExecutor) linkVisibility(l MemoryLink, r MemoryLinkRevision) *GraphVisibility {
	v := e.visibility()
	v.State = r.State
	v.PartitionKey = l.PartitionKey
	v.validFrom, v.validUntil = r.ValidFrom, r.ValidUntil
	v.LineageIDs = []string{l.SrcLineageID, l.DstLineageID}
	for _, ev := range r.Provenance.Evidence {
		v.RecordIDs = append(v.RecordIDs, ev.RecordID)
	}
	return v
}

func (e *jsonGraphExecutor) putLink(v PutGraphLink) error {
	l, r := v.Link, v.Revision
	old, exists := e.s.Links[l.LinkID]
	if exists {
		if old.PartitionKey != e.actor.PartitionKey {
			return ErrGraphNotFound
		}
		immutable := old
		immutable.HeadRevisionID = l.HeadRevisionID
		if immutable != l {
			return ErrGraphConflict
		}
	}
	if !e.actor.Admin && l.Producer != e.actor.ID {
		return ErrGraphForbidden
	}
	if replay, ok := e.s.LinkRevisions[r.RevisionID]; ok {
		if !exists || !reflect.DeepEqual(replay, r) {
			return ErrGraphConflict
		}
		return nil
	}
	if e.s.denials[[2]string{"assertion", l.LinkID}] || e.s.scopedDenied[[3]string{l.PartitionKey, "assertion", l.LinkID}] {
		return ErrGraphNotFound
	}
	var before *GraphVisibility
	if exists {
		prior := e.s.LinkRevisions[old.HeadRevisionID]
		if err := validateGraphLinkAdvance(l, r, prior, e.actor); err != nil {
			return err
		}
		before = e.linkVisibility(old, prior)
	} else {
		if r.PreviousRevisionID != "" || r.State == LinkRemoved || r.State == LinkRejected {
			return ErrGraphConflict
		}
		if r.Provenance.ActorID != e.actor.ID {
			return ErrGraphForbidden
		}
	}
	for _, id := range []string{l.SrcLineageID, l.DstLineageID} {
		lineage := e.s.Lineages[id]
		if _, err := e.record(lineage.HeadRecordID, true); err != nil {
			return err
		}
	}
	if err := validateGraphLinkEvidence(l, r, func(id string) (graphRecordRef, error) {
		rec, err := e.record(id, false)
		return graphRecordRef{rec.LineageID, rec.Text, taintBits(rec.Taint)}, err
	}); err != nil {
		return err
	}
	if !exists && e.s.syncSuppressesLocalLink(l, r) {
		return nil
	}
	key := linkKey(l)
	if other, ok := e.s.linkKeys[key]; ok && other != l.LinkID {
		return ErrGraphConflict
	}
	if err := e.evidence(r.Provenance, "link", r.RevisionID); err != nil {
		return err
	}
	e.s.linkKeys[key] = l.LinkID
	e.s.Links[l.LinkID] = l
	e.s.LinkRevisions[r.RevisionID] = r
	e.changed("link", l.LinkID, before, e.linkVisibility(l, r))
	return nil
}

func (e *jsonGraphExecutor) removeLink(v RemoveGraphLink) error {
	l, ok := e.s.Links[v.LinkID]
	if !ok || l.PartitionKey != e.actor.PartitionKey {
		return ErrGraphNotFound
	}
	if !e.actor.Admin && l.Producer != e.actor.ID {
		return ErrGraphForbidden
	}
	head := e.s.LinkRevisions[l.HeadRevisionID]
	if head.State == LinkRemoved && v.ExpectedRevisionID == head.RevisionID && v.RevisionID == "" {
		return nil
	}
	if v.RevisionID == "" {
		return ErrGraphConflict
	}
	if v.RevisionID == v.ExpectedRevisionID {
		return invalidGraph("removal revision must differ from its predecessor")
	}
	head.PreviousRevisionID, head.RevisionID, head.CreatedAt, head.State = v.ExpectedRevisionID, v.RevisionID, v.CreatedAt, LinkRemoved
	l.HeadRevisionID = v.RevisionID
	return e.putLink(PutGraphLink{Link: l, Revision: head})
}

func (e *jsonGraphExecutor) putEntity(v MemoryEntity) (bool, error) {
	if old, ok := e.s.Entities[v.ID]; ok {
		if old.PartitionKey != e.actor.PartitionKey {
			return false, ErrGraphNotFound
		}
		if !reflect.DeepEqual(old, v) {
			return false, ErrGraphConflict
		}
		return false, nil
	}
	if err := e.evidence(v.Provenance, "entity", v.ID); err != nil {
		return false, err
	}
	e.s.Entities[v.ID] = v
	e.changed("entity", v.ID, nil, nil)
	return true, nil
}

func (e *jsonGraphExecutor) putMention(v MemoryMention) error {
	if old, ok := e.s.Mentions[v.ID]; ok {
		if e.s.Records[old.RecordID].PartitionKey != e.actor.PartitionKey {
			return ErrGraphNotFound
		}
		old.HeadAssignmentID = ""
		if !reflect.DeepEqual(old, v) {
			return ErrGraphConflict
		}
		return nil
	}
	r, err := e.record(v.RecordID, false)
	if err != nil {
		return err
	}
	if v.ByteEnd > len(r.Text) || !utf8.ValidString(r.Text[v.ByteStart:v.ByteEnd]) || r.Text[v.ByteStart:v.ByteEnd] != v.Label {
		return invalidGraph("span does not match record")
	}
	key := mentionKey(v)
	if _, ok := e.s.mentionKeys[key]; ok {
		return ErrGraphConflict
	}
	if err := e.evidence(v.Provenance, "mention", v.ID, v.RecordID); err != nil {
		return err
	}
	e.s.Mentions[v.ID] = v
	e.s.mentionKeys[key] = v.ID
	e.changed("mention", v.ID, nil, e.visibility(v.RecordID))
	return nil
}

func (e *jsonGraphExecutor) putAssignment(v MentionAssignment, inDecision bool) error {
	m, ok := e.s.Mentions[v.MentionID]
	if !ok || e.s.Records[m.RecordID].PartitionKey != e.actor.PartitionKey {
		return ErrGraphNotFound
	}
	if old, ok := e.s.Assignments[v.RevisionID]; ok {
		if inDecision || !reflect.DeepEqual(old, v) {
			return ErrGraphConflict
		}
		return nil
	}
	if _, err := e.record(m.RecordID, true); err != nil {
		return err
	}
	if m.HeadAssignmentID != v.PreviousRevisionID {
		return ErrGraphConflict
	}
	prior := e.s.Assignments[m.HeadAssignmentID]
	if !inDecision && prior.EntityID != "" && prior.EntityID != v.EntityID {
		return invalidGraph("changing an assigned entity requires a decision")
	}
	if v.EntityID != "" {
		entity := e.s.Entities[v.EntityID]
		if entity.PartitionKey != e.actor.PartitionKey {
			return ErrGraphNotFound
		}
		if entity.Kind != m.Kind {
			return invalidGraph("assignment entity kind does not match mention")
		}
	}
	if err := e.evidence(v.Provenance, "assignment", v.RevisionID, m.RecordID); err != nil {
		return err
	}
	e.s.Assignments[v.RevisionID] = v
	m.HeadAssignmentID = v.RevisionID
	e.s.Mentions[m.ID] = m
	var before *GraphVisibility
	if prior.RevisionID != "" {
		before = e.visibility(m.RecordID)
	}
	e.changed("assignment", m.ID, before, e.visibility(m.RecordID))
	if prior.EntityID != "" {
		entity := e.s.Entities[prior.EntityID]
		e.changed("entity", prior.EntityID, entityAdmissionVisibility(entity.PartitionKey, m, prior, entity.Provenance), nil)
	}
	if v.EntityID != "" {
		entity := e.s.Entities[v.EntityID]
		e.changed("entity", v.EntityID, nil, entityAdmissionVisibility(entity.PartitionKey, m, v, entity.Provenance))
	}
	return nil
}

func (e *jsonGraphExecutor) resolve(v ResolveGraphAssignments) error {
	d := v.Decision
	if old, ok := e.s.Decisions[d.ID]; ok {
		if old.PartitionKey != d.PartitionKey {
			return ErrGraphNotFound
		}
		if !reflect.DeepEqual(old, d) || (v.NewEntity != nil && !reflect.DeepEqual(e.s.Entities[v.NewEntity.ID], *v.NewEntity)) {
			return ErrGraphConflict
		}
		return nil
	}
	if err := validateGraphDecision(v, func(id string) (EntityDecision, error) {
		old, ok := e.s.Decisions[id]
		if !ok {
			return EntityDecision{}, ErrGraphNotFound
		}
		return old, nil
	}); err != nil {
		return err
	}
	if v.NewEntity != nil {
		inserted, err := e.putEntity(*v.NewEntity)
		if err != nil {
			return err
		}
		if !inserted {
			return ErrGraphConflict
		}
	}
	var records []string
	for _, c := range d.Changes {
		if c.Before.RevisionID != "" && !reflect.DeepEqual(e.s.Assignments[c.Before.RevisionID], c.Before) {
			return ErrGraphConflict
		}
		if err := e.putAssignment(c.After, true); err != nil {
			return err
		}
		records = append(records, e.s.Mentions[c.After.MentionID].RecordID)
	}
	if err := e.evidence(d.Provenance, "entity_decision", d.ID, records...); err != nil {
		return err
	}
	e.s.Decisions[d.ID] = d
	e.changed("entity_decision", d.ID, nil, e.visibility(records...))
	return nil
}

func recordSecond(t time.Time) time.Time { return t.UTC().Truncate(time.Second) }

func (e *jsonGraphExecutor) insertRecord(r MemoryRecord) error {
	if e.s.forgotten[r.Source.SessionID] || e.s.denials[[2]string{"record", r.ID}] || e.s.scopedDenied[[3]string{r.PartitionKey, "session", r.Source.SessionID}] || e.s.scopedDenied[[3]string{r.PartitionKey, "record", r.ID}] {
		return ErrSessionForgotten
	}
	if e.s.denials[[2]string{"lineage", r.LineageID}] || e.s.scopedDenied[[3]string{r.PartitionKey, "lineage", r.LineageID}] {
		return ErrGraphNotFound
	}
	if _, ok := e.s.Records[r.ID]; ok {
		return ErrGraphConflict
	}
	e.s.Records[r.ID] = r
	e.changed("record", r.ID, nil, recordGraphVisibility(r))
	return nil
}

func (e *jsonGraphExecutor) createRecord(r MemoryRecord) error {
	old, exists := e.s.readRecord(r.ID)
	if exists && old.PartitionKey != r.PartitionKey {
		return ErrGraphNotFound
	}
	if e.s.forgotten[r.Source.SessionID] || e.s.denials[[2]string{"record", r.ID}] || e.s.scopedDenied[[3]string{r.PartitionKey, "session", r.Source.SessionID}] || e.s.scopedDenied[[3]string{r.PartitionKey, "record", r.ID}] {
		return ErrSessionForgotten
	}
	r, err := graphRecordCreateTimes(r, old, exists, e.actor.Now)
	if err != nil {
		return err
	}
	if exists {
		return checkGraphRecordReplay(r, old)
	}
	var targets, current []MemoryRecord
	for _, id := range r.Supersedes {
		if r.ID == id {
			return invalidGraph("record cannot supersede itself")
		}
		target, err := e.record(id, false)
		if err != nil {
			return err
		}
		targets = append(targets, target)
		if e.s.Lineages[target.LineageID].HeadRecordID == target.ID && target.SupersededBy == "" {
			current = append(current, target)
		}
	}
	if len(current) == 1 {
		p := current[0]
		r.LineageID, r.Pinned = p.LineageID, r.Pinned || p.Pinned
		if err := e.advanceRecord(p, r); err != nil {
			return err
		}
		targets = slices.DeleteFunc(targets, func(t MemoryRecord) bool { return t.ID == p.ID })
	} else {
		r.LineageID = NewMemoryRecordID()
		l := MemoryLineage{ID: r.LineageID, PartitionKey: r.PartitionKey, HeadRecordID: r.ID, Pinned: r.Pinned, CreatedAt: graphTime(e.actor.Now)}
		if l.Pinned {
			l.PinnedAt, l.PinnedBy = graphOptionalTime(&e.actor.Now), e.actor.ID
		}
		e.s.Lineages[l.ID] = l
		if err := e.insertRecord(r); err != nil {
			return err
		}
		e.changed("lineage", l.ID, nil, recordGraphVisibility(r))
	}
	for _, p := range targets {
		if err := e.putLink(graphSupersession(r, p, e.actor)); err != nil {
			return err
		}
	}
	return nil
}

func (e *jsonGraphExecutor) reviseRecord(id string, patch map[string]any) error {
	old, err := e.record(id, false)
	if err != nil {
		return err
	}
	if e.s.forgotten[old.Source.SessionID] {
		return ErrSessionForgotten
	}
	if e.s.Lineages[old.LineageID].HeadRecordID != id || old.SupersededBy != "" {
		return ErrGraphConflict
	}
	next, versioned, pinned, err := prepareGraphRecordRevision(old, patch, e.actor)
	if err != nil {
		return err
	}
	if versioned {
		return e.advanceRecord(old, next)
	}
	if pinned != old.Pinned {
		e.pinRecord(old.LineageID, pinned)
		e.changed("lineage", old.LineageID, recordGraphVisibility(old), recordGraphVisibility(old))
	}
	return nil
}

func (e *jsonGraphExecutor) pinRecord(id string, pinned bool) {
	l := e.s.Lineages[id]
	l.Pinned, l.PinnedAt, l.PinnedBy = pinned, graphOptionalTime(&e.actor.Now), e.actor.ID
	e.s.Lineages[id] = l
}

func (e *jsonGraphExecutor) advanceRecord(old, next MemoryRecord) error {
	if err := e.insertRecord(next); err != nil {
		return err
	}
	l := e.s.Lineages[old.LineageID]
	if l.HeadRecordID != old.ID || l.RetiredAt != nil || old.SupersededBy != "" {
		return ErrGraphConflict
	}
	l.HeadRecordID = next.ID
	e.s.Lineages[l.ID] = l
	if old.Pinned != next.Pinned {
		e.pinRecord(l.ID, next.Pinned)
	}
	previous := e.s.Records[old.ID]
	previous.SupersededBy = next.ID
	e.s.Records[old.ID] = previous
	e.changed("record", old.ID, recordGraphVisibility(old), nil)
	e.changed("lineage", l.ID, recordGraphVisibility(old), recordGraphVisibility(next))
	return e.putLink(graphSupersession(next, old, e.actor))
}

func (e *jsonGraphExecutor) forgetRecord(id, mode string) error {
	r, ok := e.s.readRecord(id)
	if !ok || r.PartitionKey != e.actor.PartitionKey || r.LineageID == "" {
		return ErrGraphNotFound
	}
	if r.DeletedAt != nil && mode != "local_only" {
		return nil
	}
	l := e.s.Lineages[r.LineageID]
	if l.HeadRecordID == id && l.RetiredAt == nil {
		l.RetiredAt = graphOptionalTime(&e.actor.Now)
		e.s.Lineages[l.ID] = l
	}
	e.syncForget = syncForget{records: map[string]bool{id: true}, localOnly: mode == "local_only"}
	if mode == "local_only" {
		e.purgeRecords(map[string]bool{id: true}, nil)
	} else {
		t := recordSecond(e.actor.Now)
		stored := e.s.Records[id]
		stored.DeletedAt = &t
		e.s.Records[id] = stored
		e.s.dropErasedWork(map[string]bool{id: true})
	}
	w := recordForgetWork(e.ctx, e.path, r, mode, e.actor.Now)
	key := [2]string{string(w.Kind), w.Key}
	if n, ok := e.s.workKeys[key]; ok {
		e.s.Work[n] = w
	} else {
		e.s.workKeys[key] = len(e.s.Work)
		e.s.Work = append(e.s.Work, w)
	}
	e.changed("record", id, recordGraphVisibility(r), nil)
	return nil
}

// WriteMemoryRecord is the trusted-context entry point for typed producers.
func (g *JSONGraph) WriteMemoryRecord(ctx context.Context, r MemoryRecord) error {
	actor, ok := memoryWriteActor(ctx)
	if !ok {
		return ErrGraphForbidden
	}
	_, err := g.ApplyGraphMutation(ctx, GraphMutation{Change: CreateGraphRecord{Record: r}}, actor)
	return err
}
