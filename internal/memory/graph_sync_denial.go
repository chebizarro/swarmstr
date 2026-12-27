package memory

import (
	"iter"
	"maps"
	"slices"
	"time"

	"fiatjaf.com/nostr"
)

func (r *syncReplica) revokedOperation(o syncStoredOperation, b syncLogBody) bool {
	if o.Head != nil {
		return o.Head.Value != nil && o.Head.Record != nil && (r.wireDenied(o.Head.Record.VersionID) || r.wireDenied(o.Head.Record.LineageID))
	}
	if r.wireDenied(o.Op.ObjectID) {
		return true
	}
	if b == nil {
		return false
	}
	if b.refs(func(_ string, id *string) error {
		if r.wireDenied(*id) {
			return ErrSyncIneligible
		}
		return nil
	}) != nil {
		return true
	}
	v, ok := b.(*SyncVersion)
	return ok && r.wireDenied(v.Record.LineageID)
}

func (r *syncReplica) addReplicaDenial(id string, at time.Time) {
	if r.denied("replica_object", id) {
		return
	}
	r.graph.denials[[2]string{"replica_object", id}] = true
	r.graph.Denials = append(r.graph.Denials, jsonGraphDenial{"replica_object", id, at})
}
func (r *syncReplica) revoke(o syncStoredOperation, v *SyncRevoke) {
	at := time.Unix(int64(o.Order.At), 0).UTC()
	affected := map[string]bool{}
	refs := map[GraphWorkRef]bool{}
	denyAssignment := func(id string) {
		if r.load != nil {
			r.load.assignment(id)
		}
		if a, ok := r.graph.Assignments[id]; ok {
			r.addReplicaDenial(syncLocalID(r.space.key(), "assignment-revision", id), at)
			affected[a.MentionID] = true
			refs[GraphWorkRef{"assignment", id}] = true
		}
	}
	for _, wire := range v.ObjectIDs {
		denial := syncLocalID(r.space.key(), "deny", wire)
		r.addReplicaDenial(denial, at)
		refs[GraphWorkRef{"replica_object", denial}] = true
		if r.load != nil {
			r.load.readObjects(` AND object_id=?`, wire)
		}
		for ref, m := range r.objects {
			if ref.ID != wire || m.Revoked {
				continue
			}
			m.Revoked = true
			r.objects[ref] = m
			if m.LocalID != "" {
				refs[syncLocalWorkRef(ref.Kind, m.LocalID)] = true
			}
			switch ref.Kind {
			case "lineage":
				if r.load != nil {
					r.load.lineage(m.LocalID)
				}
				if l, ok := r.graph.Lineages[m.LocalID]; ok {
					l.RetiredAt = &at
					r.graph.Lineages[l.ID] = l
				}
			case "version":
				if r.load != nil {
					r.load.records("id", m.LocalID)
				}
				if rec, ok := r.graph.Records[m.LocalID]; ok {
					if r.load == nil {
						maps.Copy(refs, r.graph.forgottenVersionWorkRefs(rec.ID))
					} else {
						r.load.lineage(rec.LineageID)
						if r.load.err == nil {
							work, err := readSQLiteWorkRefSet(r.load.ctx, r.load.tx, sqliteForgottenVersionWorkRefs, rec.ID, rec.LineageID)
							r.load.err = err
							maps.Copy(refs, work)
						}
					}
					rec.DeletedAt = &at
					r.graph.Records[rec.ID] = rec
					if l := r.graph.Lineages[rec.LineageID]; l.HeadRecordID == rec.ID {
						l.RetiredAt = &at
						r.graph.Lineages[l.ID] = l
					}
				}
			case "link":
				r.revokeLinkWork(refs, m.LocalID)
				r.hideLink(m.LocalID)
			case "assignment":
				denyAssignment(m.LocalID)
			case "entity", "entity_decision":
				if r.load != nil {
					r.load.assignmentsForObject(ref.Kind, m.LocalID)
				}
				for _, a := range r.graph.Assignments {
					if a.EntityID == m.LocalID || a.DecisionID == m.LocalID {
						denyAssignment(a.RevisionID)
					}
				}
			}
		}
	}
	byRef := map[string][]string{}
	for _, p := range r.ops {
		if p.State != "revoked" {
			for _, id := range p.references() {
				byRef[id] = append(byRef[id], p.ID)
			}
		}
	}
	queue := slices.Clone(v.ObjectIDs)
	for i := 0; i < len(queue); i++ {
		ids := byRef[queue[i]]
		if r.load != nil {
			ids = append(ids, r.load.referencing(queue[i])...)
		}
		for _, id := range ids {
			p := r.ops[id]
			if p.State == "revoked" {
				continue
			}
			body, _ := decodeSyncLogBody(p.Op.Kind, p.Op.Body)
			switch b := body.(type) {
			case *SyncLink:
				local := r.mapped("link", p.Op.ObjectID)
				r.revokeLinkWork(refs, local)
				r.hideLink(local)
			case *SyncAssignment:
				denyAssignment(r.mapped("assignment", p.Op.ObjectID))
			case *SyncDecision:
				for _, ch := range b.Changes {
					denyAssignment(r.mapped("assignment", ch.AssignmentID))
				}
			}
			wasDenied := r.wireDenied(p.Op.ObjectID)
			r.finish(p, "revoked", nil)
			if !wasDenied && r.wireDenied(p.Op.ObjectID) {
				queue = append(queue, p.Op.ObjectID)
			}
		}
	}
	for id := range affected {
		r.reselectAssignment(id)
	}
	r.resolveAssignmentConflicts()
	r.graph.revokeWork(refs)
	r.finish(o, "applied", nil)
}

func (r *syncReplica) reselectAssignment(mention string) {
	if r.load != nil {
		r.load.mentionAssignments(mention)
	}
	m, ok := r.graph.Mentions[mention]
	if !ok {
		return
	}
	m.HeadAssignmentID = ""
	var best SyncEventOrder
	for _, a := range r.graph.Assignments {
		if a.MentionID != mention || r.denied("replica_object", syncLocalID(r.space.key(), "assignment-revision", a.RevisionID)) {
			continue
		}
		order, ok := r.assignmentOrder(a.RevisionID)
		if !ok {
			order.At = nostr.Timestamp(a.CreatedAt.Unix())
		}
		if m.HeadAssignmentID == "" || order.laterThan(best) || order == best && a.RevisionID < m.HeadAssignmentID {
			best = order
			m.HeadAssignmentID = a.RevisionID
		}
	}
	r.graph.Mentions[mention] = m
}

func suppressionID(space, partition string, producer GraphSourceClass, key string) string {
	return syncLocalID(space, "suppress", partition+":"+string(producer)+":"+key)
}
func (r *syncReplica) linkSuppressed(part string, p GraphSourceClass, key string) bool {
	return r.denied("replica_object", suppressionID(r.space.key(), part, p, key))
}
func (r *syncReplica) markSuppressed(part string, v *SyncLink, wireID string, at time.Time) {
	p, key := v.Producer, v.AssertionKey
	r.addReplicaDenial(suppressionID(r.space.key(), part, p, key), at)
	if r.load != nil {
		r.load.suppressionLinks(part, v, wireID)
	}
	var legacy []MemoryLink
	for _, l := range r.graph.Links {
		rev := r.graph.LinkRevisions[l.HeadRevisionID]
		if l.PartitionKey != part || rev.State == LinkRemoved || rev.Provenance.SourceClass != p {
			continue
		}
		if rev.Provenance.AssertionKey == key {
			r.hideLink(l.LinkID)
			continue
		}
		if !syncHex(key) {
			continue // Derived legacy keys are always lowercase SHA-256 hex.
		}
		if r.load != nil {
			r.load.suppressionMappings(l, rev)
		}
		legacy = append(legacy, l)
	}
	if len(legacy) == 0 {
		return
	}
	objects := collectLinkWireMappings(maps.Values(r.objects))[r.space.key()]
	for _, l := range legacy {
		if someLocalLinkKey(l, r.graph.LinkRevisions[l.HeadRevisionID], objects, func(k string) bool { return k == key }) {
			r.hideLink(l.LinkID)
		}
	}
}
func (r *syncReplica) linkPreviouslySuppressed(l MemoryLink, rev MemoryLinkRevision) bool {
	if r.load != nil {
		r.load.suppressionMappings(l, rev)
	}
	objects := collectLinkWireMappings(maps.Values(r.objects))[r.space.key()]
	return someLocalLinkKey(l, rev, objects, func(key string) bool {
		// The caller already checked the incoming key.
		return key != rev.Provenance.AssertionKey && r.linkSuppressed(l.PartitionKey, rev.Provenance.SourceClass, key)
	})
}

func (r *syncReplica) hideLink(id string) {
	l, ok := r.graph.Links[id]
	if !ok {
		return
	}
	rev := r.graph.LinkRevisions[l.HeadRevisionID]
	if rev.State == LinkRemoved {
		return
	}
	rev.PreviousRevisionID = rev.RevisionID
	rev.RevisionID = syncLocalID(r.space.key(), "suppressed", rev.RevisionID)
	rev.State = LinkRemoved
	r.graph.LinkRevisions[rev.RevisionID] = rev
	r.setEvidence("link", rev.RevisionID, rev.Provenance)
	l.HeadRevisionID = rev.RevisionID
	r.graph.Links[id] = l
}

type linkWireMappings map[SyncRef][]SyncObject

func collectLinkWireMappings(objects iter.Seq[SyncObject]) map[string]linkWireMappings {
	spaces := map[string]linkWireMappings{}
	for o := range objects {
		if o.LocalID == "" {
			continue
		}
		if spaces[o.Space] == nil {
			spaces[o.Space] = linkWireMappings{}
		}
		ref := SyncRef{o.Kind, o.LocalID}
		spaces[o.Space][ref] = append(spaces[o.Space][ref], o)
	}
	return spaces
}

func localLinkKeyRefs(l MemoryLink, rev MemoryLinkRevision) []SyncRef {
	refs := []SyncRef{{"lineage", l.SrcLineageID}, {"lineage", l.DstLineageID}}
	switch p := rev.Provenance.SourceClass; {
	case p == GraphSourceAgent || p == GraphSourceOperator:
		refs = append(refs, SyncRef{"link", l.LinkID})
	case syncProducerUsesEvidence(p):
		for _, e := range rev.Provenance.Evidence {
			refs = append(refs, SyncRef{"version", e.RecordID})
		}
	}
	return refs
}

// Each endpoint can use any of its wire IDs. Revoked mappings take part in
// the set just like current mappings: re-sharing does not undo a removal.
func someLocalLinkKey(l MemoryLink, rev MemoryLinkRevision, objects linkWireMappings, matches func(string) bool) bool {
	refs := localLinkKeyRefs(l, rev)
	ids := make([]string, len(refs))
	first := make(map[SyncRef]int, len(refs))
	positions := make([]int, len(refs))
	for i, ref := range refs {
		if len(objects[ref]) == 0 {
			return false
		}
		if j, ok := first[ref]; ok && i >= 2 {
			// Multiple evidence roles for one version share its wire ID.
			positions[i] = j
		} else {
			first[ref] = i
			positions[i] = i
		}
	}
	p := rev.Provenance.SourceClass
	var visit func(int) bool
	visit = func(i int) bool {
		if i == len(refs) {
			link, evidence := "", ids[2:]
			if p == GraphSourceAgent || p == GraphSourceOperator {
				link, evidence = ids[2], nil
			}
			return matches(portableLinkAssertionKey(p, l.Kind, ids[0], ids[1], link, evidence))
		}
		if j := positions[i]; j != i {
			ids[i] = ids[j]
			return visit(i + 1)
		}
		for _, o := range objects[refs[i]] {
			ids[i] = o.ObjectID
			if visit(i + 1) {
				return true
			}
		}
		return false
	}
	return visit(0)
}

func localLinkDenied(space string, l MemoryLink, rev MemoryLinkRevision, objects linkWireMappings, denied func(string) bool) bool {
	for _, o := range objects[SyncRef{"link", l.LinkID}] {
		if !o.Revoked && denied(syncLocalID(space, "deny", o.ObjectID)) {
			return true
		}
	}
	return someLocalLinkKey(l, rev, objects, func(key string) bool {
		return denied(suppressionID(space, l.PartitionKey, rev.Provenance.SourceClass, key))
	})
}

func (s *jsonGraphSnapshot) syncSuppressesLocalLink(l MemoryLink, rev MemoryLinkRevision) bool {
	for space, objects := range collectLinkWireMappings(slices.Values(s.SyncObjects)) {
		if localLinkDenied(space, l, rev, objects, func(id string) bool { return s.denials[[2]string{"replica_object", id}] }) {
			return true
		}
	}
	return false
}

func (e *sqliteGraphExecutor) syncSuppressesLocalLink(l MemoryLink, rev MemoryLinkRevision) (bool, error) {
	ids := []string{l.LinkID, l.SrcLineageID, l.DstLineageID}
	for _, evidence := range rev.Provenance.Evidence {
		ids = append(ids, evidence.RecordID)
	}
	rows, err := syncReadRows(e.ctx, e.tx, recordJSON(ids), `SELECT space,kind,object_id,local_id,revoked FROM memory_graph_sync_objects WHERE local_id IN (SELECT value FROM json_each(?))`, func(row graphRow) (o SyncObject, err error) {
		err = row.Scan(&o.Space, &o.Kind, &o.ObjectID, &o.LocalID, &o.Revoked)
		return
	})
	if err != nil {
		return false, err
	}
	for space, objects := range collectLinkWireMappings(slices.Values(rows)) {
		blocked := localLinkDenied(space, l, rev, objects, func(id string) bool {
			var denied bool
			err = e.row(`SELECT EXISTS(SELECT 1 FROM memory_graph_denials WHERE kind='replica_object' AND id=?)`, id).Scan(&denied)
			return denied || err != nil
		})
		if blocked {
			return err == nil, err
		}
	}
	return false, nil
}

func syncProducerUsesEvidence(p GraphSourceClass) bool {
	return slices.Contains([]GraphSourceClass{GraphSourceLineage, GraphSourceReflection, GraphSourcePromotion, GraphSourceModel, GraphSourceLegacy}, p)
}
