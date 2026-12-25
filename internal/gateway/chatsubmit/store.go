// Package chatsubmit implements the daemon's durable chat.submit admission ledger.
package chatsubmit

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	_ "modernc.org/sqlite"
)

const (
	Claimed  = "claimed"
	Accepted = "accepted"
	Rejected = "rejected"
)

var (
	ErrNotFound = errors.New("receipt not found")
	ErrConflict = errors.New("message ID already used for a different request")
	ErrQuota    = errors.New("unresolved receipt quota exceeded")
)

type Receipt struct{ MessageID, SessionKey, RunID, State, Reason string }
type Store struct {
	db    *sql.DB
	quota int
}

// Open expects the daemon's exclusively locked state directory. This database
// namespaces its keys to chat.submit. One connection serializes quota checks
// and inserts; synchronous=EXTRA also syncs the rollback journal's directory.
func Open(stateDir string, quota int) (*Store, error) {
	if quota < 1 {
		return nil, errors.New("invalid receipt quota")
	}
	// Use the already-provisioned locked directory directly. Do not create
	// an intermediate directory whose parent SQLite cannot sync.
	path, err := filepath.Abs(filepath.Join(stateDir, "chat-submit.sqlite"))
	if err != nil {
		return nil, err
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := file.Close(); err != nil {
		return nil, err
	}
	uriPath := filepath.ToSlash(path)
	if !strings.HasPrefix(uriPath, "/") {
		uriPath = "/" + uriPath // Windows volume-qualified path.
	}
	// Apply the durability setting even if database/sql replaces a connection.
	dsn := url.URL{Scheme: "file", Path: uriPath, RawQuery: "_pragma=synchronous(EXTRA)"}
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS receipt (
 subject TEXT NOT NULL, message_id TEXT NOT NULL, session_key TEXT NOT NULL,
 digest BLOB NOT NULL, run_id TEXT NOT NULL UNIQUE,
 state TEXT NOT NULL CHECK(state IN ('claimed','accepted','rejected')),
 reason TEXT NOT NULL DEFAULT '', claimed_ms INTEGER,
 PRIMARY KEY(subject,message_id));
 CREATE INDEX IF NOT EXISTS receipt_unresolved ON receipt(subject) WHERE state='claimed';`); err != nil {
		db.Close()
		return nil, err
	}
	return &Store{db, quota}, nil
}
func (s *Store) Close() error { return s.db.Close() }

const selectReceipt = `SELECT message_id,session_key,run_id,state,reason,digest FROM receipt WHERE subject=? AND message_id=?`

func read(row *sql.Row) (Receipt, []byte, error) {
	var r Receipt
	var digest []byte
	err := row.Scan(&r.MessageID, &r.SessionKey, &r.RunID, &r.State, &r.Reason, &digest)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	return r, digest, err
}
func (s *Store) Get(ctx context.Context, subject, id string) (Receipt, error) {
	r, _, err := read(s.db.QueryRowContext(ctx, selectReceipt, subject, id))
	return r, err
}

// Claim returns fresh only after commit. On any error callers must not launch,
// even if the commit outcome is uncertain.
func (s *Store) Claim(ctx context.Context, subject, id, target string, digest [32]byte) (Receipt, bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Receipt{}, false, err
	}
	defer tx.Rollback()
	r, old, err := read(tx.QueryRowContext(ctx, selectReceipt, subject, id))
	if err == nil {
		if !bytes.Equal(old, digest[:]) {
			// The handler needs the stored target to authorize before it can
			// disclose the conflict. This is never a fresh claim.
			return r, false, ErrConflict
		}
		return r, false, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return Receipt{}, false, err
	}
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM receipt WHERE subject=? AND state='claimed'`, subject).Scan(&n); err != nil {
		return Receipt{}, false, err
	}
	if n >= s.quota {
		return Receipt{}, false, ErrQuota
	}
	run, err := uuid.NewRandom()
	if err != nil {
		return Receipt{}, false, err
	}
	r = Receipt{MessageID: id, SessionKey: target, RunID: "run-" + run.String(), State: Claimed}
	if _, err := tx.ExecContext(ctx, `INSERT INTO receipt(subject,message_id,session_key,digest,run_id,state,claimed_ms) VALUES (?,?,?,?,?,?,?)`, subject, id, target, digest[:], r.RunID, r.State, time.Now().UnixMilli()); err != nil {
		return Receipt{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return Receipt{}, false, err
	}
	return r, true, nil
}

// Settle keeps a permanent tombstone, including the target for ACL checks and
// the safe reason needed to reproduce a rejection. It drops claim metadata.
func (s *Store) Settle(ctx context.Context, subject string, r Receipt, state, reason string) error {
	if (state != Accepted || reason != "") && (state != Rejected || reason == "") {
		return errors.New("invalid receipt settlement")
	}
	result, err := s.db.ExecContext(ctx, `UPDATE receipt SET state=?,reason=?,claimed_ms=NULL WHERE subject=? AND message_id=? AND run_id=? AND (state='claimed' OR (state=? AND reason=?))`, state, reason, subject, r.MessageID, r.RunID, state, reason)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return errors.New("no matching unresolved claim")
	}
	return nil
}
