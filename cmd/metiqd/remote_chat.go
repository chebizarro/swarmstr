package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	nostr "fiatjaf.com/nostr"
	"github.com/google/uuid"
	_ "modernc.org/sqlite"

	"metiq/internal/agent"
	"metiq/internal/nostr/nostrhex"
	nostruntime "metiq/internal/nostr/runtime"
	"metiq/internal/store/state"
)

const remoteChatReceiptRetention = 7 * 24 * time.Hour

var errRemoteChatUnauthorized = errors.New("remote chat: sender not authorized for session")

type remoteChatDaemon struct {
	db        *sql.DB
	transport nostruntime.RemoteChatTransport
	authorize func(context.Context, nostr.PubKey, string) error
	run       func(context.Context, agent.Turn, func(string)) (agent.ProviderResult, error)
	publish   func(context.Context, nostr.PubKey, nostr.Event) error
}

func openRemoteChatReceipts(path string) (*sql.DB, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err = f.Close(); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err = db.Exec(`CREATE TABLE IF NOT EXISTS relay_chat_v1 (
  rumor_id TEXT NOT NULL UNIQUE, sender TEXT NOT NULL, session TEXT NOT NULL,
  message_id TEXT NOT NULL, run_id TEXT PRIMARY KEY, accepted INTEGER NOT NULL,
  terminal BLOB, published INTEGER NOT NULL DEFAULT 0,
  UNIQUE(sender,session,message_id)
 )`); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

func pruneRemoteChatReceipts(ctx context.Context, db *sql.DB) error {
	_, err := db.ExecContext(ctx, `DELETE FROM relay_chat_v1 WHERE accepted < ?`, time.Now().Add(-remoteChatReceiptRetention).Unix())
	return err
}

// accept consumes only an authenticated input from RemoteChatTransport. The
// durable INSERT is acceptance: a crash before or during generation never
// re-executes an ambiguous accepted turn. The relay's OK is unrelated to it.
func (d *remoteChatDaemon) accept(ctx context.Context, rumor nostr.Event) error {
	in, err := nostruntime.DecodeRemoteChatInput(rumor.Content)
	if err != nil {
		return err
	}
	if err := d.authorize(ctx, rumor.PubKey, in.Session); err != nil {
		return err
	}
	if err := pruneRemoteChatReceipts(ctx, d.db); err != nil {
		return err
	}
	id := uuid.NewString()
	receipt, err := d.db.ExecContext(ctx, `INSERT INTO relay_chat_v1 (rumor_id,sender,session,message_id,run_id,accepted) VALUES(?,?,?,?,?,?) ON CONFLICT DO NOTHING`, rumor.ID.Hex(), rumor.PubKey.Hex(), in.Session, in.MessageID, id, time.Now().Unix())
	if err != nil {
		return err
	}
	rows, err := receipt.RowsAffected()
	if err != nil {
		return err
	}
	if rows == 0 {
		return nil
	}

	run := nostruntime.RemoteChatRun{Version: nostruntime.RemoteChatVersion, MessageID: in.MessageID, Session: in.Session, RunID: id}
	runCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	// Best-effort snapshots have a single pending slot. A slow relay never
	// blocks a provider token callback or accumulates a token queue.
	snapshots := make(chan nostruntime.RemoteChatRun, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for snapshot := range snapshots {
			if runCtx.Err() != nil {
				return
			}
			if err := d.authorize(runCtx, rumor.PubKey, in.Session); err != nil {
				return
			}
			wrap, err := d.transport.WrapRun(runCtx, rumor.PubKey, snapshot)
			if err == nil {
				err = d.publish(runCtx, rumor.PubKey, wrap)
			}
			if err != nil && runCtx.Err() == nil && d.transport.OnError != nil {
				d.transport.OnError(err)
			}
		}
	}()
	var mu sync.Mutex
	var text string
	var last time.Time
	var stopped, truncated bool
	offer := func(state string) {
		run.Sequence++
		run.State, run.Text = state, text
		select {
		case <-snapshots:
		default:
		}
		snapshots <- run
	}
	offer("status")
	result, runErr := d.generate(runCtx, agent.Turn{SessionID: in.Session, TurnID: id, UserText: in.Text, MaxOutputTokens: 1024}, func(chunk string) {
		mu.Lock()
		defer mu.Unlock()
		if stopped {
			return
		}
		if truncated || chunk == "" {
			return
		}
		chunk = strings.ToValidUTF8(chunk, "\uFFFD")
		remaining := nostruntime.RemoteChatTextBytes - len(text)
		truncated = len(chunk) >= remaining
		text += remoteChatBoundText(chunk, remaining)
		if time.Since(last) >= 100*time.Millisecond {
			offer("delta")
			last = time.Now()
		}
	})
	mu.Lock()
	stopped = true
	close(snapshots)
	run.Sequence++
	run.State, run.Text = "final", remoteChatBoundText(result.Text, nostruntime.RemoteChatTextBytes)
	switch {
	case errors.Is(runErr, context.Canceled) || errors.Is(runCtx.Err(), context.Canceled):
		run.State, run.Text = "aborted", ""
	case runErr != nil || runCtx.Err() != nil || len(result.ToolCalls) != 0 || len(result.ToolTraces) != 0:
		run.State, run.Text = "error", ""
	}
	mu.Unlock()
	cancel()
	<-done

	// Persist the exact encrypted terminal before dispatch, with no recoverable
	// plaintext in the receipt DB. Cancellation must not lose the first terminal.
	persistCtx, stopPersist := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer stopPersist()
	wrap, err := d.transport.WrapRun(persistCtx, rumor.PubKey, run)
	if err != nil {
		return err
	}
	terminal, err := json.Marshal(wrap)
	if err != nil {
		return err
	}
	if _, err := d.db.ExecContext(persistCtx, `UPDATE relay_chat_v1 SET terminal=? WHERE run_id=? AND terminal IS NULL`, terminal, id); err != nil {
		return err
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return d.deliver(ctx, rumor.PubKey, in.Session, id, wrap)
}

func (d *remoteChatDaemon) generate(ctx context.Context, turn agent.Turn, delta func(string)) (out agent.ProviderResult, err error) {
	defer func() {
		if recover() != nil {
			err = fmt.Errorf("remote chat provider panicked")
		}
	}()
	return d.run(ctx, turn, delta)
}

func remoteChatBoundText(text string, limit int) string {
	text = strings.ToValidUTF8(text, "\uFFFD")
	if len(text) > limit {
		for limit > 0 && !utf8.RuneStart(text[limit]) {
			limit--
		}
		text = text[:limit]
	}
	return text
}

func (d *remoteChatDaemon) deliver(ctx context.Context, recipient nostr.PubKey, session, id string, wrap nostr.Event) error {
	if err := d.authorize(ctx, recipient, session); err != nil {
		return err
	}
	if err := d.publish(ctx, recipient, wrap); err != nil {
		return err
	}
	_, err := d.db.ExecContext(ctx, `UPDATE relay_chat_v1 SET published=1 WHERE run_id=?`, id)
	return err
}

func (d *remoteChatDaemon) recoverTerminals(ctx context.Context) error {
	if err := pruneRemoteChatReceipts(ctx, d.db); err != nil {
		return err
	}
	// Keyset traversal drains persisted work once at startup. Do not keep a
	// query open during network I/O or revisit failed rows in a polling loop.
	cursor := ""
	var failures error
	for ctx.Err() == nil {
		var id, sender, session string
		var terminal []byte
		err := d.db.QueryRowContext(ctx, `SELECT run_id,sender,session,terminal FROM relay_chat_v1 WHERE run_id>? AND terminal IS NOT NULL AND published=0 AND accepted>=? ORDER BY run_id LIMIT 1`, cursor, time.Now().Add(-24*time.Hour).Unix()).Scan(&id, &sender, &session, &terminal)
		if errors.Is(err, sql.ErrNoRows) {
			return failures
		}
		if err != nil {
			return errors.Join(failures, err)
		}
		cursor = id
		pk, err := nostrhex.PubKey(sender)
		if err != nil {
			return err
		}
		var wrap nostr.Event
		if err := json.Unmarshal(terminal, &wrap); err != nil {
			return err
		}
		if err := d.deliver(ctx, pk, session, id, wrap); err != nil && !errors.Is(err, errRemoteChatUnauthorized) {
			failures = errors.Join(failures, err)
		}
	}
	return errors.Join(failures, ctx.Err())
}

// Grants are provisioned locally, never by discovery or by a relay message.
// Each client key maps to the exact durable owner subject for its allowed sessions.
type remoteChatConfig struct {
	Relays []string                     `json:"relays"`
	Grants map[string]map[string]string `json:"grants"`
}

func remoteChatAuthorizer(cfg remoteChatConfig, repo *state.DocsRepository) func(context.Context, nostr.PubKey, string) error {
	return func(ctx context.Context, sender nostr.PubKey, session string) error {
		subject := cfg.Grants[sender.Hex()][session]
		if subject == "" {
			return errRemoteChatUnauthorized
		}
		if _, err := repo.GetSession(ctx, session); err != nil {
			return errRemoteChatUnauthorized
		}
		sharing, err := repo.GetSessionSharing(ctx, session)
		if err != nil && !errors.Is(err, state.ErrNotFound) {
			return err
		}
		owner := strings.TrimSpace(sharing.OwnerSubject)
		if owner == "" {
			placement, err := repo.GetSessionPlacement(ctx, session)
			if err != nil {
				return errRemoteChatUnauthorized
			}
			owner = strings.TrimSpace(placement.OwnerSubject)
		}
		if owner != subject {
			return errRemoteChatUnauthorized
		}
		return nil
	}
}

func startRemoteChat(ctx context.Context, keyer nostr.Keyer, repo *state.DocsRepository) (func(), error) {
	path := os.Getenv("METIQ_REMOTE_CHAT_CONFIG")
	if path == "" {
		return func() {}, nil
	}
	if !nostruntime.RemoteChatKindsRegistered {
		return nil, fmt.Errorf("remote chat v1 disabled: Cascadia rumor kinds not registered")
	}
	if keyer == nil || repo == nil {
		return nil, fmt.Errorf("remote chat requires daemon identity and session repository")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	d := json.NewDecoder(io.LimitReader(f, 64<<10))
	d.DisallowUnknownFields()
	var cfg remoteChatConfig
	if err := d.Decode(&cfg); err != nil {
		return nil, err
	}
	if err := d.Decode(new(any)); err != io.EOF {
		return nil, fmt.Errorf("invalid trailing remote chat configuration")
	}
	if len(cfg.Relays) == 0 || len(cfg.Relays) > 4 || len(cfg.Grants) == 0 {
		return nil, fmt.Errorf("remote chat requires 1–4 approved relays and explicit grants")
	}
	provider, err := agent.NewProviderFromEnv()
	if err != nil {
		return nil, err
	}
	pub, err := keyer.GetPublicKey(ctx)
	if err != nil {
		return nil, err
	}
	relays, err := nostruntime.SelectRemoteChatRelays(ctx, keyer, cfg.Relays, pub)
	if err != nil {
		return nil, err
	}
	db, err := openRemoteChatReceipts(filepath.Join(filepath.Dir(path), "remote-chat-v1.sqlite"))
	if err != nil {
		return nil, err
	}
	svc := &remoteChatDaemon{db: db, authorize: remoteChatAuthorizer(cfg, repo), transport: nostruntime.RemoteChatTransport{Keyer: keyer, PubKey: pub, OnError: func(e error) { log.Printf("remote chat: %v", e) }}, run: func(ctx context.Context, turn agent.Turn, delta func(string)) (agent.ProviderResult, error) {
		if stream, ok := provider.(agent.StreamingProvider); ok {
			return stream.Stream(ctx, turn, delta)
		}
		return provider.Generate(ctx, turn)
	}}
	type route struct {
		relays  []string
		expires time.Time
	}
	var routesMu sync.Mutex
	routes := make(map[nostr.PubKey]route)
	svc.publish = func(ctx context.Context, recipient nostr.PubKey, evt nostr.Event) error {
		routesMu.Lock()
		cached := routes[recipient]
		routesMu.Unlock()
		if time.Now().After(cached.expires) {
			targets, err := nostruntime.SelectRemoteChatRelays(ctx, keyer, cfg.Relays, recipient)
			if err != nil {
				return err
			}
			cached = route{targets, time.Now().Add(5 * time.Minute)}
			routesMu.Lock()
			routes[recipient] = cached
			routesMu.Unlock()
		}
		return nostruntime.PublishRemoteChatWrap(ctx, keyer, cached.relays, evt)
	}
	child, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Go(func() {
		if err := svc.recoverTerminals(child); err != nil && child.Err() == nil {
			svc.transport.OnError(err)
		}
	})
	for _, relay := range relays {
		wg.Go(func() { svc.transport.ServeRelay(child, relay, svc.accept) })
	}
	return func() { cancel(); wg.Wait(); db.Close() }, nil
}
