package memory

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func curationTestRecord(t *testing.T, f recallTestData, id, text string) MemoryRecord {
	t.Helper()
	f.mutate(CreateGraphRecord{MemoryRecord{ID: id, Scope: MemoryRecordScopeUser, Type: MemoryRecordTypeFact, Subject: "backup", Text: text}}, f.actor)
	r, ok, err := f.recallRecord(t.Context(), id)
	if err != nil || !ok {
		t.Fatalf("read %s: %v %v", id, ok, err)
	}
	return r
}

func TestGraphCurationBoundsAndRemoval(t *testing.T) {
	for _, name := range []string{"sqlite", "json"} {
		t.Run(name, func(t *testing.T) {
			f := setupRecall(t, name)
			ctx := t.Context()
			s := f.GraphStore.(curationStore)
			var records []MemoryRecord
			for i := 0; i < 101; i++ {
				records = append(records, curationTestRecord(t, f, fmt.Sprintf("claim-%03d", i), "not enabling external backup service"))
			}
			run := func(want int) {
				t.Helper()
				ran, n, err := s.curate(ctx, time.Now(), nil)
				if err != nil || !ran || n != want {
					t.Fatalf("curation ran=%t added=%d err=%v, want %d", ran, n, err, want)
				}
				ran, _, err = s.curate(ctx, time.Now(), nil)
				if ran || err != nil {
					t.Fatalf("subject didn't coalesce: %t %v", ran, err)
				}
			}
			run(20)
			status, err := f.GraphStatus(ctx)
			if d := status.Curation; err != nil || d.Runs != 1 || d.TruncatedRuns != 1 || d.DroppedProposals != 4930 {
				t.Fatalf("diagnostics %+v %v", d, err)
			}
			live := map[string]MemoryRecord{}
			var views []curationClaimView
			for _, r := range records[:100] {
				live[r.ID] = r
				views = append(views, viewCurationClaim(Claim{ID: r.ID, Text: r.Text, SourceIDs: []string{r.ID}}))
			}
			p, _ := curationProposals(views, live, time.Now())
			first := p[0]
			read := f.GraphStore.(interface {
				graphVisibleLinkRevision(context.Context, string) (MemoryLinkRevision, error)
			})
			got, err := read.graphVisibleLinkRevision(ctx, first.Revision.RevisionID)
			if err != nil || got.State != LinkProposed || got.Confidence != .5 || got.Provenance.SourceClass != GraphSourceCuration || len(got.Provenance.Evidence) != 2 {
				t.Fatalf("proposal: %+v %v", got, err)
			}
			curationTestRecord(t, f, "zz-tail", "not enabling external backup service")
			run(0)
			owner := f.actor
			owner.Admin = true
			f.mutate(RemoveGraphLink{LinkID: first.Link.LinkID, ExpectedRevisionID: got.RevisionID, RevisionID: "removed-curation", CreatedAt: time.Now()}, owner)
			curationTestRecord(t, f, "zzz-tail", "not enabling external backup service")
			run(0)
			got, err = read.graphVisibleLinkRevision(ctx, "removed-curation")
			if err != nil || got.State != LinkRemoved {
				t.Fatalf("removed proposal returned: %+v %v", got, err)
			}
			left, right := first.Revision.Provenance.Evidence[0].RecordID, first.Revision.Provenance.Evidence[1].RecordID
			receipt, err := f.ApplyGraphMutation(ctx, GraphMutation{Change: ReviseGraphRecord{ExpectedRecordID: left, Patch: map[string]any{"text": "not enabling external backup service here"}}}, owner)
			if err != nil {
				t.Fatal(err)
			}
			var next string
			for _, c := range receipt.Changed {
				if c.Kind == "record" && c.ID != left && c.After != nil {
					next = c.ID
				}
			}
			if next == "" {
				t.Fatalf("missing successor: %+v", receipt)
			}
			if ran, n, err := s.curate(ctx, time.Now(), []string{next, right}); !ran || n != 0 || err != nil {
				t.Fatalf("changed evidence bypassed terminal pair suppression: %v %d %v", ran, n, err)
			}
		})
	}
}

func TestGraphCurationExplicitReviewImport(t *testing.T) {
	for _, name := range []string{"sqlite", "json"} {
		t.Run(name, func(t *testing.T) {
			f := setupRecall(t, name)
			a := curationTestRecord(t, f, "review-a", "enabling external backup service")
			b := curationTestRecord(t, f, "review-b", "not enabling external backup service")
			dir := t.TempDir()
			write := func(name string, r ReviewArtifact) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(dir, name+".json"), []byte(recordJSON(r)), 0600); err != nil {
					t.Fatal(err)
				}
			}
			write("structured", ReviewArtifact{Type: ReviewTypeContradiction, Status: ReviewStatusPending, Candidates: []ReviewItem{{MemoryID: a.ID, Text: "untrusted prose"}, {MemoryID: b.ID}}})
			write("prose", ReviewArtifact{Type: ReviewTypeContradiction, Status: ReviewStatusPending, Suggestion: a.ID + " contradicts " + b.ID})
			write("unresolved", ReviewArtifact{Type: ReviewTypeContradiction, Status: ReviewStatusPending, Candidates: []ReviewItem{{MemoryID: a.ID}, {MemoryID: "missing"}}})
			// No worker has run and simply creating a review file does not mutate authority.
			status, err := f.GraphStatus(t.Context())
			if err != nil || status.Curation.Runs != 0 {
				t.Fatalf("unexpected import: %+v %v", status.Curation, err)
			}
			for _, want := range []int{1, 0} {
				n, skip, err := ImportCurationReviews(t.Context(), f.GraphStore, dir)
				if err != nil || n != want || skip != 3-want {
					t.Fatalf("import created=%d skipped=%d err=%v", n, skip, err)
				}
			}
			// Maintenance does not consume the durable subject signal. The regular
			// run finds the same identity (not a second proposal).
			ran, n, err := f.GraphStore.(curationStore).curate(t.Context(), time.Now(), nil)
			if !ran || n != 0 || err != nil {
				t.Fatalf("regular run %v %d %v", ran, n, err)
			}
		})
	}
}

func TestCurationResolvesActualSourcesInStableOrder(t *testing.T) {
	records := map[string]MemoryRecord{}
	for _, id := range []string{"a", "b", "z"} {
		records[id] = MemoryRecord{ID: id, LineageID: id, PartitionKey: "p", Subject: "s"}
	}
	left := viewCurationClaim(Claim{ID: "not-a-source", Text: "enabling external backup service", SourceIDs: []string{"lost", "z", "a"}})
	right := viewCurationClaim(Claim{ID: "z", Text: "not enabling external backup service", SourceIDs: []string{"b"}})
	p, d := curationProposals([]curationClaimView{right, left}, records, time.Now())
	if len(p) != 1 || d != 0 || p[0].Link.SrcLineageID != "a" || p[0].Link.DstLineageID != "b" {
		t.Fatalf("proposals=%+v dropped=%d", p, d)
	}
	left.claim.SourceIDs = []string{"lost"}
	if p, _ := curationProposals([]curationClaimView{left, right}, records, time.Now()); len(p) != 0 {
		t.Fatalf("unresolved claim proposed: %+v", p)
	}
}

func TestCurationWorkSurvivesAuthorityReopen(t *testing.T) {
	for _, name := range []string{"sqlite", "json"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "authority")
			open := func() (GraphStore, func() error) {
				t.Helper()
				if name == "sqlite" {
					b, err := OpenSQLiteBackend(path)
					if err != nil {
						t.Fatal(err)
					}
					return b, b.Close
				}
				g, err := OpenJSONGraph(ctx, path, JSONGraphLegacySources{})
				if err != nil {
					t.Fatal(err)
				}
				return g, g.Close
			}
			s, closeStore := open()
			for _, test := range []struct{ id, subject, text, owner string }{
				{"a", "backup", "enabling external backup service", testResidentPubKey},
				{"b", "backup", "not enabling external backup service", testResidentPubKey},
				{"c", "backup", "not enabling external backup service", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
				{"d", "other", "not enabling external backup service", testResidentPubKey},
			} {
				part, err := (PartitionBinding{OwnerPubKey: test.owner}).Key(MemoryRecordScopeUser)
				if err != nil {
					t.Fatal(err)
				}
				_, err = s.ApplyGraphMutation(ctx, GraphMutation{Change: CreateGraphRecord{MemoryRecord{ID: test.id, Subject: test.subject, Text: test.text, Scope: MemoryRecordScopeUser}}}, GraphActor{ID: "agent:main", AgentID: "main", PartitionKey: part, Now: time.Now()})
				if err != nil {
					t.Fatal(err)
				}
			}
			if err := closeStore(); err != nil {
				t.Fatal(err)
			}
			s, closeStore = open()
			defer closeStore()
			added := 0
			for i := 0; i < 4; i++ {
				ran, n, err := s.(curationStore).curate(ctx, time.Now(), nil)
				if err != nil || ran != (i < 3) {
					t.Fatalf("durable work %d: ran=%t, err=%v", i, ran, err)
				}
				added += n
			}
			if added != 1 {
				t.Fatalf("expected one same-partition, same-subject proposal, got %d", added)
			}
		})
	}
}

func TestCurationDisabledPreservesPendingWork(t *testing.T) {
	for _, name := range []string{"sqlite", "json-fts"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			dir := t.TempDir()
			idx, err := OpenIndex(filepath.Join(dir, "index.json"))
			if err != nil {
				t.Fatal(err)
			}
			open := func(disabled bool) (*HybridIndex, func()) {
				t.Helper()
				h, backend, err := OpenAuthorityStore(ctx, idx, name, filepath.Join(dir, "memory.sqlite"), filepath.Join(dir, "graph.json"), SQLiteRecoveryOptions{
					BackupEnabledSet: true, CurationDisabled: disabled,
				})
				if err != nil {
					t.Fatal(err)
				}
				return h, func() {
					t.Helper()
					if err := h.ClosePortableAuthority(); err != nil {
						t.Fatal(err)
					}
					if err := backend.Close(); err != nil {
						t.Fatal(err)
					}
				}
			}
			part, err := (PartitionBinding{OwnerPubKey: testResidentPubKey}).Key(MemoryRecordScopeUser)
			if err != nil {
				t.Fatal(err)
			}
			now := time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC)
			writePair := func(h *HybridIndex, subject string) {
				t.Helper()
				actor := GraphActor{ID: "agent:main", AgentID: "main", PartitionKey: part, Now: now}
				for i, text := range []string{"enabling external backup service", "not enabling external backup service"} {
					r := MemoryRecord{ID: fmt.Sprintf("%s-%d", subject, i), Subject: subject, Text: text, Scope: MemoryRecordScopeUser}
					if _, err := h.authority.ApplyGraphMutation(ctx, GraphMutation{Change: CreateGraphRecord{r}}, actor); err != nil {
						t.Fatal(err)
					}
				}
			}
			work := func(h *HybridIndex) []GraphWork {
				t.Helper()
				reader := h.authority.(interface {
					graphDueWork(context.Context, GraphWorkKind, time.Time, int) ([]GraphWork, error)
				})
				jobs, err := reader.graphDueWork(ctx, GraphWorkCuration, now, 10)
				if err != nil {
					t.Fatal(err)
				}
				return jobs
			}

			h, closeStore := open(false)
			writePair(h, "pending")
			pending := work(h)
			if len(pending) != 1 {
				t.Fatalf("expected one pending subject, got %+v", pending)
			}
			closeStore()

			h, closeStore = open(true)
			stop := StartGraphCuration(ctx, h)
			writePair(h, "disabled")
			if ran, n, err := h.authority.(curationStore).curate(ctx, now, nil); err != nil || ran || n != 0 {
				t.Fatalf("disabled curation: ran=%t proposals=%d err=%v", ran, n, err)
			}
			stop()
			status, err := h.authority.GraphStatus(ctx)
			if err != nil || !status.Curation.Disabled || status.Curation.Runs != 0 {
				t.Fatalf("disabled curation diagnostics: %+v %v", status.Curation, err)
			}
			if got := work(h); !reflect.DeepEqual(got, pending) {
				t.Fatalf("work changed while disabled: got %+v, want %+v", got, pending)
			}
			closeStore()

			h, closeStore = open(false)
			defer closeStore()
			if got := work(h); !reflect.DeepEqual(got, pending) {
				t.Fatalf("re-enabling changed pending work before the worker started: %+v", got)
			}
			notice := make(chan GraphCommit, 2)
			defer ObserveGraphCommits(h, func() func(GraphCommit) { return func(c GraphCommit) { notice <- c } })()
			workerCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			stop = StartGraphCuration(workerCtx, h)
			defer stop()
			select {
			case <-notice:
			case <-workerCtx.Done():
				t.Fatal("re-enabled worker did not commit a proposal")
			}
			stop()
			status, err = h.authority.GraphStatus(ctx)
			if err != nil || status.Curation.Disabled || status.Curation.Runs != 1 {
				t.Fatalf("re-enabled curation diagnostics: %+v %v", status.Curation, err)
			}
			if got := work(h); len(got) != 1 || got[0].Key != curationDiagnosticsKey {
				t.Fatalf("expected no pending jobs after resume, got %+v", got)
			}
		})
	}
}

func TestCurationSQLiteCloseDrainsIdleWALConnections(t *testing.T) {
	f := setupRecall(t, "sqlite")
	b := f.GraphStore.(*SQLiteBackend)
	curationTestRecord(t, f, "a", "enabling external backup service")
	curationTestRecord(t, f, "b", "not enabling external backup service")

	deadline, cancelDeadline := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancelDeadline()
	ctx, cancel := context.WithCancel(deadline)
	defer cancel()
	// Reserve the already-used WAL connection so the worker opens a second
	// one. Return it before shutdown: neither connection should be in use.
	conn, err := b.db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	h := &HybridIndex{authority: b}
	committed := make(chan struct{})
	defer ObserveGraphCommits(h, func() func(GraphCommit) {
		return func(GraphCommit) {
			cancel() // Stop after the commit, before opening another transaction.
			close(committed)
		}
	})()
	stop := StartGraphCuration(ctx, h)
	defer stop()
	select {
	case <-committed:
	case <-deadline.Done():
		t.Fatal("curation worker did not commit a proposal")
	}
	stop()
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	if stats := b.db.Stats(); stats.InUse != 0 || stats.Idle != 2 {
		t.Fatalf("want two idle WAL connections and no active work: %+v", stats)
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}

	reader, err := OpenSQLiteBackendReadOnly(b.path)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	var mode string
	if err := reader.db.QueryRowContext(t.Context(), "PRAGMA journal_mode").Scan(&mode); err != nil || mode != "delete" {
		t.Fatalf("journal mode after shutdown = %q, %v; want delete", mode, err)
	}
}

func TestCurationWorkerWakesOnSubjectCommit(t *testing.T) {
	for _, name := range []string{"sqlite", "json"} {
		t.Run(name, func(t *testing.T) {
			f := setupRecall(t, name)
			h := &HybridIndex{authority: f.GraphStore}
			notices := make(chan GraphCommit, 8)
			defer ObserveGraphCommits(h, func() func(GraphCommit) { return func(c GraphCommit) { notices <- c } })()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			stop := StartGraphCuration(ctx, h)
			defer stop()
			curationTestRecord(t, f, "a", "enabling external backup service")
			curationTestRecord(t, f, "b", "not enabling external backup service")
			// Two record commits and one proposed-link commit. Wait on receipts,
			// not a poll, and count the upper bound only as a deadlock watchdog.
			for i := 0; i < 3; i++ {
				select {
				case <-notices:
				case <-ctx.Done():
					t.Fatal("curation did not publish a link commit")
				}
			}
		})
	}
}
