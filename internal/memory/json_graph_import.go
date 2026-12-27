package memory

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"metiq/internal/store/state"
)

// JSONGraphLegacySources supplies the local lexical index and complete local
// projection snapshots. The caller prepares snapshots before opening a writer;
// there is no network access, search/result cap, or inferred match by text.
type JSONGraphLegacySources struct {
	Index        *Index
	LocalVectors *LanceDBBackend
	Projections  map[string][]IndexedMemory
	Bindings     LegacyWriteBindings
	// export is called only when initializing a new authority, under its lock.
	export func(context.Context) (LegacyMemorySnapshot, error)
}

type JSONLegacyConflict struct {
	RecordID  string   `json:"record_id"`
	Preferred string   `json:"preferred,omitempty"`
	Sources   []string `json:"sources"`
	// Keep unresolved candidates out of typed reads; no arbitrary source wins
	// when several projections disagree and the primary index has no document.
	Candidates []IndexedMemory `json:"unresolved_candidates,omitempty"`
}

type jsonQuarantinedAssertion struct {
	ID       string          `json:"id"`
	Kind     LinkKind        `json:"kind"`
	Src      string          `json:"src_record_id"`
	Dst      string          `json:"dst_record_id"`
	Origin   string          `json:"origin"`
	Evidence []GraphEvidence `json:"evidence"`
	Reason   string          `json:"reason"`
}

func importJSONGraph(ctx context.Context, legacy JSONGraphLegacySources) (*jsonGraphSnapshot, error) {
	s := newJSONGraphSnapshot()
	const primary, vector = "json-index", "local-vector"
	s.Migration.Backup = "legacy_source_unchanged"
	indexed := map[string]map[string]IndexedMemory{}
	forgotten, denied := map[string]bool{}, map[string]bool{}
	if legacy.Index != nil {
		docs, sessions, ids := legacy.Index.snapshotGraphImport()
		for _, id := range sessions {
			if id = graphID(id); id != "" {
				forgotten[id] = true
			}
		}
		for _, id := range ids {
			if id = graphID(id); id != "" {
				denied[id] = true
			}
		}
		indexed[primary] = map[string]IndexedMemory{}
		for _, d := range docs {
			if err := addLegacyJSONDocument(indexed[primary], d); err != nil {
				return nil, err
			}
		}
	}
	if legacy.LocalVectors != nil {
		vectors, err := legacy.LocalVectors.store.All(ctx)
		if err != nil {
			return nil, err
		}
		indexed[vector] = map[string]IndexedMemory{}
		for _, d := range vectorDocsToIndexed(vectors) {
			if err := addLegacyJSONDocument(indexed[vector], d); err != nil {
				return nil, err
			}
		}
	}
	if legacy.export != nil {
		snapshot, err := legacy.export(ctx)
		if err != nil {
			return nil, err
		}
		legacy.Projections = maps.Clone(legacy.Projections)
		if legacy.Projections == nil {
			legacy.Projections = map[string][]IndexedMemory{}
		}
		legacy.Projections["configured-backend"] = snapshot.Records
		for _, id := range snapshot.ForgottenSessions {
			if id = graphID(id); id != "" {
				forgotten[id] = true
			}
		}
		for _, id := range snapshot.DeniedRecords {
			if id = graphID(id); id != "" {
				denied[id] = true
			}
		}
	}
	for id := range forgotten {
		if binding, ok := legacy.Bindings.Sessions[id]; ok && binding.SessionID != "" {
			forgotten[binding.SessionID] = true
		}
	}
	for id, binding := range legacy.Bindings.Sessions {
		if forgotten[binding.SessionID] {
			forgotten[id] = true
		}
	}
	for name, docs := range legacy.Projections {
		if graphID(name) == "" || name == primary || (name == vector && legacy.LocalVectors != nil) {
			return nil, invalidGraph("invalid legacy projection name")
		}
		indexed[name] = map[string]IndexedMemory{}
		for _, d := range docs {
			if err := addLegacyJSONDocument(indexed[name], d); err != nil {
				return nil, err
			}
		}
	}
	s.ForgottenSessions = append(s.ForgottenSessions, slices.Sorted(maps.Keys(forgotten))...)
	for _, id := range slices.Sorted(maps.Keys(denied)) {
		// Existing guards carry no individual timestamp. Store the zero time as
		// unknown rather than attributing the denial to this migration.
		s.Denials = append(s.Denials, jsonGraphDenial{Kind: "record", ID: id})
	}
	byID := map[string][]string{}
	for _, name := range slices.Sorted(maps.Keys(indexed)) {
		for id := range indexed[name] {
			byID[id] = append(byID[id], name)
		}
	}
	records := map[string]*migrationRecord{}
	resolve := legacy.Bindings.workspaceResolver(true)
	for _, id := range slices.Sorted(maps.Keys(byID)) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		sources := byID[id]
		blocked := denied[id]
		for _, name := range sources {
			blocked = blocked || forgotten[graphID(indexed[name][id].SessionID)]
		}
		if blocked {
			if !denied[id] {
				s.Denials = append(s.Denials, jsonGraphDenial{Kind: "record", ID: id})
				denied[id] = true
			}
			continue
		}
		doc, preferred := indexed[primary][id]
		if !preferred {
			doc = indexed[sources[0]][id]
		}
		different := slices.ContainsFunc(sources, func(source string) bool {
			return !equalLegacyJSONDocument(indexed[source][id], doc)
		})
		if different {
			conflict := JSONLegacyConflict{RecordID: id, Sources: sources}
			if preferred {
				conflict.Preferred = primary
			} else {
				for _, name := range sources {
					conflict.Candidates = append(conflict.Candidates, indexed[name][id])
				}
			}
			s.LegacyConflicts = append(s.LegacyConflicts, conflict)
			s.Migration.Cases["projection_conflict"]++
			if !preferred {
				continue
			}
		}
		r := legacyIndexedGraphRecord(doc)
		mr := &migrationRecord{MemoryRecord: r, legacy: true, provenanceUnbound: strings.EqualFold(graphID(doc.Source), MemorySourceKindNostr), chunkHidden: doc.MemStatus == state.MemStatusSuperseded || doc.MemStatus == state.MemStatusContradicted || doc.InvalidatedAt > 0}
		bindLegacyGraphRecord(mr, legacy.Bindings, resolve, &s.Migration)
		records[id] = mr
	}
	claims := jsonLegacyAssertions(records, denied)
	for _, l := range migrationLineages(records, claims, &s.Migration) {
		head := l.head
		lineage := MemoryLineage{ID: l.root.LineageID, PartitionKey: l.root.PartitionKey, HeadRecordID: head.ID, CreatedAt: graphTime(l.root.CreatedAt)}
		if head.DeletedAt != nil {
			lineage.RetiredAt = graphOptionalTime(head.DeletedAt)
		} else if head.SupersededBy != "" || head.chunkHidden {
			lineage.RetiredAt = graphOptionalTime(&head.UpdatedAt)
		}
		s.Lineages[lineage.ID] = lineage
	}
	for _, a := range claims {
		id := StableMemoryRecordID("legacy-assertion", string(a.class), a.src, a.dst)
		evidence := []GraphEvidence{{a.src, EvidenceSource}, {a.dst, EvidenceTarget}}
		why := legacyAssertionReason(a, records)
		if why != "" {
			s.QuarantinedAssertions = append(s.QuarantinedAssertions, jsonQuarantinedAssertion{id, a.kind(), a.src, a.dst, a.origin(), evidence, why})
			s.Migration.QuarantinedAssertions[why]++
			stripQuarantinedLegacyAssertion(a, records)
			continue
		}
		src, dst := records[a.src], records[a.dst]
		rev := StableMemoryRecordID("legacy-assertion-revision", id)
		const actor = "system:legacy-migration"
		s.Links[id] = MemoryLink{LinkID: id, PartitionKey: src.PartitionKey, Kind: a.kind(), SrcLineageID: src.LineageID, DstLineageID: dst.LineageID, Producer: actor, AssertionKey: id, HeadRevisionID: rev}
		s.LinkRevisions[rev] = MemoryLinkRevision{LinkID: id, RevisionID: rev, State: LinkActive, Confidence: 1, CreatedAt: graphTime(src.CreatedAt),
			Provenance: GraphProvenance{SourceClass: a.class, ActorID: actor, AssertionKey: id, Evidence: evidence},
			Taint:      MemoryTaint{ExternalTool: src.Taint.ExternalTool || dst.Taint.ExternalTool, Network: src.Taint.Network || dst.Taint.Network}}
		for _, v := range evidence {
			s.Evidence = append(s.Evidence, jsonGraphEvidence{"link", rev, v})
		}
	}
	for _, v := range records {
		s.Records[v.ID] = v.MemoryRecord
	}
	// Do not keep assertions referring to legacy purges even as quarantine data.
	return s, nil
}

func addLegacyJSONDocument(dst map[string]IndexedMemory, d IndexedMemory) error {
	d.MemoryID = graphID(d.MemoryID)
	if d.MemoryID == "" || strings.TrimSpace(d.Text) == "" {
		return invalidGraph("legacy JSON record missing ID or text")
	}
	if prev, ok := dst[d.MemoryID]; ok && !equalLegacyJSONDocument(prev, d) {
		return fmt.Errorf("%w: duplicate legacy document ID in one source", ErrGraphConflict)
	}
	d.Keywords = slices.Clone(d.Keywords)
	dst[d.MemoryID] = d
	return nil
}

func equalLegacyJSONDocument(a, b IndexedMemory) bool {
	// Both sources use the same wire shape; nil/non-nil empty slices are the
	// same omitted field, not a projection disagreement.
	return recordJSON(a) == recordJSON(b)
}

func legacyIndexedGraphRecord(d IndexedMemory) MemoryRecord {
	at := time.Unix(d.Unix, 0).UTC()
	// Carry only attributes the document actually supplies. In particular,
	// don't synthesize a summary, tags, embedding metadata or a predecessor.
	r := MemoryRecord{ID: d.MemoryID, Type: NormalizeMemoryRecordType(d.Type), Scope: MemoryRecordScopeLocal, Subject: d.Topic, Text: d.Text,
		Keywords: slices.Clone(d.Keywords), Confidence: d.Confidence, Source: MemorySource{SessionID: graphID(d.SessionID), Kind: d.Source},
		OriginClass: MemoryOriginClass(d.OriginClass), SessionKind: MemorySessionKind(d.SessionKind), RecalledContent: d.RecalledContent,
		Taint: MemoryTaint{ExternalTool: d.ExternalToolTaint, Network: d.NetworkTaint}, CreatedAt: at, UpdatedAt: at, ValidFrom: at, SupersededBy: graphID(d.SupersededBy)}
	for key, value := range map[string]string{"role": d.Role, "goal_id": d.GoalID, "task_id": d.TaskID, "run_id": d.RunID,
		"episode_kind": d.EpisodeKind, "reviewed_by": d.ReviewedBy, "mem_status": d.MemStatus, "invalidated_by": d.InvalidatedBy, "invalidate_reason": d.InvalidateReason} {
		if value != "" {
			if r.Metadata == nil {
				r.Metadata = map[string]any{}
			}
			r.Metadata[key] = value
		}
	}
	if d.ReviewedAt != 0 {
		if r.Metadata == nil {
			r.Metadata = map[string]any{}
		}
		r.Metadata["reviewed_at"] = d.ReviewedAt
	}
	if d.SessionID != "" {
		r.Scope = MemoryRecordScopeSession
	}
	if d.ExpiresAt > 0 {
		t := time.Unix(d.ExpiresAt, 0).UTC()
		r.ValidUntil = &t
	}
	if d.InvalidatedAt > 0 {
		t := time.Unix(d.InvalidatedAt, 0).UTC()
		r.DeletedAt = &t
	}
	return r
}

func jsonLegacyAssertions(records map[string]*migrationRecord, denied map[string]bool) []legacyAssertion {
	var out []legacyAssertion
	for _, id := range slices.Sorted(maps.Keys(records)) {
		r := records[id]
		if r.SupersededBy != "" {
			if denied[r.SupersededBy] {
				r.chunkHidden = true
				r.SupersededBy = ""
			} else {
				out = append(out, legacyAssertion{r.SupersededBy, r.ID, GraphSourceLegacy, legacyBackward})
			}
		}
	}
	return out
}
