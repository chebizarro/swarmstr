package memory

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// Seed a committed SQLite graph in one transaction, outside the measurement.
func scaleGraph(tb testing.TB, n int) (*SQLiteBackend, MemoryAccess) {
	tb.Helper()
	db, err := OpenSQLiteBackend(filepath.Join(tb.TempDir(), "scale.sqlite"))
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() {
		if err := db.Close(); err != nil {
			tb.Error(err)
		}
	})
	const owner = "79be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798"
	binding := PartitionBinding{OwnerPubKey: owner, AgentID: "main"}
	partition, err := binding.Key("user")
	if err != nil {
		tb.Fatal(err)
	}
	tx, err := db.db.Begin()
	if err != nil {
		tb.Fatal(err)
	}
	defer tx.Rollback()
	step := func(q string, args ...any) {
		if _, err := tx.Exec(q, args...); err != nil {
			tb.Fatal(err)
		}
	}
	// Sparse selector matches the final two records, joined by a link.
	step(`WITH RECURSIVE ids(i) AS (VALUES(0) UNION ALL SELECT i+1 FROM ids WHERE i+1<?)
 INSERT INTO memory_records(id,type,scope,subject,text,created_at,updated_at,lineage_id,partition_key,agent_id,tags)
 SELECT printf('r%06d',i),'fact','user','scale fixture','a graph performance fixture',1700000000,1700000000,
 printf('l%06d',i),?,'main',CASE WHEN i>=?-2 THEN '["sparse"]' ELSE '["common"]' END FROM ids`, n, partition, n)
	step(`INSERT INTO memory_lineages(id,partition_key,head_record_id,created_at)
 SELECT lineage_id,partition_key,id,1700000000000 FROM memory_records`)
	step(`WITH RECURSIVE ids(i) AS (VALUES(0) UNION ALL SELECT i+1 FROM ids WHERE i+2<=?)
 INSERT INTO memory_graph_links(link_id,partition_key,kind,src_lineage_id,dst_lineage_id,producer,assertion_key,head_revision_id)
 SELECT printf('e%06d',i),?,'supports',printf('l%06d',i),printf('l%06d',i+1),'operator:fixture',printf('e%06d',i),printf('v%06d',i) FROM ids WHERE i+1<?`, n, partition, n)
	step(`INSERT INTO memory_graph_link_revisions(revision_id,link_id,state,confidence,created_at,provenance_json,taint)
 SELECT head_revision_id,link_id,'active',0.9,1700000000000,'{"source_class":"operator","actor_id":"operator:fixture"}',0 FROM memory_graph_links`)
	if err := tx.Commit(); err != nil {
		tb.Fatal(err)
	}
	return db, NewMemoryAccess(AccessBinding{Operator: true, Admin: true, PartitionBinding: binding, Agents: []string{"main"}})
}

func readScaleGraph(ctx context.Context, db *SQLiteBackend, a MemoryAccess, filter bool) (GraphPage, error) {
	q := GraphQuery{}
	if filter {
		q.Records.Tags = []string{"sparse"}
	}
	p, err := ReadMemoryGraphCursor(ctx, db, q, a, nil)
	if err == nil {
		err = RevalidateMemoryGraph(ctx, db, p.Snapshot, a)
	}
	return p, err
}

func BenchmarkSQLiteGraphScale(b *testing.B) {
	for _, n := range []int{5000, 50000} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			db, a := scaleGraph(b, n)
			for _, name := range []string{"open", "filter"} {
				b.Run(name, func(b *testing.B) {
					var timings []time.Duration
					for b.Loop() {
						start := time.Now()
						p, err := readScaleGraph(context.Background(), db, a, name == "filter")
						timings = append(timings, time.Since(start))
						if err != nil {
							b.Fatal(err)
						}
						if len(p.Nodes) == 0 {
							b.Fatal("empty result")
						}
					}
					slices.Sort(timings)
					b.ReportMetric(float64(timings[(95*len(timings)+99)/100-1])/float64(time.Millisecond), "p95-ms")
				})
			}
		})
	}
}

// Trace the actual SQL and parameters used by graph.get, not approximations
// of the production joins. EXPLAIN has no latency effect on the benchmark.
type graphPlanRecorder struct {
	t    *testing.T
	db   sqliteGraphEditorQuerier
	seen map[string]bool
}

func (r *graphPlanRecorder) explain(ctx context.Context, query string, args []any) {
	r.t.Helper()
	if r.seen[query] {
		return
	}
	r.seen[query] = true
	rows, err := r.db.QueryContext(ctx, "EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		r.t.Fatal(err)
	}
	defer rows.Close()
	r.t.Log(query)
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			r.t.Fatal(err)
		}
		r.t.Log(detail)
	}
	if err := rows.Err(); err != nil {
		r.t.Fatal(err)
	}
}
func (r *graphPlanRecorder) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	r.explain(ctx, query, args)
	return r.db.QueryContext(ctx, query, args...)
}
func (r *graphPlanRecorder) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	r.explain(ctx, query, args)
	return r.db.QueryRowContext(ctx, query, args...)
}

func TestSQLiteGraphScalePlans(t *testing.T) {
	db, a := scaleGraph(t, 5000)
	for _, tc := range []struct {
		name string
		q    GraphQuery
	}{
		{"open", GraphQuery{}},
		{"filter", GraphQuery{Records: GraphRecordFilter{Tags: []string{"sparse"}}}},
		{"root", GraphQuery{RootKind: "lineage", RootID: "l002000"}},
		{"history", GraphQuery{RootKind: "lineage", RootID: "l002000", History: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx, err := db.beginGraphRead(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			seen := make(map[string]bool)
			read := &graphPlanRecorder{t, tx, seen}
			ctx := context.WithValue(t.Context(), graphCursorKey{}, (*GraphReadSnapshot)(nil))
			ctx = context.WithValue(ctx, graphProjectionKey{}, db)
			page, err := readEditorGraph(context.WithValue(ctx, sqliteGraphEditorKey{}, read), db, tc.q, a)
			_ = tx.Rollback()
			if err != nil {
				t.Fatal(err)
			}
			latest := &graphPlanRecorder{t, db.db, seen}
			if err := RevalidateMemoryGraph(context.WithValue(ctx, sqliteGraphEditorKey{}, latest), db, page.Snapshot, a); err != nil {
				t.Fatal(err)
			}
			if len(seen) < 3 {
				t.Fatalf("missing SQL trace: %d statements", len(seen))
			}
		})
	}
}

func TestSQLiteNewLinkAdmissionFence(t *testing.T) {
	for _, mutateEndpoint := range []bool{false, true} {
		t.Run(fmt.Sprintf("endpoint_changed=%t", mutateEndpoint), func(t *testing.T) {
			db, a := scaleGraph(t, 3)
			if _, err := db.db.Exec("UPDATE memory_records SET source_session_id='GraphFixture'"); err != nil {
				t.Fatal(err)
			}
			ran := false
			a.binding.SessionAllows = func(ctx context.Context, _ string) bool {
				if ran {
					return true
				}
				ran = true
				query := `INSERT INTO memory_graph_work(kind,work_key,payload_json,due_at) VALUES('markdown','test','{}',0)`
				if mutateEndpoint {
					query = `UPDATE memory_records SET agent_id='other' WHERE id='r000000'`
				}
				if _, err := db.db.ExecContext(ctx, query); err != nil {
					t.Fatal(err)
				}
				return true
			}
			_, err := EditMemoryLink(t.Context(), db, a, GraphActor{ID: "operator:test", Admin: true, ManualOperator: true, AgentID: "main"},
				GraphLinkEdit{Source: "l000000", Target: "l000002", Kind: LinkSupports})
			if !ran {
				t.Fatal("authority mutation did not run during admission")
			}
			if mutateEndpoint {
				if !errors.Is(err, ErrGraphReadChanged) {
					t.Fatalf("endpoint change: %v", err)
				}
			} else if err != nil {
				t.Fatalf("unrelated work queue commit: %T: %v", err, err)
			}
			var n int
			if err := db.db.QueryRow(`SELECT count(*) FROM memory_graph_links WHERE src_lineage_id='l000000' AND dst_lineage_id='l000002'`).Scan(&n); err != nil {
				t.Fatal(err)
			}
			if (n == 1) == mutateEndpoint {
				t.Fatalf("unexpected link count %d", n)
			}
		})
	}
}

func TestSQLiteGraphScaleRegression(t *testing.T) {
	db, a := scaleGraph(t, 5000)
	for _, tc := range []struct {
		name         string
		filter       bool
		nodes, edges int
		truncated    bool
	}{
		{"open", false, 1000, 999, true},
		{"sparse filter", true, 2, 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Generous enough for race/loaded CI. The benchmark reports release p95
			// separately; the deadline is a regression backstop, not a UI assertion.
			ctx, cancel := context.WithTimeout(t.Context(), graphScaleCIBudget)
			defer cancel()
			got, err := readScaleGraph(ctx, db, a, tc.filter)
			if err != nil {
				t.Fatal(err)
			}
			if len(got.Nodes) != tc.nodes || len(got.Edges) != tc.edges || got.Truncated != tc.truncated {
				t.Fatalf("nodes=%d edges=%d truncated=%v", len(got.Nodes), len(got.Edges), got.Truncated)
			}
		})
	}
}

func TestSQLiteGraphRevalidationRejectsHeadChangedDuringAdmission(t *testing.T) {
	db, a := scaleGraph(t, 3)
	if _, err := db.db.Exec("UPDATE memory_records SET source_session_id='read-admission' WHERE id='r000001'"); err != nil {
		t.Fatal(err)
	}
	original, err := ReadMemoryGraphCursor(t.Context(), db, GraphQuery{}, a, nil)
	if err != nil || len(original.Nodes) != 3 {
		t.Fatalf("fixture: %d nodes, %v", len(original.Nodes), err)
	}
	ran := false
	a.binding.SessionAllows = func(ctx context.Context, _ string) bool {
		if !ran {
			ran = true
			// Retire another head after the revalidation batch has already read it.
			if _, err := db.db.ExecContext(ctx, "UPDATE memory_lineages SET head_record_id=NULL WHERE id='l000000'"); err != nil {
				t.Fatal(err)
			}
		}
		return true
	}
	if err := RevalidateMemoryGraph(t.Context(), db, original.Snapshot, a); !ran || !errors.Is(err, ErrGraphReadChanged) {
		t.Fatalf("stale graph accepted after live admission: %v (callback ran: %v)", err, ran)
	}
}

func TestSQLiteGraphSelectorScanBudget(t *testing.T) {
	db, a := scaleGraph(t, 3)
	if _, err := db.db.Exec(`WITH RECURSIVE keys(i) AS (VALUES(0) UNION ALL SELECT i+1 FROM keys WHERE i+1<?)
 INSERT INTO memory_lineages(id,partition_key,created_at) SELECT printf('q%06d',i),?,1700000000000 FROM keys`, editorSelectorKeys, graphFixturePartition); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadMemoryGraphCursor(t.Context(), db, GraphQuery{Records: GraphRecordFilter{Tags: []string{"missing"}}}, a, nil); !errors.Is(err, ErrGraphResourceLimit) {
		t.Fatalf("selective scan over budget: %v", err)
	}
}
