package memory

import (
	"context"
	"maps"
	"slices"
	"strconv"
	"time"

	"fiatjaf.com/nostr"
	cascadia "git.sharegap.net/cascadia/cascadia-go"
	"metiq/internal/nostr/nipae"
)

type syncForget struct {
	records      map[string]bool
	wireIDs      []string
	localOnly    bool
	deferSigning bool
}

func (o syncStoredOperation) references() []string {
	if o.ErasedRefs != nil {
		return o.ErasedRefs
	}
	if o.Head != nil {
		if o.Head.Value != nil && o.Head.Record != nil {
			return []string{o.Head.Record.LineageID, o.Head.Record.VersionID}
		}
		return nil // Keep tombstones even after revoking the lineage.
	}
	if o.Op.Kind == "revoke" || o.Op.Kind == "" {
		return nil
	}
	b, err := decodeSyncLogBody(o.Op.Kind, o.Op.Body)
	if err != nil {
		return nil
	}
	refs := []string{o.Op.ObjectID}
	if v, ok := b.(*SyncVersion); ok {
		refs = append(refs, v.Record.LineageID)
	}
	_ = b.refs(func(_ string, id *string) error { refs = append(refs, *id); return nil })
	slices.Sort(refs)
	return slices.Compact(refs)
}

func syncDeletionTags(target string) nostr.Tags {
	return nostr.Tags{{"e", target}, {"k", strconv.Itoa(int(cascadia.NIP78_APP_DATA_REGULAR))}, {"-"}}
}

func (c *MemorySyncCodec) syncDeletionTarget(e nostr.Event) (string, bool) {
	if e.Kind != nostr.KindDeletion || e.PubKey != c.Space.Agent || e.Content != "" || !e.CheckID() || !e.VerifySignature() {
		return "", false
	}
	for _, t := range e.Tags {
		if len(t) == 2 && t[0] == "e" && syncHex(t[1]) && exactSyncTags(e.Tags, syncDeletionTags(t[1])) {
			return t[1], true
		}
	}
	return "", false
}

// New sharing lifetimes need new immutable operation IDs, too. Preserve
// the original operation key for mappings made before revocation support.
func syncObjectLifetime(s *jsonGraphSnapshot, space MemorySpace, kind, id string) string {
	var revoked int
	for _, m := range s.SyncObjects {
		if m.Space == space.key() && m.Kind == kind && m.LocalID == id && m.Revoked {
			revoked++
		}
	}
	if revoked == 0 {
		return ""
	}
	return ":share:" + strconv.Itoa(revoked)
}

func syncVersionOperationID(d syncDraft, c *MemorySyncCodec, id string) string {
	return "version:" + id + syncObjectLifetime(d.s, c.Space, "version", id)
}

func publishedRecordEligible(c *MemorySyncCodec, in SyncRecordInput, carried *SyncRecordBody) bool {
	return retainedPublicationEligible(c, in, carried, false)
}

func retainedPublicationEligible(c *MemorySyncCodec, in SyncRecordInput, carried *SyncRecordBody, detached bool) bool {
	r, l := in.Record, in.Lineage
	if r.ID == "" || l.ID == "" || r.PartitionKey != l.PartitionKey || syncMetadataFlag(r.Metadata, "durable_import") {
		return false
	}
	var part SyncPartition
	if carried != nil {
		part = carried.Partition
		if part.Scope != r.Scope {
			return false
		}
		// When detached the original publication's mapping (not a newly
		// resolved workspace) is the only relevant authority for revocation.
		if !detached {
			key, err := c.ResolvePartition(part)
			if err != nil || key != l.PartitionKey {
				return false
			}
		}
		in.Durable = in.Durable || carried.Eligibility.DurableClass == "durable" && (r.Source.Kind == "memory_sync" || syncDurableRecord(r))
		in.OperatorApproved = carried.Eligibility.OperatorApproved
	} else if detached {
		part = SyncPartition{Scope: r.Scope}
	} else {
		var err error
		part, err = c.outboundPartition(l.PartitionKey, r.Scope)
		if err != nil {
			return false
		}
	}
	body := SyncRecordBody{Type: r.Type, Origin: r.OriginClass, Partition: part, Eligibility: in.eligibility()}
	return EvaluateSyncEligibility(&body, SyncEventOrder{}, in.Local) == nil
}

// Traverse published operations, not current labels or text. History can
// reference forgotten evidence even when today's object revision does not.
func revokePublications(ctx context.Context, s *jsonGraphSnapshot, c *MemorySyncCodec, receipt GraphReceipt, actor GraphActor, now time.Time, forget syncForget) (bool, error) {
	r := newSyncReplica(c.Space, s)
	dirtyRecords, dirtyLines := map[string]bool{}, map[string]bool{}
	dirtyLinks, dirtyEntities := map[string]bool{}, map[string]bool{}
	for _, delta := range receipt.Changed {
		switch delta.Kind {
		case "record":
			dirtyRecords[delta.ID] = true
			if rec := s.Records[delta.ID]; rec.LineageID != "" && delta.After != nil {
				dirtyLines[rec.LineageID] = true
			}
		case "lineage":
			dirtyLines[delta.ID] = true
		case "link":
			dirtyLinks[delta.ID] = true
		case "entity":
			dirtyEntities[delta.ID] = true
		}
	}
	objects := map[string]SyncObject{}
	localObjects := map[SyncRef]string{}
	for ref, m := range r.objects {
		objects[ref.ID] = m
		if !m.Revoked {
			localObjects[SyncRef{m.Kind, m.LocalID}] = m.ObjectID
		}
	}
	latest := map[string]syncStoredOperation{}
	type recordPublication struct {
		body  SyncRecordBody
		order SyncEventOrder
	}
	versions := map[string]recordPublication{}
	rememberVersion := func(b SyncRecordBody, order SyncEventOrder) {
		if old := versions[b.VersionID]; old.body.VersionID == "" || order.laterThan(old.order) {
			versions[b.VersionID] = recordPublication{b, order}
		}
	}
	published := map[string]bool{}
	dependents := map[string][]string{}
	refsByOp := map[string][]string{}
	for _, o := range r.ops {
		if o.HeadLineage != "" && o.State != "pending" && (latest[o.HeadLineage].ID == "" || o.Order.laterThan(latest[o.HeadLineage].Order)) {
			latest[o.HeadLineage] = o
		}
		if o.Head != nil && o.Head.Record != nil && o.Head.Value != nil {
			rememberVersion(*o.Head.Record, o.Order)
		}
		refs := o.references()
		if len(refs) != 0 {
			refsByOp[o.ID] = refs
			for _, id := range refs {
				published[id] = true
			}
		}
		if o.Op.Kind == "" || o.Op.Kind == "revoke" {
			continue
		}
		if v, err := decodeSyncLogBody(o.Op.Kind, o.Op.Body); err == nil {
			switch b := v.(type) {
			case *SyncVersion:
				rememberVersion(b.Record, o.Order)
			case *SyncDecision:
				for _, change := range b.Changes {
					dependents[o.Op.ObjectID] = append(dependents[o.Op.ObjectID], change.AssignmentID)
				}
			}
		}
		for _, ref := range refs {
			if ref != o.Op.ObjectID {
				dependents[ref] = append(dependents[ref], o.Op.ObjectID)
				// A locally redacted decision no longer has a typed body;
				// its assignment mappings still identify the atomic batch.
				if o.Op.Kind == "entity_decision" && o.State == "revoked" && objects[ref].Kind == "assignment" {
					dependents[o.Op.ObjectID] = append(dependents[o.Op.ObjectID], ref)
				}
			}
		}
	}
	targets := map[string]bool{}
	var queue []string
	add := func(id string) {
		if published[id] && !targets[id] && !r.wireDenied(id) && !objects[id].Revoked {
			targets[id] = true
			queue = append(queue, id)
		}
	}
	tombstones := map[string]syncStoredOperation{}
	for wire, head := range latest {
		m := objects[wire]
		if m.Address == "" || m.Revoked || head.tombstone() {
			continue
		}
		ver := head.HeadVersion
		if ver == "" && head.Head != nil && head.Head.Record != nil {
			ver = head.Head.Record.VersionID
		}
		l := s.Lineages[m.LocalID]
		forgetHead := slices.Contains(forget.wireIDs, wire) || forget.records[l.HeadRecordID] || l.HeadRecordID == "" && forget.records[objects[ver].LocalID]
		if !forgetHead && dirtyLines[m.LocalID] {
			in := syncRecordIn(s, l.HeadRecordID, actor)
			var carried *SyncRecordBody
			if carriedVersion, ok := versions[localObjects[SyncRef{"version", l.HeadRecordID}]]; ok {
				carried = &carriedVersion.body
			} else if forget.deferSigning && in.Record.Scope == MemoryRecordScopeProject && m.WorkspaceID != "" {
				// Only reuse the established portable workspace for this lineage.
				carried = &SyncRecordBody{Partition: SyncPartition{Scope: in.Record.Scope, WorkspaceID: m.WorkspaceID}}
			}
			forgetHead = !retainedPublicationEligible(c, in, carried, forget.deferSigning)
		}
		if forgetHead {
			add(wire)
			if targets[wire] {
				tombstones[wire] = head
			}
		}
	}
	eligibleEntities := map[string]bool{}
	for _, mention := range s.Mentions {
		entity := s.Assignments[mention.HeadAssignmentID].EntityID
		if !dirtyEntities[entity] || eligibleEntities[entity] {
			continue
		}
		in := syncRecordIn(s, mention.RecordID, actor)
		var body *SyncRecordBody
		if v, ok := versions[localObjects[SyncRef{"version", mention.RecordID}]]; ok {
			body = &v.body
		}
		eligibleEntities[entity] = retainedPublicationEligible(c, in, body, forget.deferSigning)
	}
	for wire, m := range objects {
		switch m.Kind {
		case "version":
			if forget.records[m.LocalID] {
				add(wire)
			} else if carried, ok := versions[wire]; ok {
				in := syncRecordIn(s, m.LocalID, actor)
				if (dirtyRecords[m.LocalID] || dirtyLines[in.Lineage.ID]) && !retainedPublicationEligible(c, in, &carried.body, forget.deferSigning) {
					add(wire)
				}
			}
		case "entity":
			if dirtyEntities[m.LocalID] && !eligibleEntities[m.LocalID] {
				add(wire)
			}
		case "link":
			if dirtyLinks[m.LocalID] {
				link := s.Links[m.LocalID]
				rev := s.LinkRevisions[link.HeadRevisionID]
				if rev.State != LinkRemoved && (rev.State != LinkActive || rev.Taint.ExternalTool || rev.Taint.Network) {
					add(wire)
				}
			}
		}
	}
	for _, wire := range forget.wireIDs {
		add(wire)
	}
	if len(forget.records) != 0 {
		// Some provenance is intentionally local-only and therefore absent
		// from the wire body (e.g. extra support for an assignment).
		for _, e := range s.Evidence {
			if !forget.records[e.RecordID] {
				continue
			}
			id := e.RevisionID
			if e.ObjectKind == "link" {
				id = s.LinkRevisions[id].LinkID
			}
			add(localObjects[SyncRef{e.ObjectKind, id}])
		}
		// Hard erasure already deleted affected assertions and their local
		// evidence rows. Check mapped materialized objects, not staged ones.
		for _, o := range r.ops {
			if o.State != "applied" {
				continue
			}
			m := objects[o.Op.ObjectID]
			switch m.Kind {
			case "entity":
				if s.Entities[m.LocalID].ID == "" {
					add(m.ObjectID)
				}
			case "link":
				if s.Links[m.LocalID].LinkID == "" {
					add(m.ObjectID)
				}
			case "mention":
				if s.Mentions[m.LocalID].ID == "" {
					add(m.ObjectID)
				}
			case "assignment":
				if s.Assignments[m.LocalID].RevisionID == "" {
					add(m.ObjectID)
				}
			case "entity_decision":
				if s.Decisions[m.LocalID].ID == "" {
					add(m.ObjectID)
				}
			}
		}
	}
	for i := 0; i < len(queue); i++ {
		for _, id := range dependents[queue[i]] {
			add(id)
		}
	}
	if len(targets) == 0 {
		return false, nil
	}

	refs := map[GraphWorkRef]bool{}
	for wire := range targets {
		if o := objects[wire]; o.LocalID != "" {
			refs[syncLocalWorkRef(o.Kind, o.LocalID)] = true
			if o.Kind == "link" {
				r.revokeLinkWork(refs, o.LocalID)
			}
		}
		refs[GraphWorkRef{"replica_object", syncLocalID(c.Space.key(), "deny", wire)}] = true
	}
	s.revokeWork(refs)
	d := syncDraft{s}
	sign := !forget.localOnly && !forget.deferSigning
	if sign {
		for _, lineage := range slices.Sorted(maps.Keys(tombstones)) {
			m, h := objects[lineage], tombstones[lineage]
			// The coordinate and ordering are enough to remove an engram.
			// Do not copy forgotten metadata into the tombstone extension.
			prior := &nostr.Event{PubKey: c.Space.Agent, Kind: cascadia.NIPAE_AGENT_ENGRAM, CreatedAt: h.Order.At, Tags: syncHeadTags(m.Address, c.Space.Owner)}
			e, err := c.buildEngram(ctx, m, nipae.Body{Slug: syncSlugPrefix + lineage}, now, prior)
			if err != nil {
				return false, err
			}
			if _, err := d.putEvent(ctx, c, e, now); err != nil {
				return false, err
			}
		}
		for batch := range slices.Chunk(slices.Sorted(maps.Keys(targets)), 128) {
			e, err := c.buildLog(ctx, SyncLogInput{ID: "revoke:" + batch[0], CreatedAt: now}, batch[0], &SyncRevoke{ObjectIDs: batch}, now)
			if err != nil {
				return false, err
			}
			if _, err := d.putEvent(ctx, c, e, now); err != nil {
				return false, err
			}
		}
	}
	redacted := map[string]bool{}
	for id, refs := range refsByOp {
		if !slices.ContainsFunc(refs, func(ref string) bool { return targets[ref] }) {
			continue
		}
		o := r.ops[id]
		eventID := o.Order.ID.Hex()
		redacted[eventID] = true
		if sign && o.Op.Kind != "" {
			e, err := c.signSyncEvent(ctx, nostr.Event{PubKey: c.Space.Agent, Kind: nostr.KindDeletion, CreatedAt: nostr.Timestamp(now.Unix()), Tags: syncDeletionTags(eventID)})
			if err != nil {
				return false, err
			}
			if _, err := d.putEvent(ctx, c, e, now); err != nil {
				return false, err
			}
		}
	}
	// Re-read the draft after adding signer mappings and events. Redact the
	// ledger without applying remote edits to the local graph (e.g. unpin).
	r = newSyncReplica(c.Space, s)
	anchor := ""
	for _, o := range r.ops {
		if redacted[o.Order.ID.Hex()] {
			r.redact(o)
			if anchor == "" || o.ID < anchor {
				anchor = o.ID
			}
		}
	}
	if forget.deferSigning && !forget.localOnly && anchor != "" {
		// Keep the owed publication in an opaque operation dedupe row, not
		// a per-relay delivery queue. No forgotten payload survives here.
		o := r.ops[anchor]
		ids := append(slices.Clone(o.DeferredRevokes), slices.Sorted(maps.Keys(targets))...)
		slices.Sort(ids)
		o.DeferredRevokes = slices.Compact(ids)
		r.ops[anchor] = o
	}
	if sign {
		for id := range targets {
			r.addReplicaDenial(syncLocalID(c.Space.key(), "deny", id), now)
		}
		for ref, m := range r.objects {
			if targets[ref.ID] {
				m.Revoked = true
				r.objects[ref] = m
			}
		}
	}
	r.materialize()
	return true, nil
}
