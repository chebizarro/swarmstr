package memory

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"sort"
	"strings"
	"time"
)

func (b *SQLiteBackend) recallLexical(ctx context.Context, q MemoryQuery, search string, intent QueryIntent, now time.Time) ([]memoryRankedRecord, error) {
	if b.db == nil {
		return nil, &GraphUnavailableError{"graph recall"}
	}
	q.Mode = "fast"
	fts := buildFTSQuery(search)
	if fts == "" && len(tokenizeFTSQuery(search)) == 0 {
		return nil, nil
	}
	limit := memoryCandidateLimit(max(q.Limit, graphRecordSeeds))
	records, ranks, _, err := b.fetchMemoryQueryCandidates(ctx, q, fts, limit)
	// If all FTS hits are invisible, try the existing lexical LIKE provider.
	if err == nil && fts != "" {
		access, _ := MemoryAccessFromContext(ctx)
		store, _ := ctx.Value(admittedQueryStoreKey{}).(Store)
		access = access.ForHistory(false)
		admitted := false
		for _, r := range records {
			_, ok, err := readAdmittedMemory(ctx, access, r.ID, b.recallRecord, b, func(r MemoryRecord) bool {
				return MemoryEditorBlocked(store, r) || !recallMatches(r, q)
			})
			if err != nil {
				return nil, err
			}
			if ok {
				admitted = true
				break
			}
		}
		if !admitted {
			records, ranks, _, err = b.fetchMemoryLikeCandidates(ctx, q, search, limit)
		}
	}
	if err != nil {
		return nil, err
	}
	out := rankMemoryRecords(records, ranks, q, intent, now)
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Score != out[j].Score {
			return out[i].Score > out[j].Score
		}
		if !out[i].Record.UpdatedAt.Equal(out[j].Record.UpdatedAt) {
			return out[i].Record.UpdatedAt.After(out[j].Record.UpdatedAt)
		}
		return out[i].Record.ID < out[j].Record.ID
	})
	return out, nil
}
func (b *SQLiteBackend) recallLinks(ctx context.Context, id string, kind LinkKind, incoming bool, after string, limit int) ([]MemoryLink, error) {
	column := "src_lineage_id"
	if incoming {
		column = "dst_lineage_id"
	}
	rows, err := b.graphEditorDB(ctx).QueryContext(ctx, strings.TrimSuffix(selectGraphLink, "link_id=?")+column+"=? AND kind=? AND link_id>? ORDER BY link_id LIMIT ?", id, kind, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []MemoryLink
	for rows.Next() {
		l, err := scanGraphLink(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// Apply the same assertion and historical evidence denials to point and
// batched head reads. Evidence on any prior revision can suppress a link.
const graphLinkReadableSQL = ` AND NOT EXISTS(
 SELECT 1 FROM memory_graph_denials WHERE kind='assertion' AND id=l.link_id)
 AND NOT EXISTS (
   SELECT 1 FROM memory_graph_link_revisions rev
   JOIN memory_graph_evidence dep ON dep.object_kind='link' AND dep.revision_id=rev.revision_id
   LEFT JOIN memory_records r ON r.id=dep.record_id
   LEFT JOIN memory_lineages lineage ON lineage.id=r.lineage_id
   WHERE rev.link_id=l.link_id AND (r.id IS NULL OR r.deleted_at IS NOT NULL OR lineage.retired_at IS NOT NULL
    OR EXISTS(SELECT 1 FROM memory_graph_denials d WHERE (d.kind='record' AND d.id=r.id) OR (d.kind='lineage' AND d.id=lineage.id))
    OR EXISTS(SELECT 1 FROM forgotten_sessions WHERE session_id=r.source_session_id)))`

const graphLinkHeadColumns = `SELECT v.revision_id,v.link_id,coalesce(v.previous_revision_id,''),v.state,v.confidence,
 v.created_at,v.valid_from,v.valid_until,v.provenance_json,v.taint`
const graphLinkHeadJoin = ` CROSS JOIN memory_graph_link_revisions v ON v.revision_id=l.head_revision_id AND v.link_id=l.link_id`
const graphLinkHeadPointSQL = graphLinkHeadColumns + ` FROM memory_graph_links l` + graphLinkHeadJoin +
	` WHERE l.link_id=? AND l.head_revision_id=?` + graphLinkReadableSQL
const graphLinkHeadBatchSQL = graphLinkHeadColumns + ` FROM json_each(?) k
 CROSS JOIN memory_graph_links l ON l.link_id=k.value` + graphLinkHeadJoin + ` WHERE 1` + graphLinkReadableSQL

func (b *SQLiteBackend) recallLink(ctx context.Context, l MemoryLink) (MemoryLinkRevision, bool, error) {
	r, err := scanGraphLinkRevision(b.graphEditorDB(ctx).QueryRowContext(ctx, graphLinkHeadPointSQL, l.LinkID, l.HeadRevisionID))
	if errors.Is(err, sql.ErrNoRows) {
		return MemoryLinkRevision{}, false, nil
	}
	return r, err == nil, err
}

func (b *SQLiteBackend) graphLinkHeadBatch(ctx context.Context, ids []string) (map[string]MemoryLinkRevision, error) {
	out := make(map[string]MemoryLinkRevision, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	raw, _ := json.Marshal(ids)
	rows, err := b.graphEditorDB(ctx).QueryContext(ctx, graphLinkHeadBatchSQL, string(raw))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		r, err := scanGraphLinkRevision(rows)
		if err != nil {
			return nil, err
		}
		out[r.LinkID] = r
	}
	return out, rows.Err()
}

const graphInducedLinksSQL = `SELECT link_id,partition_key,kind,src_lineage_id,dst_lineage_id,producer,assertion_key,head_revision_id
 FROM json_each(?) k CROSS JOIN memory_graph_links ON src_lineage_id=k.value
 WHERE kind IN (SELECT value FROM json_each(?)) LIMIT ?`

const graphInducedMentionsSQL = `SELECT k.value FROM json_each(?) k WHERE EXISTS (
 SELECT 1 FROM memory_graph_mentions WHERE record_id=k.value AND head_assignment_id IS NOT NULL)`

func (b *SQLiteBackend) graphInducedCandidates(ctx context.Context, ids, versions []string, kinds []LinkKind, limit int) ([]MemoryLink, map[string]bool, error) {
	rawIDs, _ := json.Marshal(ids)
	rawKinds, _ := json.Marshal(kinds)
	rows, err := b.graphEditorDB(ctx).QueryContext(ctx, graphInducedLinksSQL, string(rawIDs), string(rawKinds), limit+1)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var links []MemoryLink
	for rows.Next() {
		l, err := scanGraphLink(rows)
		if err != nil {
			return nil, nil, err
		}
		links = append(links, l)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	if len(links) > limit {
		return nil, nil, ErrGraphResourceLimit
	}
	rawVersions, _ := json.Marshal(versions)
	mentions, err := b.graphEditorDB(ctx).QueryContext(ctx, graphInducedMentionsSQL, string(rawVersions))
	if err != nil {
		return nil, nil, err
	}
	defer mentions.Close()
	present := map[string]bool{}
	for mentions.Next() {
		var id string
		if err := mentions.Scan(&id); err != nil {
			return nil, nil, err
		}
		present[id] = true
	}
	return links, present, mentions.Err()
}
func (b *SQLiteBackend) recallMentions(ctx context.Context, by recallMentionSelector, id, after string, limit int) ([]recallMention, error) {
	const cols = `SELECT m.id,m.record_id,m.confidence,m.provenance_json,a.provenance_json,e.id,e.partition_key,e.provenance_json,m.label,a.revision_id,e.kind `
	const join = ` JOIN memory_graph_assignments a ON a.revision_id=m.head_assignment_id AND a.mention_id=m.id
  JOIN memory_graph_entities e ON e.id=a.entity_id
  JOIN memory_records r ON r.id=m.record_id AND r.partition_key=e.partition_key
  JOIN memory_lineages l ON l.head_record_id=r.id AND l.id=r.lineage_id
  WHERE l.retired_at IS NULL AND r.deleted_at IS NULL `
	var sqlText string
	args := []any{id, after, limit}
	switch by {
	case mentionByRecord:
		sqlText = cols + ` FROM memory_graph_mentions m ` + join + ` AND m.record_id=? AND m.id>? ORDER BY m.id LIMIT ?`
	case mentionByEntity:
		sqlText = cols + ` FROM memory_graph_aliases aliases JOIN memory_graph_mentions m ON m.id=aliases.mention_id ` + join +
			` AND aliases.entity_id=? AND aliases.mention_id>? AND a.entity_id=aliases.entity_id ORDER BY aliases.mention_id LIMIT ?`
	case mentionByLabel:
		entity, mention, _ := strings.Cut(after, "\x00")
		args = []any{id, entity, mention, limit}
		sqlText = cols + ` FROM memory_graph_aliases aliases JOIN memory_graph_mentions m ON m.id=aliases.mention_id ` + join +
			` AND aliases.normalized_label=? AND (aliases.entity_id,aliases.mention_id)>(?,?) AND a.entity_id=aliases.entity_id
   ORDER BY aliases.entity_id,aliases.mention_id LIMIT ?`
	case mentionByID:
		sqlText = cols + ` FROM memory_graph_mentions m ` + join + ` AND m.id=? AND m.id>? LIMIT ?`
	}
	rows, err := b.graphEditorDB(ctx).QueryContext(ctx, sqlText, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []recallMention
	for rows.Next() {
		var m recallMention
		var mp, ap, ep string
		if err := rows.Scan(&m.key, &m.record, &m.confidence, &mp, &ap, &m.entity, &m.partition, &ep, &m.label, &m.assignment, &m.entityKind); err != nil {
			return nil, err
		}
		m.mentionID = m.key
		if by == mentionByLabel {
			m.key = m.entity + "\x00" + m.key
		}
		for i, body := range []string{mp, ap, ep} {
			var p GraphProvenance
			if err := json.Unmarshal([]byte(body), &p); err != nil {
				return nil, err
			}
			if i == 0 {
				m.provenance = p
			}
			m.evidence = append(m.evidence, p.Evidence...)
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

type recallAdjacencyKey struct {
	id       string
	kind     LinkKind
	incoming bool
}
type jsonRecallIndex struct {
	versions    map[string][]string
	links       map[recallAdjacencyKey][]string
	hiddenLinks map[string]bool
	mentions    map[recallMentionSelector]map[string][]recallMention
}

func (s *jsonGraphSnapshot) buildRecallIndex() {
	x := jsonRecallIndex{hiddenLinks: make(map[string]bool), links: make(map[recallAdjacencyKey][]string), mentions: make(map[recallMentionSelector]map[string][]recallMention)}
	x.versions = make(map[string][]string)
	for id, r := range s.Records {
		x.versions[r.LineageID] = append(x.versions[r.LineageID], id)
	}
	for _, ids := range x.versions {
		slices.Sort(ids)
	}
	for _, e := range s.Evidence {
		if e.ObjectKind != "link" {
			continue
		}
		r := s.Records[e.RecordID]
		if !s.recordReadable(r) || r.DeletedAt != nil || s.Lineages[r.LineageID].RetiredAt != nil {
			x.hiddenLinks[s.LinkRevisions[e.RevisionID].LinkID] = true
		}
	}
	for id, l := range s.Links {
		for _, k := range []recallAdjacencyKey{{l.SrcLineageID, l.Kind, false}, {l.DstLineageID, l.Kind, true}} {
			x.links[k] = append(x.links[k], id)
		}
	}
	for _, ids := range x.links {
		slices.Sort(ids)
	}
	for _, selector := range []recallMentionSelector{mentionByRecord, mentionByEntity, mentionByLabel, mentionByID} {
		x.mentions[selector] = make(map[string][]recallMention)
	}
	for _, m := range s.Mentions {
		r := s.Records[m.RecordID]
		a := s.Assignments[m.HeadAssignmentID]
		e := s.Entities[a.EntityID]
		if e.ID == "" || r.PartitionKey != e.PartitionKey || s.Lineages[r.LineageID].HeadRecordID != r.ID || s.Lineages[r.LineageID].RetiredAt != nil || r.DeletedAt != nil {
			continue
		}
		row := recallMention{key: m.ID, mentionID: m.ID, record: r.ID, entity: e.ID, partition: e.PartitionKey, confidence: m.Confidence, label: m.Label, assignment: a.RevisionID, entityKind: e.Kind, provenance: m.Provenance}
		for _, p := range []GraphProvenance{m.Provenance, a.Provenance, e.Provenance} {
			row.evidence = append(row.evidence, p.Evidence...)
		}
		x.mentions[mentionByRecord][r.ID] = append(x.mentions[mentionByRecord][r.ID], row)
		x.mentions[mentionByEntity][e.ID] = append(x.mentions[mentionByEntity][e.ID], row)
		x.mentions[mentionByID][m.ID] = []recallMention{row}
		row.key = e.ID + "\x00" + m.ID
		x.mentions[mentionByLabel][m.NormalizedLabel] = append(x.mentions[mentionByLabel][m.NormalizedLabel], row)
	}
	for _, m := range x.mentions {
		for _, rows := range m {
			sort.Slice(rows, func(i, j int) bool { return rows[i].key < rows[j].key })
		}
	}
	s.recall = x
}
func (g *JSONGraph) recallLinks(ctx context.Context, id string, kind LinkKind, incoming bool, after string, limit int) ([]MemoryLink, error) {
	s := g.graphEditorSnapshot(ctx)
	if s == nil {
		return nil, os.ErrClosed
	}
	ids := s.recall.links[recallAdjacencyKey{id, kind, incoming}]
	i := sort.Search(len(ids), func(i int) bool { return ids[i] > after })
	out := make([]MemoryLink, 0, min(limit, len(ids)-i))
	for _, id := range ids[i:min(i+limit, len(ids))] {
		out = append(out, s.Links[id])
	}
	return out, ctx.Err()
}
func (g *JSONGraph) recallLink(ctx context.Context, l MemoryLink) (MemoryLinkRevision, bool, error) {
	s := g.graphEditorSnapshot(ctx)
	if s == nil {
		return MemoryLinkRevision{}, false, os.ErrClosed
	}
	r, ok := s.LinkRevisions[l.HeadRevisionID]
	return r, ok && s.Links[l.LinkID] == l && !s.denials[[2]string{"assertion", l.LinkID}] && !s.recall.hiddenLinks[l.LinkID], ctx.Err()
}
func (g *JSONGraph) recallMentions(ctx context.Context, by recallMentionSelector, id, after string, limit int) ([]recallMention, error) {
	s := g.graphEditorSnapshot(ctx)
	if s == nil {
		return nil, os.ErrClosed
	}
	rows := s.recall.mentions[by][id]
	i := sort.Search(len(rows), func(i int) bool { return rows[i].key > after })
	return rows[i:min(i+limit, len(rows))], ctx.Err()
}
func (g *JSONGraph) recallLexical(ctx context.Context, q MemoryQuery, search string, intent QueryIntent, now time.Time) ([]memoryRankedRecord, error) {
	s := g.current.Load()
	if s == nil {
		return nil, os.ErrClosed
	}
	q.Mode = "fast"
	access, _ := MemoryAccessFromContext(ctx)
	return s.lexicalRanks(ctx, q, search, intent, now, func(r MemoryRecord) bool { return access.ForHistory(false).Allows(ctx, r) })
}

func (g *JSONGraph) recallRecord(ctx context.Context, id string) (MemoryRecord, bool, error) {
	return g.GetMemoryRecord(ctx, id)
}
