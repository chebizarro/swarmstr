package memory

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
)

func (r *syncReplica) canDrain(ctx context.Context, c *MemorySyncCodec, o syncStoredOperation, state string) bool {
	if state != "pending" {
		return false
	}
	if o.Op.Kind == "revoke" || o.tombstone() {
		return true
	}
	if _, ok := r.ops[o.ID]; ok {
		return false
	}
	// At capacity, try on an isolated working copy. A newly staged event
	// cannot replace an existing pending item or consume another slot.
	t := *r
	t.graph = r.graph.copy()
	t.ops = maps.Clone(r.ops)
	t.events = maps.Clone(r.events)
	t.objects = maps.Clone(r.objects)
	t.mentionAliases = maps.Clone(r.mentionAliases)
	t.pending = map[string]map[string]bool{}
	t.pendingOps = map[string][]string{}
	for id, deps := range r.pendingOps {
		for _, dep := range deps {
			t.addPending(id, dep)
		}
	}
	t.ops[o.ID] = o
	t.events[o.Order.ID.Hex()] = SyncStoredEvent{ID: o.Order.ID.Hex()}
	if err := t.run(ctx, c, []string{o.ID}); err != nil {
		return false
	}
	if _, staged := t.pendingOps[o.ID]; staged {
		return false
	}
	for dep, ids := range r.pending {
		for id := range ids {
			if !t.pending[dep][id] {
				return true
			}
		}
	}
	return false
}

func (r *syncReplica) apply(c *MemorySyncCodec, o syncStoredOperation) ([]string, error) {
	bad := func() ([]string, error) { r.finish(o, "invalid", nil); return nil, nil }
	revoked := func() ([]string, error) { r.finish(o, "revoked", nil); return nil, nil }
	if o.tombstone() {
		// A tombstone is a head-order fence, including on a fresh device.
		// It carries no authority to create a local partition or record.
		r.choose(o, "head", o.HeadLineage, false)
		r.refreshHead(o.HeadLineage)
		return nil, nil
	}
	if o.Head != nil && o.HeadLineage == "" {
		if r.load != nil {
			r.load.competitors("head", "")
		}
		for _, p := range r.ops {
			if p.State == "applied" && p.Head != nil && p.HeadLineage == "" {
				if !o.Order.laterThan(p.Order) {
					r.finish(o, "conflict", nil)
					return nil, nil
				}
				r.finish(p, "conflict", nil)
			}
		}
		r.finish(o, "applied", nil)
		return nil, nil
	}
	var binding SyncPartition
	var body syncLogBody
	if o.Head != nil {
		binding = o.Head.Record.Partition
	} else {
		var err error
		body, err = decodeSyncLogBody(o.Op.Kind, o.Op.Body)
		if err != nil {
			return bad()
		}
		if rev, ok := body.(*SyncRevoke); ok {
			r.revoke(o, rev)
			return []string{"op:" + o.ID}, nil
		}
		binding = body.binding()
	}
	if r.revokedOperation(o, body) {
		return revoked()
	}
	part, err := r.bindings.partition(binding)
	if errors.Is(err, ErrUnboundWorkspace) {
		r.finish(o, "pending", []string{"workspace:" + binding.WorkspaceID})
		return nil, nil
	}
	if err != nil {
		return bad()
	}
	missing := map[string]bool{}
	for _, p := range o.Op.Predecessors {
		if r.load != nil {
			r.load.operation(p)
		}
		if v, ok := r.ops[p]; !ok || v.State == "" || v.State == "pending" {
			missing["op:"+p] = true
		}
	}
	if body != nil {
		check := func(kind string, id *string) error {
			if kind == "assignment" && o.Op.Kind == "entity_decision" {
				return nil
			}
			return r.checkDependency(part, kind, *id, missing)
		}
		if err := body.refs(check); err != nil {
			return bad()
		}
		if link, ok := body.(*SyncLink); ok && link.State == LinkActive {
			for _, wire := range []string{link.SourceLineageID, link.TargetLineageID} {
				if l := r.graph.Lineages[r.mapped("lineage", wire)]; l.ID != "" && l.RetiredAt != nil {
					missing[wire] = true
				}
			}
			// Evidence is an exact admitted version, not a claim about
			// today's head. Applying a later pin to historical evidence
			// here would make link history depend on arrival order.
			// Current endpoints are checked above; revokes and local
			// forget still fence the exact evidence in checkDependency.
		}
		if o.Op.Kind == "lineage" {
			if err := check("lineage", &o.Op.ObjectID); err != nil {
				return bad()
			}
		}
	}
	if len(missing) > 0 {
		r.finish(o, "pending", slices.Sorted(maps.Keys(missing)))
		return nil, nil
	}
	when := time.Unix(int64(o.Order.At), 0).UTC()
	if o.Head != nil {
		h := o.Head
		if !r.importRecord(c, o, *h.Record, h.Value, part, true) {
			return bad()
		}
		return []string{h.Record.LineageID, h.Record.VersionID}, nil
	}
	id := r.mapped(o.Op.Kind, o.Op.ObjectID)
	if r.load != nil {
		if err := r.load.prepare(body, id); err != nil {
			return nil, err
		}
	}
	if r.scopedDenied(part, "assertion", id) {
		return revoked()
	}
	wake := []string{o.Op.ObjectID, "op:" + o.ID}
	switch v := body.(type) {
	case *SyncVersion:
		if !r.importRecord(c, o, v.Record, &v.Text, part, false) {
			return bad()
		}
		return wake, nil
	case *SyncLineage:
		l := r.graph.Lineages[id]
		if r.scopedDenied(part, "lineage", id) {
			return revoked()
		}
		if v.RetiredAt != nil {
			l.RetiredAt = v.RetiredAt
			r.graph.Lineages[id] = l
		}
		r.choose(o, "lineage", o.Op.ObjectID, false)
		r.refreshHead(o.Op.ObjectID)
		return wake, nil
	case *SyncEntity:
		if prior := r.graph.Entities[id]; prior.ID != "" && (prior.Kind != v.Kind || prior.PartitionKey != part) {
			return bad()
		}
		var evidence []GraphEvidence
		for _, a := range v.Aliases {
			m := r.graph.Mentions[r.mapped("mention", a.MentionID)]
			if a.Label != m.Label || m.Kind != v.Kind {
				return bad()
			}
			evidence = append(evidence, GraphEvidence{m.RecordID, EvidenceSupport})
		}
		if err := r.mapObject("entity", o.Op.ObjectID, "", ""); err != nil {
			return nil, err
		}
		if r.choose(o, "entity", o.Op.ObjectID, false) {
			p := syncProvenance(evidence)
			r.graph.Entities[id] = MemoryEntity{ID: id, Kind: v.Kind, PartitionKey: part, CreatedAt: when, Provenance: p}
			r.setEvidence("entity", id, p)
		}
	case *SyncMention:
		rec := r.graph.Records[r.mapped("version", v.VersionID)]
		if v.ByteEnd > len(rec.Text) || rec.Text[v.ByteStart:v.ByteEnd] != v.Label || graphNormalizeLabel(v.Label) == "" {
			return bad()
		}

		m := MemoryMention{ID: id, RecordID: rec.ID, Kind: v.Kind, Label: v.Label, NormalizedLabel: graphNormalizeLabel(v.Label), ByteStart: v.ByteStart, ByteEnd: v.ByteEnd, Confidence: v.Confidence, Provenance: syncProvenance(nil)}
		if old, ok := r.graph.Mentions[id]; ok && mentionKey(old) != mentionKey(m) {
			return bad()
		}
		m.ID = syncLocalID(r.space.key(), "mention-span", rec.ID+":"+strconv.Itoa(v.ByteStart)+":"+strconv.Itoa(v.ByteEnd)+":"+string(v.Kind))
		for _, old := range r.graph.Mentions {
			if mentionKey(old) == mentionKey(m) {
				m.ID = old.ID
				m.HeadAssignmentID = old.HeadAssignmentID
				break
			}
		}
		o.MentionID = m.ID
		r.mentionAliases[o.Op.ObjectID] = m.ID
		// Keep one reverse mapping for outgoing use. Other wire UUIDs
		// resolve through the persisted operation's canonical mention ID.
		mapped := false
		if r.load != nil {
			r.load.readObjects(` AND kind='mention' AND local_id=? AND revoked=0`, m.ID)
		}
		for ref, v := range r.objects {
			if ref.Kind == "mention" && !v.Revoked && v.LocalID == m.ID {
				mapped = true
				break
			}
		}
		if !mapped {
			r.objects[SyncRef{"mention", o.Op.ObjectID}] = SyncObject{Space: r.space.key(), Kind: "mention", ObjectID: o.Op.ObjectID, LocalID: m.ID}
		}
		if r.choose(o, "mention", m.ID, false) {
			r.graph.Mentions[m.ID] = m
			r.setEvidence("mention", m.ID, m.Provenance, rec.ID)
		}
	case *SyncAssignment:
		m := r.graph.Mentions[r.mapped("mention", v.MentionID)]
		entity := r.mapped("entity", v.EntityID)
		if entity != "" && r.graph.Entities[entity].Kind != m.Kind {
			return bad()
		}
		if !r.validAssignment(id, m.ID, entity, "") {
			return bad()
		}
		if err := r.mapObject("assignment", o.Op.ObjectID, "", ""); err != nil {
			return nil, err
		}
		r.putAssignment(o, id, m, entity, "", when)
		r.finish(o, "applied", nil)
		r.resolveAssignmentConflicts()
	case *SyncDecision:
		if !r.applyDecision(o, v, id, part, when) {
			return bad()
		}
		r.finish(o, "applied", nil)
		r.resolveAssignmentConflicts()
	case *SyncLink:
		if !r.applyLink(o, v, id, part, when) {
			return bad()
		}
	}
	return wake, nil
}

func (r *syncReplica) checkDependency(part, kind, wire string, missing map[string]bool) error {
	id := r.mapped(kind, wire)
	var bound string
	switch kind {
	case "lineage":
		if r.load != nil {
			r.load.lineage(id)
		}
		l := r.graph.Lineages[id]
		if l.HeadRecordID != "" {
			bound = l.PartitionKey
		}
		if r.scopedDenied(part, "lineage", id) {
			return ErrSyncIneligible
		}
	case "version":
		if r.load != nil {
			r.load.records("id", id)
		}
		rec := r.graph.Records[id]
		bound = rec.PartitionKey
		if rec.DeletedAt != nil || rec.Taint.ExternalTool || rec.Taint.Network || rec.RecalledContent ||
			r.scopedDenied(part, "record", id) || r.scopedDenied(part, "lineage", rec.LineageID) {
			return ErrSyncIneligible
		}
		if bound != "" && !r.eligibleVersion(wire, rec) {
			missing[wire] = true // Await a checked head/version carrying trusted eligibility.
		}
	case "mention":
		if r.load != nil {
			r.load.mention(id)
		}
		m := r.graph.Mentions[id]
		if r.load != nil {
			r.load.records("id", m.RecordID)
		}
		rec := r.graph.Records[m.RecordID]
		if rec.DeletedAt != nil || r.scopedDenied(part, "record", m.RecordID) || r.scopedDenied(part, "lineage", rec.LineageID) {
			return ErrSyncIneligible
		}
		bound = rec.PartitionKey
	case "entity":
		if r.load != nil {
			r.load.entity(id)
		}
		bound = r.graph.Entities[id].PartitionKey
	}
	if bound == "" {
		missing[wire] = true
		return nil
	}
	if bound != part {
		return ErrSyncIneligible
	}
	return nil
}

func syncProvenance(evidence []GraphEvidence) GraphProvenance {
	evidence = slices.Clone(evidence)
	slices.SortFunc(evidence, func(a, b GraphEvidence) int {
		if n := strings.Compare(a.RecordID, b.RecordID); n != 0 {
			return n
		}
		return strings.Compare(string(a.Role), string(b.Role))
	})
	return GraphProvenance{SourceClass: GraphSourceAgent, ActorID: "system:memory-sync", Evidence: slices.Compact(evidence)}
}
func (r *syncReplica) setEvidence(kind, id string, p GraphProvenance, source ...string) {
	if r.load != nil {
		r.load.evidence(kind, id)
	}
	r.graph.Evidence = slices.DeleteFunc(r.graph.Evidence, func(e jsonGraphEvidence) bool { return e.ObjectKind == kind && e.RevisionID == id })
	for _, e := range graphEvidenceEntries(p, source...) {
		r.graph.Evidence = append(r.graph.Evidence, jsonGraphEvidence{kind, id, e})
	}
}

func (r *syncReplica) choose(o syncStoredOperation, kind, id string, terminal bool) bool {
	if r.load != nil {
		r.load.competitors(kind, id)
	}
	for _, prior := range r.ops {
		if prior.ID == o.ID || (prior.State != "applied" && !(kind == "head" && prior.State == "revoked")) {
			continue
		}
		if kind == "head" {
			if prior.HeadLineage != id {
				continue
			}
		} else if kind == "mention" {
			if prior.MentionID != id {
				continue
			}
		} else if prior.Op.Kind != kind || prior.Op.ObjectID != id {
			continue
		}
		priorTerminal := false
		if kind == "link" {
			if p, err := decodeSyncLogBody("link", prior.Op.Body); err == nil {
				priorTerminal = p.(*SyncLink).State == LinkRemoved
			}
		}
		if priorTerminal && !terminal || priorTerminal == terminal && !o.Order.laterThan(prior.Order) {
			r.finish(o, "conflict", nil)
			return false
		}
		if prior.State == "applied" {
			r.finish(prior, "conflict", nil)
		}
	}
	r.finish(o, "applied", nil)
	return true
}

func (r *syncReplica) latestPin(lineage string, head SyncEventOrder) (SyncLineagePin, *time.Time) {
	if r.load != nil {
		r.load.competitors("lineage", lineage)
	}
	best := SyncLineagePin{LineageID: lineage, Order: head}
	var retired *time.Time
	for _, o := range r.ops {
		if o.Op.Kind == "lineage" && o.Op.ObjectID == lineage && o.State == "applied" && o.Order.laterThan(best.Order) {
			if b, err := decodeSyncLogBody("lineage", o.Op.Body); err == nil {
				v := b.(*SyncLineage)
				best.Pinned = v.Pinned
				best.Order = o.Order
				retired = v.RetiredAt
			}
		}
	}
	return best, retired
}

func (r *syncReplica) eligibleVersion(wire string, rec MemoryRecord) bool {
	if r.load != nil {
		r.load.versionHistory(wire)
		r.load.lineage(rec.LineageID)
	}
	for _, o := range r.ops {
		if o.State != "applied" && o.State != "conflict" {
			continue
		}
		if o.Head != nil && o.Head.Record != nil && o.Head.Record.VersionID == wire && o.Head.Value != nil {
			return true
		}
		if o.Op.Kind == "version" && o.Op.ObjectID == wire {
			return true
		}
	}
	l := r.graph.Lineages[rec.LineageID]
	return l.Pinned &&
		(rec.OriginClass == MemoryOriginOwner || rec.OriginClass == MemoryOriginAgent) && rec.SessionKind == MemorySessionInteractive && rec.Type != MemoryRecordTypeEpisode
}

func (r *syncReplica) importRecord(c *MemorySyncCodec, o syncStoredOperation, b SyncRecordBody, value *string, part string, head bool) bool {
	line, ver := r.mapped("lineage", b.LineageID), r.mapped("version", b.VersionID)
	if r.load != nil {
		r.load.lineage(line)
		r.load.records("id", ver)
	}
	l := r.graph.Lineages[line]
	old := r.graph.Records[ver]
	if l.ID != "" && l.PartitionKey != part || old.ID != "" && (old.PartitionKey != part || old.LineageID != line) {
		return false
	}
	if r.scopedDenied(part, "record", ver) || r.scopedDenied(part, "lineage", line) || old.DeletedAt != nil || r.locallyForgottenHead(l) {
		r.finish(o, "revoked", nil)
		return true
	}
	if value != nil && (strings.TrimSpace(*value) == "" || EvaluateSyncEligibility(&b, o.Order, SyncLocalState{}) != nil ||
		old.ID != "" && old.Source.Kind == "memory_sync" && old.Text != *value) {
		return false
	}
	at := time.Unix(int64(o.Order.At), 0).UTC()
	if b.ValidUntil != nil && (b.ValidFrom != nil && b.ValidUntil.Unix() <= b.ValidFrom.Unix()) {
		return false
	}
	address := ""
	if head {
		address = o.Head.Address
	}
	lineRef, verRef := SyncRef{"lineage", b.LineageID}, SyncRef{"version", b.VersionID}
	lineObject, err := (SyncObjectRequest{Space: r.space, Kind: lineRef.Kind, ObjectID: lineRef.ID, Address: address, WorkspaceID: b.Partition.WorkspaceID}).resolve(r.objects[lineRef])
	if err != nil {
		return false
	}
	verObject, err := (SyncObjectRequest{Space: r.space, Kind: verRef.Kind, ObjectID: verRef.ID}).resolve(r.objects[verRef])
	if err != nil {
		return false
	}
	r.objects[lineRef], r.objects[verRef] = lineObject, verObject
	if l.ID == "" {
		l = MemoryLineage{ID: line, PartitionKey: part, CreatedAt: at, RetiredAt: &at}
	}
	if at.Before(l.CreatedAt) {
		l.CreatedAt = at
	}
	r.graph.Lineages[line] = l
	if value != nil {
		if old.ID == "" {
			from := time.Time{}
			if b.ValidFrom != nil {
				from = *b.ValidFrom
			}
			rec := MemoryRecord{ID: ver, LineageID: line, PartitionKey: part, AgentID: c.LocalAgentID, Type: b.Type, Scope: b.Scope, Subject: b.Subject, Text: *value, Summary: b.Summary, Tags: b.Tags, Confidence: b.Confidence, OriginClass: b.Origin, SessionKind: b.Eligibility.SessionKind, Source: MemorySource{Kind: "memory_sync", NostrEventID: o.Order.ID.Hex()}, CreatedAt: at, UpdatedAt: at, ValidFrom: from, ValidUntil: b.ValidUntil}
			r.graph.Records[ver] = rec
		} else if old.Source.Kind == "memory_sync" {
			// The real version operation supplies the history timestamp, if
			// present; never rewrite the text of an existing immutable version.
			if at.Before(old.CreatedAt) || at.Equal(old.CreatedAt) && o.Order.ID.Hex() < old.Source.NostrEventID {
				old.CreatedAt = at
				old.UpdatedAt = at
				old.Source.NostrEventID = o.Order.ID.Hex()
				r.graph.Records[ver] = old
			}
		}
	}
	if head {
		r.choose(o, "head", b.LineageID, false)
	} else {
		r.choose(o, "version", b.VersionID, false)
	}
	r.refreshHead(b.LineageID)
	return true
}

func (r *syncReplica) locallyForgottenHead(l MemoryLineage) bool {
	if r.load != nil {
		r.load.records("id", l.HeadRecordID)
	}
	if l.HeadRecordID == "" || r.graph.Records[l.HeadRecordID].DeletedAt == nil {
		return false
	}
	if r.load != nil {
		r.load.readObjects(` AND kind='version' AND local_id=?`, l.HeadRecordID)
	}
	for ref, object := range r.objects {
		if ref.Kind == "version" && object.LocalID == l.HeadRecordID && r.wireDenied(ref.ID) {
			return false
		}
	}
	return true
}

func (r *syncReplica) refreshHead(wire string) {
	id := r.mapped("lineage", wire)
	if r.load != nil {
		r.load.lineage(id)
		r.load.competitors("head", wire)
	}
	l := r.graph.Lineages[id]
	if l.ID == "" || r.scopedDenied(l.PartitionKey, "lineage", id) || r.wireDenied(wire) || r.locallyForgottenHead(l) {
		return
	}
	var best syncStoredOperation
	for _, o := range r.ops {
		if o.HeadLineage == wire && (o.State == "applied" || o.State == "revoked") && (best.ID == "" || o.Order.laterThan(best.Order)) {
			best = o
		}
	}
	if best.State == "revoked" || best.tombstone() {
		refs := map[GraphWorkRef]bool{{"lineage", l.ID}: true}
		if l.HeadRecordID != "" {
			refs[GraphWorkRef{"record", l.HeadRecordID}] = true
		}
		r.graph.revokeWork(refs)
		at := time.Unix(int64(best.Order.At), 0).UTC()
		l.RetiredAt = &at
		l.HeadRecordID = ""
		r.graph.Lineages[id] = l
		return
	}
	if best.Head != nil {
		o := best
		b := o.Head.Record
		ver := r.mapped("version", b.VersionID)
		if r.load != nil {
			r.load.records("lineage_id", id)
		}
		pin, retired := r.latestPin(wire, o.Order)
		l.Pinned = b.Eligibility.Pinned
		l.PinnedAt, l.PinnedBy = nil, ""
		if pin.Order.laterThan(o.Order) {
			t := time.Unix(int64(pin.Order.At), 0).UTC()
			l.Pinned = pin.Pinned
			l.PinnedAt = &t
			l.PinnedBy = "system:memory-sync"
		}
		l.HeadRecordID = ver
		l.RetiredAt = retired
		if o.Head.Value == nil || r.wireDenied(b.VersionID) || r.scopedDenied(l.PartitionKey, "record", ver) || r.graph.Records[ver].DeletedAt != nil ||
			EvaluateSyncEligibility(b, o.Order, SyncLocalState{}, pin) != nil {
			at := time.Unix(int64(o.Order.At), 0).UTC()
			l.RetiredAt = &at
			if r.graph.Records[ver].ID == "" {
				l.HeadRecordID = ""
			}
		}
		r.graph.Lineages[id] = l
		for rid, rec := range r.graph.Records {
			if rec.LineageID != id {
				continue
			}
			if rid == ver || l.HeadRecordID == "" {
				rec.SupersededBy = ""
			} else {
				rec.SupersededBy = l.HeadRecordID
			}
			r.graph.Records[rid] = rec
		}
		return
	}
}

func (r *syncReplica) validAssignment(id, mention, entity, decision string) bool {
	if r.load != nil {
		r.load.assignment(id)
	}
	a, ok := r.graph.Assignments[id]
	return !ok || a.MentionID == mention && a.EntityID == entity && a.DecisionID == decision
}

func (r *syncReplica) assignmentOrder(id string) (SyncEventOrder, bool) {
	if r.load != nil {
		r.load.assignmentOps(id)
	}
	for _, o := range r.ops {
		if o.State == "pending" || o.State == "revoked" {
			continue
		}
		switch o.Op.Kind {
		case "assignment":
			if r.mapped("assignment", o.Op.ObjectID) == id {
				return o.Order, true
			}
		case "entity_decision":
			b, err := decodeSyncLogBody("entity_decision", o.Op.Body)
			if err != nil {
				continue
			}
			for _, ch := range b.(*SyncDecision).Changes {
				if r.mapped("assignment", ch.AssignmentID) == id {
					return o.Order, true
				}
			}
		}
	}
	return SyncEventOrder{}, false
}

func (r *syncReplica) putAssignment(o syncStoredOperation, id string, m MemoryMention, entity, decision string, when time.Time) MentionAssignment {
	if r.load != nil {
		r.load.mentionAssignments(m.ID)
	}
	a, ok := r.graph.Assignments[id]
	if !ok {
		a = MentionAssignment{RevisionID: id, MentionID: m.ID, EntityID: entity, DecisionID: decision, CreatedAt: when, Provenance: syncProvenance(nil)}
		r.graph.Assignments[id] = a
		r.setEvidence("assignment", id, a.Provenance, m.RecordID)
	}
	prior, ok := r.assignmentOrder(m.HeadAssignmentID)
	if !ok || o.Order.laterThan(prior) {
		m.HeadAssignmentID = id
		r.graph.Mentions[m.ID] = m
	}
	return a
}

func (r *syncReplica) applyDecision(o syncStoredOperation, v *SyncDecision, id, part string, at time.Time) bool {
	if len(v.Changes) > 200 {
		return false
	}
	inverse := ""
	if v.Operation == EntityUndo {
		for _, p := range o.Op.Predecessors {
			if prior := r.ops[p]; prior.Op.Kind == "entity_decision" {
				inverse = r.mapped("entity_decision", prior.Op.ObjectID)
				break
			}
		}
		if inverse == "" || inverse == id {
			return false
		}
	}
	seen := map[string]bool{}
	for _, ch := range v.Changes {
		a, m, e := r.mapped("assignment", ch.AssignmentID), r.mapped("mention", ch.MentionID), r.mapped("entity", ch.EntityID)
		if seen[a] || e != "" && r.graph.Entities[e].Kind != r.graph.Mentions[m].Kind || !r.validAssignment(a, m, e, id) {
			return false
		}
		seen[a] = true
	}
	if r.mapObject("entity_decision", o.Op.ObjectID, "", "") != nil {
		return false
	}
	d := EntityDecision{ID: id, PartitionKey: part, Operation: v.Operation, InverseOf: inverse, CreatedAt: at, Provenance: syncProvenance(nil)}
	var sources []string
	for _, ch := range v.Changes {
		if r.mapObject("assignment", ch.AssignmentID, "", "") != nil {
			return false
		}
		m := r.graph.Mentions[r.mapped("mention", ch.MentionID)]
		a := r.putAssignment(o, r.mapped("assignment", ch.AssignmentID), m, r.mapped("entity", ch.EntityID), id, at)
		d.Changes = append(d.Changes, MentionAssignmentChange{After: a})
		sources = append(sources, m.RecordID)
	}
	if r.load != nil {
		r.load.decision(id)
	}
	if _, ok := r.graph.Decisions[id]; !ok {
		r.graph.Decisions[id] = d
		r.setEvidence("entity_decision", id, d.Provenance, sources...)
	}
	return true
}

func (r *syncReplica) resolveAssignmentConflicts() {
	for _, o := range r.ops {
		if o.State != "applied" && o.State != "conflict" {
			continue
		}
		var ids []string
		switch o.Op.Kind {
		case "assignment":
			ids = []string{r.mapped("assignment", o.Op.ObjectID)}
		case "entity_decision":
			if b, err := decodeSyncLogBody("entity_decision", o.Op.Body); err == nil {
				for _, ch := range b.(*SyncDecision).Changes {
					ids = append(ids, r.mapped("assignment", ch.AssignmentID))
				}
			}
		default:
			continue
		}
		state := "applied"
		for _, id := range ids {
			if r.load != nil {
				r.load.assignment(id)
				r.load.mention(r.graph.Assignments[id].MentionID)
			}
			if a := r.graph.Assignments[id]; r.graph.Mentions[a.MentionID].HeadAssignmentID != id {
				state = "conflict"
				break
			}
		}
		r.finish(o, state, nil)
	}
}

func (r *syncReplica) applyLink(o syncStoredOperation, v *SyncLink, id, part string, at time.Time) bool {
	src, dst := r.mapped("lineage", v.SourceLineageID), r.mapped("lineage", v.TargetLineageID)
	if v.Kind == LinkContradicts && src > dst {
		src, dst = dst, src
	}
	l := MemoryLink{LinkID: id, PartitionKey: part, Kind: v.Kind, SrcLineageID: src, DstLineageID: dst, Producer: "system:memory-sync", AssertionKey: id}
	old := r.graph.Links[id]
	if old.LinkID != "" {
		if old.Kind != l.Kind || old.SrcLineageID != src || old.DstLineageID != dst || old.PartitionKey != part {
			return false
		}
		l = old
	}
	var evidence []GraphEvidence
	for i, wire := range v.Evidence {
		rec := r.graph.Records[r.mapped("version", wire)]
		role := EvidenceSupport
		if src == dst && rec.LineageID == src && i > 0 {
			role = EvidenceTarget
		} else if rec.LineageID == src {
			role = EvidenceSource
		} else if rec.LineageID == dst {
			role = EvidenceTarget
		}
		evidence = append(evidence, GraphEvidence{rec.ID, role})
	}
	p := syncProvenance(evidence)
	if v.Producer != "" {
		p.SourceClass = v.Producer
		p.AssertionKey = v.AssertionKey
	}
	rev := MemoryLinkRevision{RevisionID: syncLocalID(r.space.key(), "link-revision", o.ID), LinkID: id, State: v.State, Confidence: v.Confidence, CreatedAt: at, Provenance: p}
	if validateGraphLinkEvidence(l, rev, func(id string) (graphRecordRef, error) {
		rec := r.graph.Records[id]
		return graphRecordRef{rec.LineageID, rec.Text, taintBits(rec.Taint)}, nil
	}) != nil {
		return false
	}
	if r.mapObject("link", o.Op.ObjectID, "", "") != nil {
		return false
	}
	r.graph.LinkRevisions[rev.RevisionID] = rev
	r.setEvidence("link", rev.RevisionID, p)
	chosen := r.choose(o, "link", o.Op.ObjectID, v.State == LinkRemoved)
	if chosen {
		l.HeadRevisionID = rev.RevisionID
		r.graph.Links[id] = l
	}
	if v.Producer != "" && v.State == LinkRemoved {
		r.markSuppressed(part, v, o.Op.ObjectID, at)
	}
	if v.Producer != "" && (r.linkSuppressed(part, v.Producer, v.AssertionKey) ||
		chosen && v.State != LinkRemoved && r.linkPreviouslySuppressed(l, rev)) {
		r.hideLink(id)
	}
	return true
}
