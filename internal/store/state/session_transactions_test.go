package state

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

type testSessionProjection struct {
	*NostrStore
	publish func(context.Context, Event) error
}

func (p testSessionProjection) latestReplaceable(context.Context, Address, bool) (Event, error) {
	return Event{}, ErrNotFound
}
func (p testSessionProjection) publishSessionProjection(ctx context.Context, event Event) error {
	return p.publish(ctx, event)
}

func openSessionTestAuthority(t *testing.T, path string, p testSessionProjection) *DocsRepository {
	t.Helper()
	repo := NewDocsRepository(newFakeStateStore(), p.pub.Hex())
	if err := repo.openSessionAuthority(context.Background(), path, p); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := repo.CloseSessionAuthority(); err != nil {
			t.Error(err)
		}
	})
	return repo
}

func testProjection(t *testing.T, publish func(context.Context, Event) error) testSessionProjection {
	t.Helper()
	s, err := NewNostrStore(newStateTestKeyer(t), []string{"ws://unused.invalid"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return testSessionProjection{s, publish}
}

func seedTransactionSessions(t *testing.T, r *DocsRepository) (Event, Event) {
	t.Helper()
	ctx := context.Background()
	a, err := r.PutSession(ctx, "a", SessionDoc{SessionID: "a"})
	if err != nil {
		t.Fatal(err)
	}
	b, err := r.PutSession(ctx, "b", SessionDoc{SessionID: "b"})
	if err != nil {
		t.Fatal(err)
	}
	return a, b
}

func revisionPatch(key, revision, label string) SessionPatch {
	return SessionPatch{Key: key, Apply: func(doc *SessionDoc, _ SessionSharingDoc, _ SessionPlacementDoc) error {
		if doc.Revision != revision {
			return ErrSessionRevisionConflict
		}
		doc.Meta = map[string]any{"label": label}
		return nil
	}}
}

func TestConcurrentSessionTransactionsShareRevisionFence(t *testing.T) {
	ctx := context.Background()
	r := openSessionTestAuthority(t, filepath.Join(t.TempDir(), "sessions.sqlite"), testProjection(t, nil))
	a, b := seedTransactionSessions(t, r)
	start := make(chan struct{})
	type result struct {
		label    string
		failures []error
		err      error
	}
	results := make(chan result, 2)
	for _, label := range []string{"first", "second"} {
		go func() {
			<-start
			failures, err := r.PatchSessions(ctx, []SessionPatch{revisionPatch("a", a.ID, label), revisionPatch("b", b.ID, label)})
			results <- result{label, failures, err}
		}()
	}
	close(start)
	winner := ""
	for range 2 {
		result := <-results
		if result.err != nil {
			t.Fatal(result.err)
		}
		switch {
		case result.failures[0] == nil && result.failures[1] == nil:
			if winner != "" {
				t.Fatal("both transactions committed against the same revision")
			}
			winner = result.label
		case errors.Is(result.failures[0], ErrSessionRevisionConflict) && errors.Is(result.failures[1], ErrSessionRevisionConflict):
		default:
			t.Fatalf("partial transaction: %v", result.failures)
		}
	}
	for _, key := range []string{"a", "b"} {
		doc, err := r.GetSession(ctx, key)
		if err != nil || winner == "" || doc.Meta["label"] != winner {
			t.Fatalf("key=%s doc=%+v err=%v", key, doc, err)
		}
	}
	assertOutboxCount(t, r, 4)
}

func assertOutboxCount(t *testing.T, r *DocsRepository, want int) {
	t.Helper()
	var count int
	if err := r.sessions.db.QueryRow(`SELECT count(*) FROM session_outbox`).Scan(&count); err != nil || count != want {
		t.Fatalf("outbox count=%d want=%d err=%v", count, want, err)
	}
}

func TestSessionOutboxReplaysAfterCommitBeforePublish(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "sessions.sqlite")
	injected := errors.New("injected crash before publish")
	var published []Event
	var failed Event
	var changes []SessionChange
	p := testProjection(t, func(_ context.Context, event Event) error { published = append(published, event); return nil })
	r := openSessionTestAuthority(t, path, p)
	a, b := seedTransactionSessions(t, r)
	notify := func(change SessionChange) { changes = append(changes, change) }
	if err := r.drainSessionOutbox(ctx, notify); err != nil {
		t.Fatal(err)
	}
	// Force the second outbox insertion to fail, after the first row was staged.
	if _, err := r.sessions.db.Exec(`CREATE TRIGGER fail_outbox BEFORE INSERT ON session_outbox WHEN NEW.notify_key = 'b' BEGIN SELECT RAISE(ABORT,'injected insert failure'); END`); err != nil {
		t.Fatal(err)
	}
	patch := []SessionPatch{revisionPatch("a", a.ID, "committed"), revisionPatch("b", b.ID, "committed")}
	if _, err := r.PatchSessions(ctx, patch); err == nil {
		t.Fatal("expected failed transaction")
	}
	assertOutboxCount(t, r, 0)
	if err := r.drainSessionOutbox(ctx, notify); err != nil || len(published) != 2 || len(changes) != 0 {
		t.Fatalf("published uncommitted state: %v", err)
	}
	if _, err := r.sessions.db.Exec(`DROP TRIGGER fail_outbox`); err != nil {
		t.Fatal(err)
	}
	if failures, err := r.PatchSessions(ctx, patch); err != nil || failures[0] != nil || failures[1] != nil {
		t.Fatalf("patch: %v %v", failures, err)
	}
	r.sessions.projection = testSessionProjection{p.NostrStore, func(_ context.Context, event Event) error { failed = event; return injected }}
	if err := r.drainSessionOutbox(ctx, notify); !errors.Is(err, injected) {
		t.Fatalf("publish: %v", err)
	}
	assertOutboxCount(t, r, 2)
	if len(published) != 2 || len(changes) != 0 {
		t.Fatal("injected publish failure leaked output")
	}
	if err := r.CloseSessionAuthority(); err != nil {
		t.Fatal(err)
	}
	restarted := openSessionTestAuthority(t, path, p)
	replayCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	notifications := make(chan SessionChange, 2)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		restarted.RunSessionOutbox(replayCtx, func(c SessionChange) { notifications <- c }, func(err error) { t.Error(err) })
	}()
	for _, key := range []string{"a", "b"} {
		select {
		case change := <-notifications:
			if change.SessionKey != key || change.Revision == "" {
				t.Errorf("invalid notification: %+v", change)
			}
		case <-replayCtx.Done():
			t.Error("startup did not drain the outbox")
		}
	}
	cancel()
	<-stopped
	// The last notification can be observed before its acknowledgement SQL.
	// Drain once more to acknowledge any replay, using the same stable revision.
	if err := restarted.drainSessionOutbox(ctx, notify); err != nil {
		t.Fatal(err)
	}
	if len(published) < 4 || published[2].ID != failed.ID || published[2].Sig != failed.Sig || published[2].CreatedAt <= a.CreatedAt || !hasTagValue(published[2].Tags, "d", sessionDTag("a")) {
		t.Fatalf("wrong replay: %+v", published)
	}
	assertOutboxCount(t, restarted, 0)
}
