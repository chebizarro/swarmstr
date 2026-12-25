package state

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"metiq/internal/nostr/events"
	_ "modernc.org/sqlite"
)

var (
	ErrSessionTransactionsUnsupported = errors.New("sessions.patchMany requires an authoritative transactional session backend")
	ErrSessionRevisionConflict        = errors.New("session revision conflict")
)

// sessionProjector separates preparing immutable wire events from sending them.
// The relay is a projection, not a participant in the SQLite transaction.
type sessionProjector interface {
	prepareSessionProjection(context.Context, Address, string, [][]string, int64) (Event, error)
	publishSessionProjection(context.Context, Event) error
	latestReplaceable(context.Context, Address, bool) (Event, error)
}

type sessionAuthority struct {
	db         *sql.DB
	projection sessionProjector
	wake       chan struct{}
	drainMu    sync.Mutex
}

// OpenSessionAuthority is startup-only. Use one daemon/writer per Nostr author
// and keep this database across restarts. Missing addresses are bootstrapped by
// a complete relay backfill; once written, SQLite wins over relay projections.
func (r *DocsRepository) OpenSessionAuthority(ctx context.Context, path string) error {
	projection, ok := r.store.(sessionProjector)
	if !ok {
		return ErrSessionTransactionsUnsupported
	}
	return r.openSessionAuthority(ctx, path, projection)
}

func (r *DocsRepository) openSessionAuthority(ctx context.Context, path string, projection sessionProjector) error {
	if r.sessions != nil {
		return errors.New("session authority already open")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return err
	}
	db.SetMaxOpenConns(1)
	if err := initSessionAuthority(ctx, db, r.author); err != nil {
		db.Close()
		return err
	}
	r.sessions = &sessionAuthority{db: db, projection: projection, wake: make(chan struct{}, 1)}
	return nil
}

func initSessionAuthority(ctx context.Context, db *sql.DB, author string) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, stmt := range []string{
		`CREATE TABLE IF NOT EXISTS session_author (singleton INTEGER PRIMARY KEY CHECK(singleton = 1), pubkey TEXT NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS session_docs (address TEXT PRIMARY KEY, event BLOB NOT NULL, is_session INTEGER NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS session_outbox (seq INTEGER PRIMARY KEY, revision TEXT NOT NULL UNIQUE, event BLOB NOT NULL, notify_key TEXT NOT NULL)`,
	} {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO session_author VALUES (1, ?)`, author); err != nil {
		return err
	}
	var existing string
	if err := tx.QueryRowContext(ctx, `SELECT pubkey FROM session_author`).Scan(&existing); err != nil {
		return err
	}
	if existing != author {
		return errors.New("session authority belongs to another Nostr author")
	}
	return tx.Commit()
}

// WithSessionAdmission holds the daemon's authoritative session writer
// connection while taking the admission snapshot and invoking admit. The
// callback must only validate this snapshot and reserve/launch the run; it
// must not call the repository or wait on the run. This orders admission
// against local session, sharing and placement mutations.
func (r *DocsRepository) WithSessionAdmission(ctx context.Context, key string, admit func(SessionDoc, SessionSharingDoc, SessionPlacementDoc) error) error {
	if !validAuthoritativeSessionKey(key) {
		return ErrNotFound
	}
	var doc SessionDoc
	var sharing SessionSharingDoc
	var placement SessionPlacementDoc
	if r.sessions == nil {
		// Lightweight repositories used by handler fixtures have no local writer.
		var err error
		if doc, err = r.GetSession(ctx, key); err != nil {
			return err
		}
		if sharing, err = r.GetSessionSharing(ctx, key); err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		if placement, err = r.GetSessionPlacement(ctx, key); err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
	} else {
		conn, err := r.sessions.db.Conn(ctx)
		if err != nil {
			return err
		}
		defer conn.Close()
		d := sessionDTag(key)
		if _, err := r.readSessionState(ctx, conn, d, &doc); err != nil {
			return err
		}
		if _, err := r.readSessionState(ctx, conn, d+":sharing", &sharing); err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		if _, err := r.readSessionState(ctx, conn, d+":placement", &placement); err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		return admit(doc, sharing, placement)
	}
	return admit(doc, sharing, placement)
}

func (r *DocsRepository) CloseSessionAuthority() error {
	if r.sessions == nil {
		return nil
	}
	return r.sessions.db.Close()
}

type sessionQuerier interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func validAuthoritativeSessionKey(key string) bool {
	return key != "" && !strings.HasSuffix(key, ":sharing") && !strings.HasSuffix(key, ":placement") && !strings.HasSuffix(key, ":suggestions") && !strings.HasSuffix(key, ":reactions")
}

func (r *DocsRepository) sessionAddress(d string) Address {
	return Address{Kind: events.KindAppData, PubKey: r.author, DTag: d}
}

func (r *DocsRepository) authoritativeEvent(ctx context.Context, q sessionQuerier, d string) (Event, error) {
	var raw []byte
	err := q.QueryRowContext(ctx, `SELECT event FROM session_docs WHERE address = ?`, d).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return r.sessions.projection.latestReplaceable(ctx, r.sessionAddress(d), true)
	}
	if err != nil {
		return Event{}, err
	}
	if string(raw) == "null" {
		return Event{}, ErrNotFound
	}
	var event Event
	err = json.Unmarshal(raw, &event)
	return event, err
}

func (r *DocsRepository) readSessionState(ctx context.Context, q sessionQuerier, d string, dst any) (Event, error) {
	event, err := r.authoritativeEvent(ctx, q, d)
	if err != nil {
		return Event{}, err
	}
	return event, decodeEnvelopePayload(event.Content, dst, r.codec)
}

// pinSessionFence records the imported fence (including verified absence) in
// the same transaction that adopts or updates its session. Local changes to
// the fence replace this snapshot through the same database.
func (r *DocsRepository) pinSessionFence(ctx context.Context, tx *sql.Tx, d, tag string, dst any) error {
	event, err := r.authoritativeEvent(ctx, tx, d)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	raw := []byte("null")
	if err == nil {
		if !hasTagValue(event.Tags, "t", tag) {
			return errors.New("session fence address has the wrong document type")
		}
		if err := decodeEnvelopePayload(event.Content, dst, r.codec); err != nil {
			return err
		}
		raw, err = json.Marshal(event)
		if err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, `INSERT OR IGNORE INTO session_docs VALUES (?, ?, 0)`, d, raw)
	return err
}

func (r *DocsRepository) writeSessionState(ctx context.Context, tx *sql.Tx, d, typ string, doc any, tags [][]string, prior Event, notifyKey string) (Event, error) {
	payload, err := encodeEnvelopePayload(typ, doc, r.codec)
	if err != nil {
		return Event{}, err
	}
	event, err := r.sessions.projection.prepareSessionProjection(ctx, r.sessionAddress(d), payload, tags, max(time.Now().Unix(), prior.CreatedAt+1))
	if err != nil {
		return Event{}, err
	}
	raw, err := json.Marshal(event)
	if err != nil {
		return Event{}, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO session_docs VALUES (?, ?, ?) ON CONFLICT(address) DO UPDATE SET event = excluded.event, is_session = excluded.is_session`, d, raw, typ == "session_doc"); err != nil {
		return Event{}, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO session_outbox(revision, event, notify_key) VALUES (?, ?, ?)`, event.ID, raw, notifyKey); err != nil {
		return Event{}, err
	}
	return event, nil
}

func (r *DocsRepository) putAuthoritativeSessionState(ctx context.Context, d, typ string, doc any, tags [][]string) (Event, error) {
	tx, err := r.sessions.db.BeginTx(ctx, nil)
	if err != nil {
		return Event{}, err
	}
	defer tx.Rollback()
	prior, err := r.authoritativeEvent(ctx, tx, d)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return Event{}, err
	}
	if session, ok := doc.(SessionDoc); ok {
		if prior.ID != session.Revision {
			return Event{}, ErrSessionRevisionConflict
		}
		if prior.ID != "" {
			var existing SessionDoc
			if err := decodeEnvelopePayload(prior.Content, &existing, r.codec); err != nil {
				return Event{}, err
			}
			if existing.SandboxRequirement != session.SandboxRequirement {
				return Event{}, errors.New("session sandbox requirement is immutable")
			}
		}
		if err := r.pinSessionFence(ctx, tx, d+":sharing", "session_sharing", &SessionSharingDoc{}); err != nil {
			return Event{}, err
		}
		if err := r.pinSessionFence(ctx, tx, d+":placement", "session_placement", &SessionPlacementDoc{}); err != nil {
			return Event{}, err
		}
		session.Revision = ""
		doc = session
	}
	event, err := r.writeSessionState(ctx, tx, d, typ, doc, tags, prior, "")
	if err != nil {
		return Event{}, err
	}
	if err := tx.Commit(); err != nil {
		return Event{}, err
	}
	r.sessions.signal()
	return event, nil
}

// SessionPatch validates the lifecycle and authorization fences against the
// same snapshot as the update. Callbacks must not re-enter the repository.
type SessionPatch struct {
	Key   string
	Apply func(*SessionDoc, SessionSharingDoc, SessionPlacementDoc) error
}

var ErrSessionBatchAborted = errors.New("batch aborted; no sessions changed")

func (r *DocsRepository) PatchSessions(ctx context.Context, patches []SessionPatch) ([]error, error) {
	if r == nil || r.sessions == nil {
		return nil, ErrSessionTransactionsUnsupported
	}
	seen := make(map[string]bool, len(patches))
	for _, patch := range patches {
		if !validAuthoritativeSessionKey(patch.Key) || seen[patch.Key] || patch.Apply == nil {
			return nil, errors.New("invalid or duplicate session patch target")
		}
		seen[patch.Key] = true
	}
	tx, err := r.sessions.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	type candidate struct {
		doc   SessionDoc
		prior Event
	}
	next := make([]candidate, len(patches))
	outcomes := make([]error, len(patches))
	aborted := false
	for i, patch := range patches {
		next[i].prior, outcomes[i] = r.loadSessionPatch(ctx, tx, patch, &next[i].doc)
		aborted = aborted || outcomes[i] != nil
	}
	if aborted {
		for i := range outcomes {
			if outcomes[i] == nil {
				outcomes[i] = ErrSessionBatchAborted
			}
		}
		return outcomes, nil
	}
	for i, patch := range patches {
		doc := next[i].doc
		doc.Revision = ""
		if _, err := r.writeSessionState(ctx, tx, sessionDTag(patch.Key), "session_doc", doc, sessionDocTags(patch.Key, doc), next[i].prior, patch.Key); err != nil {
			return nil, fmt.Errorf("stage session %q: %w", patch.Key, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	r.sessions.signal()
	return outcomes, nil
}

func (r *DocsRepository) loadSessionPatch(ctx context.Context, tx *sql.Tx, patch SessionPatch, doc *SessionDoc) (Event, error) {
	d := sessionDTag(patch.Key)
	prior, err := r.readSessionState(ctx, tx, d, doc)
	if err != nil {
		return Event{}, err
	}
	if doc.SessionID != patch.Key {
		return Event{}, errors.New("session document identity mismatch")
	}
	var sharing SessionSharingDoc
	if err := r.pinSessionFence(ctx, tx, d+":sharing", "session_sharing", &sharing); err != nil {
		return Event{}, err
	}
	var placement SessionPlacementDoc
	if err := r.pinSessionFence(ctx, tx, d+":placement", "session_placement", &placement); err != nil {
		return Event{}, err
	}
	doc.Revision = prior.ID
	requirement := doc.SandboxRequirement
	if err := patch.Apply(doc, sharing, placement); err != nil {
		return Event{}, err
	}
	if doc.SessionID != patch.Key || doc.SandboxRequirement != requirement {
		return Event{}, errors.New("session identity and sandbox requirement are immutable")
	}
	return prior, nil
}

func (s *sessionAuthority) signal() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

type SessionChange struct {
	SessionKey string `json:"sessionKey"`
	Revision   string `json:"revision"`
	Reason     string `json:"reason"`
}

// RunSessionOutbox drains at startup and on commits. A failed delivery remains
// pending for the next trigger. Relay redelivery uses the exact same event ID;
// gateway subscribers can deduplicate by sessionKey and revision.
func (r *DocsRepository) RunSessionOutbox(ctx context.Context, notify func(SessionChange), report func(error)) {
	if r.sessions == nil {
		return
	}
	r.sessions.signal()
	for {
		select {
		case <-ctx.Done():
			return
		case <-r.sessions.wake:
			if err := r.drainSessionOutbox(ctx, notify); err != nil && ctx.Err() == nil {
				report(err)
			}
		}
	}
}

func (r *DocsRepository) drainSessionOutbox(ctx context.Context, notify func(SessionChange)) error {
	s := r.sessions
	s.drainMu.Lock()
	defer s.drainMu.Unlock()
	for {
		var seq int64
		var raw []byte
		var key string
		err := s.db.QueryRowContext(ctx, `SELECT seq, event, notify_key FROM session_outbox ORDER BY seq LIMIT 1`).Scan(&seq, &raw, &key)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		var event Event
		if err := json.Unmarshal(raw, &event); err != nil {
			return err
		}
		if err := s.projection.publishSessionProjection(ctx, event); err != nil {
			return err
		}
		if key != "" {
			notify(SessionChange{SessionKey: key, Revision: event.ID, Reason: "patch"})
		}
		if _, err := s.db.ExecContext(ctx, `DELETE FROM session_outbox WHERE seq = ?`, seq); err != nil {
			return err
		}
	}
}
