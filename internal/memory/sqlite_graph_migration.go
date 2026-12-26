package memory

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

type GraphMigrationReport struct {
	Backup                string         `json:"backup"`
	Cases                 map[string]int `json:"cases"`
	QuarantinedRecords    map[string]int `json:"quarantined_records"`
	QuarantinedAssertions map[string]int `json:"quarantined_assertions"`
	BackfilledChunks      int            `json:"backfilled_chunks"`
}

type migrationReader interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func missingChunkRecords(ctx context.Context, q migrationReader, hasUnified bool) ([]MemoryRecord, error) {
	where := ""
	if hasUnified {
		where = "WHERE NOT EXISTS(SELECT 1 FROM memory_records WHERE memory_records.id=chunks.id)"
	}
	rows, err := q.QueryContext(ctx, `
		SELECT id, coalesce(session_id,''),coalesce(role,''),coalesce(topic,''),text,keywords,unix,
  coalesce(type,''),coalesce(goal_id,''),coalesce(task_id,''),coalesce(run_id,''),coalesce(episode_kind,''),
  coalesce(confidence,0.5),coalesce(source,''),coalesce(reviewed_at,0),coalesce(reviewed_by,''),coalesce(expires_at,0),
  coalesce(mem_status,''),coalesce(superseded_by,''),coalesce(invalidated_at,0),coalesce(invalidated_by,''),coalesce(invalidate_reason,''),
		origin_class, session_kind, external_tool_taint, network_taint, recalled_content
		FROM chunks
		`+where+`
		ORDER BY unix ASC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var records []MemoryRecord
	for rows.Next() {
		doc, err := scanChunkRow(rows)
		if err != nil {
			return nil, err
		}
		rec := MemoryRecordFromIndexed(doc)
		if doc.Unix <= 0 { // Do not invent a migration-time timestamp.
			rec.CreatedAt = time.Unix(doc.Unix, 0).UTC()
			rec.UpdatedAt, rec.ValidFrom = rec.CreatedAt, rec.CreatedAt
		}
		records = append(records, rec)
	}
	return records, rows.Err()
}

func newGraphMigrationReport() GraphMigrationReport {
	return GraphMigrationReport{Cases: map[string]int{}, QuarantinedRecords: map[string]int{}, QuarantinedAssertions: map[string]int{}}
}

type migrationRecord struct {
	MemoryRecord
	legacy, chunk, chunkHidden bool
	provenanceUnbound          bool
}

type legacyAssertion struct {
	src, dst string // newer/derived -> replaced/source
	class    GraphSourceClass
	origins  uint8
}

const (
	legacyForward uint8 = 1 << iota
	legacyBackward
	legacyReflection
	legacyPromotion
)

func (a legacyAssertion) kind() LinkKind {
	if a.class == GraphSourceLegacy {
		return LinkSupersedes
	}
	return LinkDerivedFrom
}

func (a legacyAssertion) origin() string {
	switch a.origins {
	case legacyForward:
		return "supersedes"
	case legacyBackward:
		return "superseded_by"
	case legacyForward | legacyBackward:
		return "reciprocal"
	case legacyReflection:
		return "reflection_source_ids"
	default:
		return "promoted_to"
	}
}

func sqliteGraphVersion(ctx context.Context, q migrationReader) (int, error) {
	var exists bool
	if err := q.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='schema_version')").Scan(&exists); err != nil || !exists {
		return 0, err
	}
	var version int
	err := q.QueryRowContext(ctx, "SELECT COALESCE(MAX(version),0) FROM schema_version").Scan(&version)
	return version, err
}

func loadGraphMigrationReport(ctx context.Context, q migrationReader) (GraphMigrationReport, error) {
	var r GraphMigrationReport
	var raw []byte
	err := q.QueryRowContext(ctx, "SELECT report_json FROM memory_graph_migration WHERE version=?", sqliteSchemaVersion).Scan(&raw)
	if err == nil {
		err = json.Unmarshal(raw, &r)
	}
	return r, err
}

// Scan only migration inputs, including the raw v1 pin rather than the
// canonical reader's lineage-derived pin. A pre-MG1.2 database has no graph columns.
func readMigrationRecords(ctx context.Context, q migrationReader) (map[string]*migrationRecord, error) {
	out := map[string]*migrationRecord{}
	var exists, graph bool
	if err := q.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='memory_records'), EXISTS(SELECT 1 FROM pragma_table_info('memory_records') WHERE name='partition_key')").Scan(&exists, &graph); err != nil || !exists {
		return out, err
	}
	columns := "'',''"
	if graph {
		columns = "lineage_id,partition_key"
	}
	rows, err := q.QueryContext(ctx, `SELECT id,scope,COALESCE(source_session_id,''),COALESCE(source_kind,''),
 COALESCE(source_nostr_event_id,''),COALESCE(keywords,'[]'),COALESCE(supersedes,'[]'),COALESCE(superseded_by,''),
 COALESCE(metadata,'{}'),pinned,created_at,updated_at,deleted_at,external_tool_taint,network_taint,`+columns+` FROM memory_records`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		r := &migrationRecord{}
		var kw, refs, meta string
		var created, updated int64
		var deleted sql.NullInt64
		if err := rows.Scan(&r.ID, &r.Scope, &r.Source.SessionID, &r.Source.Kind, &r.Source.NostrEventID, &kw, &refs, &r.SupersededBy, &meta, &r.Pinned, &created, &updated, &deleted, &r.Taint.ExternalTool, &r.Taint.Network, &r.LineageID, &r.PartitionKey); err != nil {
			return nil, err
		}
		for _, field := range []struct {
			raw string
			dst any
		}{{kw, &r.Keywords}, {refs, &r.Supersedes}, {meta, &r.Metadata}} {
			if field.raw != "" {
				if err := json.Unmarshal([]byte(field.raw), field.dst); err != nil {
					return nil, fmt.Errorf("invalid legacy record JSON: %w", err)
				}
			}
		}
		r.CreatedAt, r.UpdatedAt = time.Unix(created, 0).UTC(), time.Unix(updated, 0).UTC()
		if deleted.Valid {
			t := time.Unix(deleted.Int64, 0).UTC()
			r.DeletedAt = &t
		}
		r.legacy = r.LineageID == "" && r.PartitionKey == ""
		out[r.ID] = r
	}
	return out, rows.Err()
}

func migrationReflectionIDs(v any) []string {
	switch ids := v.(type) {
	case []string:
		return slices.Clone(ids)
	case []any:
		var out []string
		for _, value := range ids {
			if id, ok := value.(string); ok {
				out = append(out, id)
			}
		}
		return out
	}
	return nil
}

func readMigrationInputs(ctx context.Context, q migrationReader, report *GraphMigrationReport) (map[string]*migrationRecord, bool, error) {
	records, err := readMigrationRecords(ctx, q)
	if err != nil {
		return nil, false, err
	}
	// True v1 stores may predate unified records altogether.
	var chunks, unified, tracking bool
	if err := q.QueryRowContext(ctx, `SELECT
 EXISTS(SELECT 1 FROM sqlite_master WHERE name='chunks' AND type='table'),
 EXISTS(SELECT 1 FROM sqlite_master WHERE name='memory_records' AND type='table'),
 EXISTS(SELECT 1 FROM sqlite_master WHERE name='recall_tracking' AND type='table')`).Scan(&chunks, &unified, &tracking); err != nil {
		return nil, false, err
	}
	if chunks {
		missing, err := missingChunkRecords(ctx, q, unified)
		if err != nil {
			return nil, false, err
		}
		for _, r := range missing {
			records[r.ID] = &migrationRecord{MemoryRecord: r, legacy: true, chunk: true}
		}
		report.BackfilledChunks = len(missing)
		rows, err := q.QueryContext(ctx, `SELECT id FROM chunks WHERE mem_status IN ('superseded','contradicted') OR invalidated_at>0`)
		if err != nil {
			return nil, false, err
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return nil, false, err
			}
			if r := records[id]; r != nil {
				r.chunkHidden = true
			}
		}
		if err := rows.Err(); err != nil {
			return nil, false, err
		}
	}

	return records, tracking, nil
}

func legacyGraphInputs(ctx context.Context, q migrationReader, bindings LegacyWriteBindings, resolveWorkspace func(LegacyWorkspaceBinding) (string, error), report *GraphMigrationReport) (map[string]*migrationRecord, []legacyAssertion, error) {
	records, tracking, err := readMigrationInputs(ctx, q, report)
	if err != nil {
		return nil, nil, err
	}

	type assertionKey struct {
		src, dst string
		class    GraphSourceClass
	}
	assertions := map[assertionKey]uint8{}
	add := func(src, dst string, class GraphSourceClass, origin uint8) {
		src, dst = strings.TrimSpace(src), strings.TrimSpace(dst)
		if src == "" || dst == "" {
			return
		}
		if (records[src] == nil || !records[src].legacy) && (records[dst] == nil || !records[dst].legacy) {
			return
		}
		assertions[assertionKey{src, dst, class}] |= origin
	}
	for _, id := range slices.Sorted(maps.Keys(records)) {
		r := records[id]
		if r.legacy {
			bindLegacyGraphRecord(r, bindings, resolveWorkspace, report)
		}
		for _, old := range r.Supersedes {
			add(r.ID, old, GraphSourceLegacy, legacyForward)
		}
		add(r.SupersededBy, r.ID, GraphSourceLegacy, legacyBackward)
		for _, source := range migrationReflectionIDs(r.Metadata["reflection_source_ids"]) {
			add(r.ID, source, GraphSourceReflection, legacyReflection)
		}
	}
	if tracking {
		rows, err := q.QueryContext(ctx, `SELECT memory_id,promoted_to,promoted_at FROM recall_tracking WHERE COALESCE(promoted_to,'')<>''`)
		if err != nil {
			return nil, nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var source, result string
			var at sql.NullInt64
			if err := rows.Scan(&source, &result, &at); err != nil {
				return nil, nil, err
			}
			// Individual promotion stored a topic in the same column. An
			// ID collision alone proves nothing: summarized promotion
			// created its result with this producer and timestamp.
			target := records[result]
			if target == nil || target.Source.Kind != "promotion" || !at.Valid || target.CreatedAt.Unix() != at.Int64 {
				if r := records[source]; r != nil && r.legacy {
					report.Cases["unresolved_promotion"]++
				}
				continue
			}
			add(result, source, GraphSourcePromotion, legacyPromotion)
		}
		if err := rows.Err(); err != nil {
			return nil, nil, err
		}
	}
	list := make([]legacyAssertion, 0, len(assertions))
	for a, bits := range assertions {
		list = append(list, legacyAssertion{a.src, a.dst, a.class, bits})
	}
	slices.SortFunc(list, func(a, b legacyAssertion) int {
		if n := strings.Compare(a.src, b.src); n != 0 {
			return n
		}
		if n := strings.Compare(a.dst, b.dst); n != 0 {
			return n
		}
		return strings.Compare(string(a.class), string(b.class))
	})
	return records, list, nil
}

func bindLegacyGraphRecord(r *migrationRecord, bindings LegacyWriteBindings, resolveWorkspace func(LegacyWorkspaceBinding) (string, error), report *GraphMigrationReport) {
	var scope, key, session, why string
	// Legacy relay data did not arrive through a trusted local write context.
	if r.provenanceUnbound || r.Source.Kind == MemorySourceKindNostr && r.Source.NostrEventID != "" {
		why = "legacy_sync_unbound"
	} else {
		scope, key, session, why = bindings.resolveLegacy(r.MemoryRecord, resolveWorkspace)
	}
	if why != "" {
		r.PartitionKey = QuarantinePartitionKey
		if r.Metadata == nil {
			r.Metadata = map[string]any{}
		}
		r.Metadata["quarantine_reason"] = why
		report.QuarantinedRecords[why]++
	} else {
		r.Scope, r.PartitionKey = scope, key
		r.Keywords = bindings.canonicalMigrationKeywords(r.MemoryRecord)
		if session != "" {
			r.Source.SessionID = session
		}
		delete(r.Metadata, "quarantine_reason")
	}
}

type migrationLineage struct{ root, head *migrationRecord }

// A connected component joins only if every assertion in it is reciprocal
// and together they form one simple chain inside a trusted partition. Use
// iterative walks so arbitrary legacy cycles/depth do not recurse.
func migrationLineages(records map[string]*migrationRecord, claims []legacyAssertion, report *GraphMigrationReport) []migrationLineage {
	neighbors := map[string][]string{}
	older, newer := map[string][]string{}, map[string][]string{}
	dangling, nonreciprocal := map[string]bool{}, map[string]bool{}
	for _, a := range claims {
		if a.class != GraphSourceLegacy {
			continue
		}
		if records[a.src] == nil || records[a.dst] == nil {
			dangling[a.src], dangling[a.dst] = true, true
			continue
		}
		neighbors[a.src] = append(neighbors[a.src], a.dst)
		neighbors[a.dst] = append(neighbors[a.dst], a.src)
		older[a.src] = append(older[a.src], a.dst)
		newer[a.dst] = append(newer[a.dst], a.src)
		if a.origins != (legacyForward | legacyBackward) {
			nonreciprocal[a.src] = true
		}
	}
	var lineages []migrationLineage
	assign := func(root, head *migrationRecord, ids []string) {
		id := StableMemoryRecordID("legacy-memory-lineage", root.ID)
		for _, version := range ids {
			records[version].LineageID = id
		}
		lineages = append(lineages, migrationLineage{root, head})
	}
	seen := map[string]bool{}
	for _, id := range slices.Sorted(maps.Keys(records)) {
		start := records[id]
		if !start.legacy || seen[id] {
			continue
		}
		seen[id] = true
		component := []string{id}
		for i := 0; i < len(component); i++ {
			for _, next := range neighbors[component[i]] {
				if !seen[next] {
					seen[next] = true
					component = append(component, next)
				}
			}
		}
		roots := []string{}
		head := ""
		branched, missing, ambiguous, unbound, cross, canonical := false, false, false, false, false, false
		degree := make(map[string]int, len(component))
		for _, v := range component {
			r := records[v]
			degree[v] = len(older[v])
			if len(older[v]) == 0 {
				roots = append(roots, v)
			}
			if len(newer[v]) == 0 {
				head = v
			}
			branched = branched || len(older[v]) > 1 || len(newer[v]) > 1
			missing = missing || dangling[v]
			ambiguous = ambiguous || nonreciprocal[v]
			unbound = unbound || r.PartitionKey == QuarantinePartitionKey
			cross = cross || r.PartitionKey != start.PartitionKey
			canonical = canonical || !r.legacy
		}
		queue := slices.Clone(roots)
		for i := 0; i < len(queue); i++ {
			for _, next := range newer[queue[i]] {
				degree[next]--
				if degree[next] == 0 {
					queue = append(queue, next)
				}
			}
		}
		cyclic := len(queue) != len(component)
		for name, hit := range map[string]bool{"dangling": missing, "branched": branched, "cyclic": cyclic, "ambiguous": ambiguous, "unbound": unbound, "cross_partition": cross, "existing_lineage": canonical} {
			if hit {
				report.Cases[name]++
			}
		}
		if !branched && !missing && !cyclic && !ambiguous && !unbound && !cross && !canonical && len(roots) == 1 {
			if len(component) > 1 {
				report.Cases["reciprocal"]++
			}
			assign(records[roots[0]], records[head], component)
		} else {
			for _, v := range component {
				if r := records[v]; r.legacy {
					assign(r, r, []string{v})
				}
			}
		}
	}
	return lineages
}

func legacyAssertionReason(a legacyAssertion, records map[string]*migrationRecord) string {
	src, dst := records[a.src], records[a.dst]
	switch {
	case src == nil || dst == nil:
		return "dangling"
	case src.PartitionKey != dst.PartitionKey:
		return "cross_partition"
	case src.PartitionKey == QuarantinePartitionKey:
		return "unbound"
	case src.ID == dst.ID || (a.class != GraphSourceLegacy && src.LineageID == dst.LineageID):
		return "self_link"
	}
	return ""
}

func stripQuarantinedLegacyAssertion(a legacyAssertion, records map[string]*migrationRecord) {
	if dst := records[a.dst]; a.class == GraphSourceLegacy && dst != nil && dst.legacy && strings.TrimSpace(dst.SupersededBy) == a.src {
		dst.SupersededBy = ""
	}
	if src := records[a.src]; src != nil && src.legacy {
		switch a.class {
		case GraphSourceLegacy:
			src.Supersedes = slices.DeleteFunc(src.Supersedes, func(id string) bool { return strings.TrimSpace(id) == a.dst })
		case GraphSourceReflection:
			refs := migrationReflectionIDs(src.Metadata["reflection_source_ids"])
			src.Metadata["reflection_source_ids"] = slices.DeleteFunc(refs, func(id string) bool { return strings.TrimSpace(id) == a.dst })
		}
	}
}

func saveLegacyAssertion(ctx context.Context, tx *sql.Tx, a legacyAssertion, records map[string]*migrationRecord, reason string) error {
	id := StableMemoryRecordID("legacy-assertion", string(a.class), a.src, a.dst)
	kind := a.kind()
	evidence := []GraphEvidence{{a.src, EvidenceSource}, {a.dst, EvidenceTarget}}
	if reason != "" {
		_, err := tx.ExecContext(ctx, `INSERT INTO memory_legacy_assertion_quarantine(id,kind,src_record_id,dst_record_id,origin,evidence_json,reason)
  VALUES(?,?,?,?,?,?,?)`, id, kind, a.src, a.dst, a.origin(), recordJSON(evidence), reason)
		return err
	}
	// Historical evidence can name a deleted/expired version. The normal live
	// mutation executor intentionally refuses such evidence. Keep the exact
	// version here; the ordinary visibility gate still applies at read time.
	src, dst := records[a.src], records[a.dst]
	revision := StableMemoryRecordID("legacy-assertion-revision", id)
	const actor = "system:legacy-migration"
	p := GraphProvenance{SourceClass: a.class, ActorID: actor, AssertionKey: id, Evidence: evidence}
	for _, stmt := range []struct {
		query string
		args  []any
	}{
		{`INSERT INTO memory_graph_links(link_id,partition_key,kind,src_lineage_id,dst_lineage_id,producer,assertion_key,head_revision_id) VALUES(?,?,?,?,?,?,?,?)`, []any{id, src.PartitionKey, kind, src.LineageID, dst.LineageID, actor, id, revision}},
		{`INSERT INTO memory_graph_link_revisions(revision_id,link_id,state,confidence,created_at,provenance_json,taint) VALUES(?,?,'active',1,?,?,?)`, []any{revision, id, src.CreatedAt.UnixMilli(), recordJSON(p), taintBits(src.Taint) | taintBits(dst.Taint)}},
		{`INSERT INTO memory_graph_evidence(object_kind,revision_id,record_id,role) VALUES('link',?,?,'source'),('link',?,?,'target')`, []any{revision, a.src, revision, a.dst}},
	} {
		if _, err := tx.ExecContext(ctx, stmt.query, stmt.args...); err != nil {
			return err
		}
	}
	return nil
}

type graphConsistency struct {
	DanglingHeads       int `json:"dangling_heads"`
	MissingVersions     int `json:"evidence_without_versions"`
	CrossPartitionLinks int `json:"cross_partition_links"`
	UnboundVersions     int `json:"unbound_versions"`
	DanglingLinks       int `json:"dangling_links"`
}

func checkGraphConsistency(ctx context.Context, q migrationReader) (graphConsistency, error) {
	var c graphConsistency
	err := q.QueryRowContext(ctx, `SELECT
 (SELECT COUNT(*) FROM memory_lineages l LEFT JOIN memory_records r ON r.id=l.head_record_id
 WHERE (l.head_record_id IS NULL AND l.retired_at IS NULL) OR (l.head_record_id IS NOT NULL AND (r.id IS NULL OR r.lineage_id<>l.id OR r.partition_key<>l.partition_key))),
 (SELECT COUNT(*) FROM memory_graph_evidence e LEFT JOIN memory_records r ON r.id=e.record_id WHERE r.id IS NULL),
 (SELECT COUNT(*) FROM memory_graph_links g
 JOIN memory_lineages src ON src.id=g.src_lineage_id JOIN memory_lineages dst ON dst.id=g.dst_lineage_id
 WHERE src.partition_key<>g.partition_key OR dst.partition_key<>g.partition_key OR g.partition_key=?1
 OR EXISTS (SELECT 1 FROM memory_graph_link_revisions rev JOIN memory_graph_evidence e ON e.object_kind='link' AND e.revision_id=rev.revision_id
 JOIN memory_records r ON r.id=e.record_id WHERE rev.link_id=g.link_id AND r.partition_key<>g.partition_key)),
 (SELECT COUNT(*) FROM memory_records r LEFT JOIN memory_lineages l ON l.id=r.lineage_id
 WHERE r.partition_key='' OR l.id IS NULL OR l.partition_key<>r.partition_key),
 (SELECT COUNT(*) FROM memory_graph_links g LEFT JOIN memory_lineages src ON src.id=g.src_lineage_id
 LEFT JOIN memory_lineages dst ON dst.id=g.dst_lineage_id
 LEFT JOIN memory_graph_link_revisions rev ON rev.revision_id=g.head_revision_id AND rev.link_id=g.link_id
 WHERE src.id IS NULL OR dst.id IS NULL OR rev.revision_id IS NULL)`, QuarantinePartitionKey).Scan(
		&c.DanglingHeads, &c.MissingVersions, &c.CrossPartitionLinks, &c.UnboundVersions, &c.DanglingLinks)
	return c, err
}

func (b *SQLiteBackend) previewGraphUpgrade(ctx context.Context) (GraphMigrationReport, error) {
	report := newGraphMigrationReport()
	report.Backup = "pending"
	if !b.recovery.BackupEnabled {
		report.Backup = "disabled"
	}
	bindings := b.migrationBindings(ctx)
	records, claims, err := legacyGraphInputs(ctx, b.db, bindings, bindings.workspaceResolver(false), &report)
	if err != nil {
		return report, err
	}
	migrationLineages(records, claims, &report)
	for _, a := range claims {
		if why := legacyAssertionReason(a, records); why != "" {
			report.QuarantinedAssertions[why]++
		}
	}
	return report, nil
}

func (b *SQLiteBackend) migrationBindings(ctx context.Context) LegacyWriteBindings {
	if bindings, ok := ctx.Value(legacyWriteBindingsKey{}).(LegacyWriteBindings); ok {
		return bindings
	}
	return b.recovery.LegacyWriteBindings
}

func (b *SQLiteBackend) backupBeforeGraphUpgrade(ctx context.Context) (string, error) {
	if !b.recovery.BackupEnabled {
		return "disabled", nil
	}
	if err := os.MkdirAll(b.recovery.BackupDir, 0700); err != nil {
		return "", err
	}
	// A dedicated snapshot, not the weekly backup: the latter may predate
	// writes made this week or point at a v2 database after a restore.
	f, err := os.CreateTemp(b.recovery.BackupDir, "memory-pre-v2-*.sqlite")
	if err != nil {
		return "", err
	}
	path := f.Name()
	if err := f.Close(); err != nil {
		_ = os.Remove(path)
		return "", err
	}
	abs, err := filepath.Abs(path)
	if err == nil {
		// VACUUM INTO reads a consistent SQLite snapshot, including committed WAL.
		_, err = b.db.ExecContext(ctx, `VACUUM INTO `+sqliteQuoteLiteral(abs))
	}
	if err == nil {
		// SQLite does not guarantee a durable VACUUM INTO output on return.
		f, err = os.OpenFile(path, os.O_RDWR, 0)
		if err == nil {
			err = f.Sync()
			if closeErr := f.Close(); err == nil {
				err = closeErr
			}
		}
	}
	if err != nil {
		_ = os.Remove(path)
		return "", fmt.Errorf("pre-v2 memory backup: %w", err)
	}
	return path, nil
}

// Prepare only provably eligible workspace slots before taking a SQLite
// mutation lock. The upgrade re-reads every row inside its transaction;
// the resolver used there is a lookup, never a filesystem operation.
func (b *SQLiteBackend) stageMigrationWorkspaces(ctx context.Context, bindings LegacyWriteBindings, report *GraphMigrationReport) (LegacyWriteBindings, error) {
	if bindings.WorkspaceIDs == nil || len(bindings.Workspaces) == 0 {
		return bindings, nil
	}
	records, _, err := readMigrationInputs(ctx, b.db, report)
	if err != nil {
		return bindings, err
	}
	resolved := map[string]string{}
	mint := bindings.workspaceResolver(true)
	resolve := func(match LegacyWorkspaceBinding) (string, error) {
		slot := match.Workspace.AgentID
		if id, ok := resolved[slot]; ok {
			return id, nil
		}
		id, err := mint(match)
		resolved[slot] = id
		return id, err
	}
	for _, r := range records {
		if r.legacy && !(r.Source.Kind == MemorySourceKindNostr && r.Source.NostrEventID != "") {
			bindings.resolveLegacy(r.MemoryRecord, resolve)
		}
	}
	bindings.Workspaces = slices.Clone(bindings.Workspaces)
	for i, slot := range bindings.Workspaces {
		if slot.ID == "" {
			bindings.Workspaces[i].ID = resolved[slot.Workspace.AgentID]
		}
	}
	bindings.WorkspaceIDs = nil
	return bindings, nil
}

// A standalone command must not permanently classify a daemon's v1 records
// with an empty config. An explicitly supplied empty snapshot is different:
// the daemon has supplied the ownership state it actually knows.
func requireLegacyMigrationBindings(ctx context.Context, q migrationReader, opts SQLiteRecoveryOptions) error {
	if _, supplied := ctx.Value(legacyWriteBindingsKey{}).(LegacyWriteBindings); supplied || opts.LegacyWriteBindingsSet {
		return nil
	}
	for _, name := range []string{"memory_records", "chunks"} {
		var exists bool
		if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name=?)`, name).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			continue
		}
		var populated bool
		if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM `+name+`)`).Scan(&populated); err != nil {
			return err
		}
		if populated {
			return fmt.Errorf("populated legacy memory migration requires trusted daemon bindings; start metiqd to upgrade")
		}
	}
	return nil
}

// upgradeSQLiteGraph is shared by open and apply. Its caller provides additive
// v1 + graph schema. The v1 snapshot is taken under the writer gate and the
// graph data, migration receipt and version marker commit together.
func (b *SQLiteBackend) upgradeSQLiteGraph(ctx context.Context) (GraphMigrationReport, error) {
	report := newGraphMigrationReport()
	version, err := sqliteGraphVersion(ctx, b.db)
	if err != nil {
		return report, err
	}
	if version > sqliteSchemaVersion {
		return report, fmt.Errorf("unsupported memory schema version %d", version)
	}
	if version == sqliteSchemaVersion {
		return loadGraphMigrationReport(ctx, b.db)
	}
	if err := requireLegacyMigrationBindings(ctx, b.db, b.recovery); err != nil {
		return report, err
	}
	bindings, err := b.stageMigrationWorkspaces(ctx, b.migrationBindings(ctx), &report)
	if err != nil {
		return report, err
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	report.Backup, err = b.backupBeforeGraphUpgrade(ctx)
	if err != nil {
		return report, err
	}

	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		return report, err
	}
	defer tx.Rollback()
	version, err = sqliteGraphVersion(ctx, tx)
	if err != nil {
		return report, err
	}
	if version > sqliteSchemaVersion {
		return report, fmt.Errorf("unsupported memory schema version %d", version)
	}
	if version == sqliteSchemaVersion {
		return loadGraphMigrationReport(ctx, tx)
	}
	records, claims, err := legacyGraphInputs(ctx, tx, bindings, bindings.workspaceResolver(false), &report)
	if err != nil {
		return report, err
	}
	lineages := migrationLineages(records, claims, &report)
	for _, l := range lineages {
		var retired, at, actor any
		if l.head.DeletedAt != nil {
			retired = l.head.DeletedAt.UnixMilli()
		} else if l.head.SupersededBy != "" || l.head.chunkHidden {
			retired = l.head.UpdatedAt.UnixMilli()
		}
		if l.head.Pinned {
			at, actor = l.head.UpdatedAt.UnixMilli(), "system:legacy-migration"
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO memory_lineages(id,partition_key,head_record_id,pinned,pinned_at,pinned_by,created_at,retired_at)
  VALUES(?,?,?,?,?,?,?,?)`, l.root.LineageID, l.root.PartitionKey, l.head.ID, l.head.Pinned, at, actor, l.root.CreatedAt.UnixMilli(), retired); err != nil {
			return report, err
		}
	}
	// Store quarantined assertion data only in its private table. Filter the
	// forward compatibility lists so an otherwise recallable version cannot
	// carry cross-partition evidence into its recall/debug or v1 sync payload.
	for _, a := range claims {
		why := legacyAssertionReason(a, records)
		if why == "" {
			continue
		}
		stripQuarantinedLegacyAssertion(a, records)
	}
	for _, id := range slices.Sorted(maps.Keys(records)) {
		r := records[id]
		if !r.legacy {
			continue
		}
		if r.chunk {
			changed, err := b.writeMemoryRecordWithExecutor(tx, r.MemoryRecord)
			if err != nil {
				return report, err
			}
			if !changed {
				return report, ErrSessionForgotten
			}
		} else if err := graphOneRow(tx.ExecContext(ctx, `UPDATE memory_records SET scope=?,partition_key=?,lineage_id=?,source_session_id=?,keywords=?,metadata=?,supersedes=?,superseded_by=? WHERE id=? AND partition_key='' AND lineage_id=''`,
			r.Scope, r.PartitionKey, r.LineageID, r.Source.SessionID, recordJSON(r.Keywords), recordJSON(r.Metadata), recordJSON(r.Supersedes), r.SupersededBy, id)); err != nil {
			return report, err
		}
		if r.PartitionKey != QuarantinePartitionKey {
			if _, err := tx.ExecContext(ctx, `UPDATE chunks SET session_id=?,keywords=?,superseded_by=?,
				mem_status=CASE WHEN EXISTS(SELECT 1 FROM memory_lineages WHERE id=? AND head_record_id=chunks.id AND retired_at IS NOT NULL) THEN 'superseded' ELSE mem_status END,
				invalidated_at=COALESCE(?,invalidated_at) WHERE id=?`,
				r.Source.SessionID, recordJSON(r.Keywords), r.SupersededBy, r.LineageID, nullableUnix(r.DeletedAt), id); err != nil {
				return report, err
			}
		}
	}
	for _, a := range claims {
		why := legacyAssertionReason(a, records)
		if why != "" {
			report.QuarantinedAssertions[why]++
		}
		if err := saveLegacyAssertion(ctx, tx, a, records, why); err != nil {
			return report, err
		}
	}
	if _, err := tx.ExecContext(ctx, `DROP VIEW IF EXISTS memory_recall_chunks;`+memoryRecallChunksView); err != nil {
		return report, err
	}

	c, err := checkGraphConsistency(ctx, tx)
	if err != nil {
		return report, err
	}
	if c != (graphConsistency{}) {
		return report, fmt.Errorf("memory graph consistency check failed: %+v", c)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO memory_graph_migration(version,report_json) VALUES(?,?)`, sqliteSchemaVersion, recordJSON(report)); err != nil {
		return report, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM schema_version`); err != nil {
		return report, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO schema_version(version) VALUES(?)`, sqliteSchemaVersion); err != nil {
		return report, err
	}
	if err := tx.Commit(); err != nil {
		return report, err
	}
	b.clearCacheLocked()
	b.maintenanceWakeup.Notify()
	return report, nil
}

// MemoryGraphDiagnostics describes SQLite graph integrity without object IDs
// or content and without running repair or writing health telemetry.
type MemoryGraphDiagnostics struct {
	Consistency           graphConsistency `json:"consistency"`
	QuarantinedRecords    map[string]int   `json:"quarantined_records_by_reason"`
	QuarantinedAssertions map[string]int   `json:"quarantined_assertions_by_reason"`
}

func InspectMemoryGraph(ctx context.Context, store Store) (*MemoryGraphDiagnostics, error) {
	var source any = store
	if hybrid, ok := store.(*HybridIndex); ok {
		source = hybrid.backend
	}
	db, ok := source.(interface {
		inspectMemoryGraph(context.Context) (*MemoryGraphDiagnostics, error)
	})
	if !ok {
		return nil, nil
	}
	return db.inspectMemoryGraph(ctx)
}

func (b *SQLiteBackend) inspectMemoryGraph(ctx context.Context) (*MemoryGraphDiagnostics, error) {
	c, err := checkGraphConsistency(ctx, b.db)
	if err != nil {
		return nil, err
	}
	reasons := map[string]int{}
	rows, err := b.db.QueryContext(ctx, `SELECT reason,COUNT(*) FROM memory_legacy_assertion_quarantine GROUP BY reason`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var reason string
		var n int
		if err := rows.Scan(&reason, &n); err != nil {
			return nil, err
		}
		reasons[reason] = n
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return &MemoryGraphDiagnostics{c, b.quarantineReasons(), reasons}, nil
}
