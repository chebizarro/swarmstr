package chatsubmit

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestStoreClaimPersistsAfterProcessExit(t *testing.T) {
	const crashCode = 71
	const env = "METIQ_TEST_CHAT_SUBMIT_CHILD_DIR"
	if dir := os.Getenv(env); dir != "" {
		store, err := Open(dir, 1)
		if err != nil {
			t.Fatal(err)
		}
		r, fresh, err := store.Claim(t.Context(), "alice", "one", "session", [32]byte{42})
		if err != nil || !fresh || r.RunID == "" {
			t.Fatalf("claim: %+v %v %v", r, fresh, err)
		}
		// Exit without Close after the durable commit. The parent waits on the
		// process boundary, then opens the ledger from a different process.
		os.Exit(crashCode)
	}

	dir := filepath.Join(t.TempDir(), "redirect # %")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, "-test.run=^TestStoreClaimPersistsAfterProcessExit$")
	cmd.Env = append(os.Environ(), env+"="+dir)
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != crashCode {
		t.Fatalf("child did not exit after claim: %v %s", err, out)
	}
	s, err := Open(dir, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	r, fresh, err := s.Claim(ctx, "alice", "one", "session", [32]byte{42})
	if err != nil || fresh || r.RunID == "" || r.State != Claimed {
		t.Fatalf("crash reopened as fresh: %+v %v %v", r, fresh, err)
	}
}

func TestStoreRestartQuotaAndTombstone(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	open := func() *Store {
		t.Helper()
		s, err := Open(dir, 1)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := open()
	digest := [32]byte{1}
	r, fresh, err := s.Claim(ctx, "a", "one", "target", digest)
	if err != nil || !fresh || r.RunID == "" || r.State != Claimed {
		t.Fatalf("claim: %+v %v %v", r, fresh, err)
	}
	if _, fresh, err := s.Claim(ctx, "a", "two", "target", digest); fresh || !errors.Is(err, ErrQuota) {
		t.Fatalf("quota: %v %v", fresh, err)
	}
	if _, fresh, err := s.Claim(ctx, "b", "one", "target", digest); !fresh || err != nil {
		t.Fatalf("other subject: %v %v", fresh, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = open()
	if got, fresh, err := s.Claim(ctx, "a", "one", "target", digest); got != r || fresh || err != nil {
		t.Fatalf("restart: %+v %v %v", got, fresh, err)
	}
	if _, fresh, err := s.Claim(ctx, "a", "one", "target", [32]byte{2}); fresh || !errors.Is(err, ErrConflict) {
		t.Fatalf("conflict: %v %v", fresh, err)
	}
	if err := s.Settle(ctx, "a", r, Accepted, ""); err != nil {
		t.Fatal(err)
	}
	var claimedMS *int64
	if err := s.db.QueryRow(`SELECT claimed_ms FROM receipt WHERE subject='a' AND message_id='one'`).Scan(&claimedMS); err != nil || claimedMS != nil {
		t.Fatalf("not compacted: %v %v", claimedMS, err)
	}
	if _, fresh, err := s.Claim(ctx, "a", "two", "target", digest); !fresh || err != nil {
		t.Fatalf("quota not freed: %v %v", fresh, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = open()
	defer s.Close()
	r.State = Accepted
	if got, fresh, err := s.Claim(ctx, "a", "one", "target", digest); got != r || fresh || err != nil {
		t.Fatalf("tombstone: %+v %v %v", got, fresh, err)
	}
}

func TestStoreCommitFailureDoesNotGrantLaunch(t *testing.T) {
	ctx := context.Background()
	s, err := Open(t.TempDir(), 1)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	// A deferred FK rejects COMMIT, not INSERT.
	if _, err := s.db.Exec(`PRAGMA foreign_keys=ON;
 CREATE TABLE parent (id INTEGER PRIMARY KEY);
 CREATE TABLE child (id INTEGER REFERENCES parent(id) DEFERRABLE INITIALLY DEFERRED);
 CREATE TRIGGER reject_commit AFTER INSERT ON receipt BEGIN INSERT INTO child VALUES (1); END;`); err != nil {
		t.Fatal(err)
	}
	if r, fresh, err := s.Claim(ctx, "a", "id", "target", [32]byte{}); fresh || err == nil || r.RunID != "" {
		t.Fatalf("failed commit: %+v %v %v", r, fresh, err)
	}
}
