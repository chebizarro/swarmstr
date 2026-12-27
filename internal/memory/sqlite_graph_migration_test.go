package memory

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"metiq/internal/workspace"
)

const legacyOwner = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func migrationFixture(t *testing.T, graphSchema bool) *SQLiteBackend {
	t.Helper()
	path := filepath.Join(t.TempDir(), "memory.sqlite")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	b := &SQLiteBackend{db: db, path: path, recovery: normalizeSQLiteRecoveryOptions(path, SQLiteRecoveryOptions{BackupEnabledSet: true})}
	migrationExec(t, b, `PRAGMA journal_mode=WAL`)
	migrationExec(t, b, `PRAGMA wal_autocheckpoint=0`)
	if err := b.initSchema(); err != nil {
		t.Fatal(err)
	}
	if err := b.ensureUnifiedSchema(); err != nil {
		t.Fatal(err)
	}
	if graphSchema {
		if err := b.ensureGraphSchema(context.Background()); err != nil {
			t.Fatal(err)
		}
		if err := b.initForgetSchema(); err != nil {
			t.Fatal(err)
		}
	}
	migrationExec(t, b, `INSERT INTO schema_version VALUES(1)`)
	return b
}
func migrationExec(t *testing.T, b *SQLiteBackend, stmt string, args ...any) {
	t.Helper()
	if _, err := b.db.Exec(stmt, args...); err != nil {
		t.Fatal(err)
	}
}
func legacyVersion(t *testing.T, b *SQLiteBackend, id, back string, forward []string, pin bool, keywords ...string) {
	t.Helper()
	migrationExec(t, b, `INSERT INTO memory_records(id,type,scope,subject,text,keywords,created_at,updated_at,supersedes,superseded_by,pinned,metadata,origin_class)
 VALUES(?,'fact','user','legacy',?,?,10,11,?,?,?,'{}','owner')`, id, "legacy content "+id, recordJSON(keywords), recordJSON(forward), back, pin)
}

func TestGraphMigrationStartupWALAndRepeatability(t *testing.T) {
	ctx := context.Background()
	old := migrationFixture(t, false)
	tags := []string{"memory_scope:user", "memory_agent:main"}
	legacyVersion(t, old, "Old", "Head", nil, false, tags...)
	legacyVersion(t, old, "Head", "", []string{"Old"}, true, tags...)
	legacyVersion(t, old, "Dangling", "Missing", nil, false, tags...)
	legacyVersion(t, old, "Branch", "ForkA", nil, false, tags...)
	legacyVersion(t, old, "ForkA", "", []string{"Branch"}, false, tags...)
	legacyVersion(t, old, "ForkB", "", []string{"Branch"}, false, tags...)
	legacyVersion(t, old, "CycleA", "CycleB", []string{"CycleB"}, false, tags...)
	legacyVersion(t, old, "CycleB", "CycleA", []string{"CycleA"}, false, tags...)
	legacyVersion(t, old, "Cross", "", []string{"NoBinding"}, false, tags...)
	legacyVersion(t, old, "NoBinding", "Cross", nil, false)
	legacyVersion(t, old, "CrossPredecessor", "UnboundSuccessor", nil, true, tags...)
	legacyVersion(t, old, "UnboundSuccessor", "", []string{"CrossPredecessor"}, false)
	migrationExec(t, old, `INSERT INTO chunks(id,text,keywords,unix,origin_class,superseded_by) VALUES('CrossPredecessor','retired night memory',?,15,'owner','UnboundSuccessor')`, recordJSON(tags))

	legacyVersion(t, old, "Promoted", "", nil, false, tags...)
	legacyVersion(t, old, "Reflected", "", nil, false, tags...)
	migrationExec(t, old, `UPDATE memory_records SET metadata='{"reflection_source_ids":["Old","NoBinding"]}' WHERE id='Reflected'`)
	migrationExec(t, old, `UPDATE memory_records SET source_kind='promotion' WHERE id='Promoted'`)
	migrationExec(t, old, `INSERT INTO recall_tracking(memory_id,promoted_to,promoted_at) VALUES('ForkA','Promoted',10),('ForkB','Head',10)`)
	migrationExec(t, old, `INSERT INTO chunks(id,text,keywords,unix,origin_class) VALUES('Ordinary','ordinary sunrise memory',?,15,'owner')`, recordJSON(tags))
	if info, err := os.Stat(old.path + "-wal"); err != nil || info.Size() == 0 {
		t.Fatalf("fixture lacks uncheckpointed WAL: %v %v", info, err)
	}
	options := SQLiteRecoveryOptions{LegacyWriteBindingsSet: true, LegacyWriteBindings: LegacyWriteBindings{AgentIDs: []string{"main"}, SoleResidentPubKey: legacyOwner}}
	b, err := OpenSQLiteBackendWithRecoveryOptions(old.path, options)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { b.Close() })
	r, err := loadGraphMigrationReport(ctx, b.db)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(r.Cases, map[string]int{"reciprocal": 1, "dangling": 1, "branched": 1, "cyclic": 1, "ambiguous": 1, "unbound": 2, "cross_partition": 2, "unresolved_promotion": 1}) {
		t.Fatalf("unexpected migration cases: %+v", r)
	}
	if r.QuarantinedRecords["scope_unbound"] != 2 || r.QuarantinedAssertions["cross_partition"] != 3 || r.QuarantinedAssertions["dangling"] != 1 || r.BackfilledChunks != 1 {
		t.Fatalf("unexpected migration report: %+v", r)
	}
	// Open the snapshot with raw SQLite: the regular opener would upgrade it.
	backup, err := sql.Open("sqlite", r.Backup)
	if err != nil {
		t.Fatal(err)
	}
	defer backup.Close()
	var version, count int
	if err := backup.QueryRow(`SELECT MAX(version),(SELECT COUNT(*) FROM memory_records) FROM schema_version`).Scan(&version, &count); err != nil || version != 1 || count != 14 {
		t.Fatalf("pre-stamp backup version=%d WAL rows=%d err=%v", version, count, err)
	}
	for _, id := range []string{"Old", "Head", "Dangling", "Branch", "ForkA", "ForkB", "CycleA", "CycleB"} {
		var got string
		root := id
		if id == "Head" {
			root = "Old"
		}
		if err := b.db.QueryRow(`SELECT lineage_id FROM memory_records WHERE id=?`, id).Scan(&got); err != nil || got != StableMemoryRecordID("legacy-memory-lineage", root) {
			t.Fatalf("%s lineage=%s err=%v", id, got, err)
		}
	}
	var head string
	var pinned bool
	if err := b.db.QueryRow(`SELECT head_record_id,pinned FROM memory_lineages WHERE id=?`, StableMemoryRecordID("legacy-memory-lineage", "Old")).Scan(&head, &pinned); err != nil || head != "Head" || !pinned {
		t.Fatalf("head=%s pin=%v err=%v", head, pinned, err)
	}
	if err := b.db.QueryRow(`SELECT COUNT(*) FROM memory_graph_links l JOIN memory_graph_evidence e ON e.revision_id=l.head_revision_id WHERE l.kind='derived_from'`).Scan(&count); err != nil || count != 4 {
		t.Fatalf("derived evidence=%d err=%v", count, err)
	}
	if err := b.db.QueryRow(`SELECT supersedes FROM memory_records WHERE id='Cross'`).Scan(&head); err != nil || strings.Contains(head, "NoBinding") {
		t.Fatalf("cross-partition evidence leaked into projection: %s %v", head, err)
	}
	var backlink, chunkBacklink string
	if err := b.db.QueryRow(`SELECT r.superseded_by,c.superseded_by FROM memory_records r JOIN chunks c ON c.id=r.id WHERE r.id='CrossPredecessor'`).Scan(&backlink, &chunkBacklink); err != nil || backlink != "" || chunkBacklink != "" {
		t.Fatalf("cross partition backlinks exposed = %q/%q err=%v", backlink, chunkBacklink, err)
	}
	if _, found, err := b.GetMemoryRecord(ctx, "CrossPredecessor"); found || err != nil {
		t.Fatalf("retired record visible: %v %v", found, err)
	}
	if cards, err := b.QueryMemoryRecords(ctx, MemoryQuery{Query: "night", Limit: 10}); err != nil || len(cards) != 0 {
		t.Fatalf("retired text entered typed recall: %+v %v", cards, err)
	}

	hidden, found, err := b.GetMemoryRecord(ctx, "NoBinding")
	if err != nil || found {
		t.Fatalf("quarantined record leaked: %#v", hidden)
	}
	cards, err := b.QueryMemoryRecords(ctx, MemoryQuery{Query: "sunrise", Limit: 10})
	if err != nil || len(cards) != 1 || cards[0].ID != "Ordinary" {
		t.Fatalf("legacy recall cards=%+v err=%v", cards, err)
	}
	after, err := b.MemoryMigrationApply(ctx, MemoryMigrationApplyOptions{})
	if err != nil || after.After.Graph == nil || !reflect.DeepEqual(*after.After.Graph, r) {
		t.Fatalf("repeat apply=%+v err=%v", after, err)
	}
	if err := old.db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	again, err := OpenSQLiteBackendWithRecoveryOptions(old.path, options)
	if err != nil {
		t.Fatal(err)
	}
	defer again.Close()
	if report, err := loadGraphMigrationReport(ctx, again.db); err != nil || !reflect.DeepEqual(report, r) {
		t.Fatalf("reopen report=%+v err=%v", report, err)
	}
}

func TestGraphMigrationApplyBindingDryRun(t *testing.T) {
	b := migrationFixture(t, true)
	stateDir, project, other := t.TempDir(), t.TempDir(), t.TempDir()
	bindings := LegacyWriteBindings{
		AgentIDs: []string{"main", "Case", "case"},
		Workspaces: []LegacyWorkspaceBinding{
			{Workspace: workspace.ConfiguredMemoryWorkspace{Path: project}},
			{Workspace: workspace.ConfiguredMemoryWorkspace{Path: other, AgentID: "Case"}},
			{Workspace: workspace.ConfiguredMemoryWorkspace{Path: strings.ToUpper(other), AgentID: "case"}},
		},
		WorkspaceIDs:       NewWorkspaceIdentities(stateDir),
		SoleResidentPubKey: legacyOwner,
		Sessions:           map[string]LegacySessionBinding{"wrong": {AgentID: "Case", SessionID: "trusted"}},
	}
	ctx := WithLegacyWriteBindings(context.Background(), bindings)
	legacyVersion(t, b, "P", "", nil, false, "memory_scope:project", "memory_agent:main", "memory_workspace:"+strings.ToLower(project))
	legacyVersion(t, b, "AmbiguousWorkspace", "", nil, false, "memory_scope:project", "memory_agent:main", "memory_workspace:"+other)
	legacyVersion(t, b, "UnknownWorkspace", "", nil, false, "memory_scope:project", "memory_agent:main", "memory_workspace:/unknown")
	legacyVersion(t, b, "AmbiguousAgent", "", nil, false, "memory_scope:user", "memory_agent:case")
	legacyVersion(t, b, "UnknownAgent", "", nil, false, "memory_scope:user", "memory_agent:unknown")
	legacyVersion(t, b, "WrongAgent", "", nil, false, "memory_scope:user", "memory_agent:main")
	migrationExec(t, b, `UPDATE memory_records SET source_session_id='wrong' WHERE id='WrongAgent'`)
	legacyVersion(t, b, "NoSession", "", nil, false, "memory_scope:local", "memory_agent:main")
	migrationExec(t, b, `DROP TABLE memory_legacy_assertion_quarantine`)
	dry, err := b.MemoryMigrationApply(ctx, MemoryMigrationApplyOptions{DryRun: true, Backfill: true, RebuildFTS: true})
	if err != nil {
		t.Fatal(err)
	}
	expected := map[string]int{"workspace_ambiguous": 1, "workspace_unmatched": 1, "agent_ambiguous": 1, "agent_unmatched": 1, "session_agent_mismatch": 1, "session_unbound": 1}
	if dry.After.CurrentVersion != 1 || !reflect.DeepEqual(dry.Before.Graph.QuarantinedRecords, expected) || tableExists(b.db, "memory_legacy_assertion_quarantine") {
		t.Fatalf("dry run: %+v (%+v)", dry, dry.Before.Graph)
	}
	var untouched int
	if err := b.db.QueryRow(`SELECT COUNT(*) FROM memory_records WHERE lineage_id='' AND partition_key=''`).Scan(&untouched); err != nil || untouched != 7 {
		t.Fatalf("dry run changed records: %d %v", untouched, err)
	}
	if _, err := os.Stat(filepath.Join(stateDir, WorkspaceIdentityFilename)); !os.IsNotExist(err) {
		t.Fatalf("dry run wrote ledger: %v", err)
	}
	report, err := b.MemoryMigrationApply(ctx, MemoryMigrationApplyOptions{})
	if err != nil || report.After.CurrentVersion != 2 || report.After.Graph.Backup != "disabled" || !reflect.DeepEqual(report.After.Graph.QuarantinedRecords, expected) {
		t.Fatalf("apply: %+v err=%v", report, err)
	}
	saved, err := bindings.WorkspaceIDs.load()
	if err != nil || len(saved.Slots) != 1 || saved.Slots[""].ID == "" {
		t.Fatalf("workspace ledger=%+v err=%v", saved, err)
	}
	p, found, err := b.GetMemoryRecord(ctx, "P")
	want, _ := (PartitionBinding{OwnerPubKey: legacyOwner, WorkspaceID: saved.Slots[""].ID}).Key("project")
	if err != nil || !found || p.PartitionKey != want {
		t.Fatalf("project=%+v found=%v err=%v", p, found, err)
	}
}

func TestGraphMigrationConsistencyAndFailure(t *testing.T) {
	ctx := WithLegacyWriteBindings(context.Background(), LegacyWriteBindings{})
	b := migrationFixture(t, true)
	legacyVersion(t, b, "One", "", nil, false)
	b.recovery.LegacyWriteBindingsSet = true
	// Existing graph corruption must prevent the stamp, even though a new
	// legacy record can independently be assigned to quarantine.
	migrationExec(t, b, `INSERT INTO memory_lineages(id,partition_key,head_record_id,created_at) VALUES('broken','p','missing',1),('other','q','missing',1)`)
	migrationExec(t, b, `INSERT INTO memory_graph_links VALUES('link','p','supersedes','broken','other','p','a','missing')`)
	migrationExec(t, b, `INSERT INTO memory_graph_evidence VALUES('link','missing','missing','source')`)
	health, err := b.MemoryHealth(ctx)
	if err != nil || health.IssueCounts["dangling_heads"] != 2 || health.IssueCounts["cross_partition_links"] != 1 || health.IssueCounts["evidence_without_versions"] != 1 {
		t.Fatalf("health=%+v err=%v", health, err)
	}
	if _, err := b.MemoryMigrationApply(ctx, MemoryMigrationApplyOptions{}); err == nil || !strings.Contains(err.Error(), "consistency check failed") {
		t.Fatalf("apply error=%v", err)
	}
	version, err := sqliteGraphVersion(ctx, b.db)
	if err != nil || version != 1 {
		t.Fatalf("failure stamped v%d, err=%v", version, err)
	}
	var partition string
	if err := b.db.QueryRow(`SELECT partition_key FROM memory_records WHERE id='One'`).Scan(&partition); err != nil || partition != "" {
		t.Fatalf("failure changed record: %q %v", partition, err)
	}
	if backend, err := OpenSQLiteBackendWithRecoveryOptions(b.path, b.recovery); backend != nil || err == nil {
		t.Fatalf("failed migration opened backend: %v %v", backend, err)
	}
}

func TestGraphMigrationChunksOnlyRequiresBindingsAndPreviews(t *testing.T) {
	ctx := context.Background()
	b := migrationFixture(t, false)
	migrationExec(t, b, `DROP TABLE memory_records`)
	migrationExec(t, b, `INSERT INTO chunks(id,text,keywords,unix,origin_class) VALUES
	('keep','ordinary orchard memory','["memory_scope:user","memory_agent:main"]',1,'owner'),
	('hide','unknown agent memory','["memory_scope:user","memory_agent:unknown"]',1,'owner')`)
	bindings := LegacyWriteBindings{AgentIDs: []string{"main"}, SoleResidentPubKey: legacyOwner}
	ctx = WithLegacyWriteBindings(ctx, bindings)
	dry, err := b.MemoryMigrationApply(ctx, MemoryMigrationApplyOptions{DryRun: true})
	if err != nil || dry.After.Graph.BackfilledChunks != 2 || dry.After.Graph.QuarantinedRecords["agent_unmatched"] != 1 || tableExists(b.db, "memory_records") {
		t.Fatalf("chunks-only preview %+v %v", dry, err)
	}
	if standalone, err := OpenSQLiteBackend(b.path); standalone != nil || err == nil || !strings.Contains(err.Error(), "trusted daemon bindings") {
		t.Fatalf("standalone opened populated legacy store: %v %v", standalone, err)
	}
	if version, err := sqliteGraphVersion(ctx, b.db); err != nil || version != 1 {
		t.Fatalf("standalone stamped v%d: %v", version, err)
	}
	report, err := b.MemoryMigrationApply(ctx, MemoryMigrationApplyOptions{})
	if err != nil || !reflect.DeepEqual(report.After.Graph.QuarantinedRecords, dry.After.Graph.QuarantinedRecords) {
		t.Fatalf("chunks-only apply %+v %v", report, err)
	}
}

func TestGraphMigrationUntrustedResidentCannotMint(t *testing.T) {
	b := migrationFixture(t, true)
	project, daemon := t.TempDir(), t.TempDir()
	bindings := LegacyWriteBindings{
		AgentIDs:     []string{"main"},
		Workspaces:   []LegacyWorkspaceBinding{{Workspace: workspace.ConfiguredMemoryWorkspace{Path: project}}},
		WorkspaceIDs: NewWorkspaceIdentities(daemon),
	}
	ctx := WithLegacyWriteBindings(context.Background(), bindings)
	legacyVersion(t, b, "unowned", "", nil, false, "memory_scope:project", "memory_agent:main", "memory_workspace:"+project)
	migrationExec(t, b, `UPDATE memory_records SET metadata=? WHERE id='unowned'`, recordJSON(map[string]string{"owner": legacyOwner}))
	report, err := b.MemoryMigrationApply(ctx, MemoryMigrationApplyOptions{})
	if err != nil || report.After.Graph.QuarantinedRecords["partition_unbound"] != 1 {
		t.Fatalf("unowned migration: %+v %v", report, err)
	}
	if _, err := os.Stat(filepath.Join(daemon, WorkspaceIdentityFilename)); !os.IsNotExist(err) {
		t.Fatalf("unowned record minted an ID: %v", err)
	}
}
