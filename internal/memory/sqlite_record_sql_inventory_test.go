package memory

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// The only record INSERT is the shared executor. Known UPDATEs are lifecycle
// or projection bookkeeping, or repair of pre-graph rows. A new literal must
// be reviewed against the record authority rather than silently widening this
// list. Test-only fixture SQL and additive DDL are intentionally excluded.
func TestSQLiteRecordMutationInventory(t *testing.T) {
	const base = "internal/memory/"
	allowed := map[string][]string{
		base + "sqlite_unified.go": {
			`INSERT INTO memory_records (`,
			`UPDATE memory_records AS r SET valid_until = COALESCE(valid_until, ?), updated_at = CASE WHEN lineage_id='' THEN ? ELSE updated_at END WHERE`,
			`UPDATE memory_records SET superseded_by = ?, updated_at = ? WHERE id = ? AND COALESCE(superseded_by, '') = '' AND deleted_at IS NULL`,
			`UPDATE memory_records SET superseded_by = '', updated_at = ? WHERE id = ?`,
		},
		// Replica apply updates only lifecycle and winning-version provenance;
		// immutable record text still enters through the shared insert.
		base + "graph_sync_sqlite.go": {
			`UPDATE memory_records SET superseded_by=?,deleted_at=?,created_at=?,updated_at=?,source_nostr_event_id=? WHERE id=?`,
		},
		base + "compaction_v2.go": {
			`UPDATE memory_records SET superseded_by=? WHERE id=? AND deleted_at IS NULL AND superseded_by=''`,
			`UPDATE memory_records SET metadata = ?, updated_at = ? WHERE id = ?`,
			`UPDATE memory_records SET superseded_by = ?, updated_at = ? WHERE id = ? AND lineage_id=''`,
		},
		base + "sqlite_graph_records.go": {
			`UPDATE memory_records SET superseded_by=? WHERE id=? AND COALESCE(superseded_by,'')='' AND deleted_at IS NULL`,
			`UPDATE memory_records SET deleted_at=? WHERE id=?`,
		},
		// The pre-v2 upgrade binds an existing v1 version without rewriting
		// its text or timestamps. The transaction excludes canonical rows.
		base + "sqlite_graph_migration.go": {
			`UPDATE memory_records SET scope=?,partition_key=?,lineage_id=?,source_session_id=?,keywords=?,metadata=?,supersedes=?,superseded_by=? WHERE id=? AND partition_key='' AND lineage_id=''`,
		},
		base + "sqlite_forget.go":    {`DELETE FROM memory_records WHERE id IN (SELECT id FROM forgotten_records)`},
		base + "vector_retrieval.go": {`UPDATE memory_records SET embedding_model = ?, embedding_version = ? WHERE id = ?`},
	}
	seen := map[string]int{}
	writeSQL := regexp.MustCompile("(?i)\\b(?:INSERT\\s+(?:OR\\s+\\w+\\s+)?INTO|REPLACE\\s+INTO|UPDATE(?:\\s+OR\\s+\\w+)?|DELETE\\s+FROM)\\s+[\"\\x60\\[]?memory_records\\b")
	root := filepath.Join("..", "..")
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && path != root && (strings.HasPrefix(d.Name(), ".") || d.Name() == "vendor" || d.Name() == "node_modules") {
			return filepath.SkipDir
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if !bytes.Contains(bytes.ToLower(data), []byte("memory_records")) {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		positions := token.NewFileSet()
		f, err := parser.ParseFile(positions, path, data, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		ast.Inspect(f, func(n ast.Node) bool {
			lit, ok := n.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			sql, err := strconv.Unquote(lit.Value)
			if err != nil || !writeSQL.MatchString(sql) {
				return true
			}
			sql = strings.Join(strings.Fields(sql), " ")
			for _, approved := range allowed[rel] {
				if sql == approved {
					seen[rel+":"+approved]++
					return true
				}
			}
			t.Errorf("%s: unaudited memory_records mutation: %s", positions.Position(lit.Pos()), sql)
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for file, stmts := range allowed {
		for _, stmt := range stmts {
			if n := seen[file+":"+stmt]; n != 1 {
				t.Errorf("%s: expected one vetted write %q, found %d", file, stmt, n)
			}
		}
	}
}
