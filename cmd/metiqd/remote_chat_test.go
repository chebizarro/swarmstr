package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	nostr "fiatjaf.com/nostr"
	"fiatjaf.com/nostr/nip59"

	"metiq/internal/agent"
	nostruntime "metiq/internal/nostr/runtime"
	"metiq/internal/store/state"
	"metiq/internal/testutil"
)

func remoteChatFixture(t *testing.T) (*remoteChatDaemon, *state.DocsRepository, nostr.Event, nostr.Keyer, string) {
	t.Helper()
	ctx := t.Context()
	server, client := testutil.NewTestKeyPair(t), testutil.NewTestKeyPair(t)
	root := filepath.Join(t.TempDir(), "metiq-parity-agent=w3-relay-chat")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "receipts.sqlite")
	db, err := openRemoteChatReceipts(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	repo := state.NewDocsRepository(newTestStore(), server.PublicKey.Hex())
	if _, err := repo.PutSession(ctx, "session-a", state.SessionDoc{SessionID: "session-a"}); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.PutSessionPlacement(ctx, "session-a", state.SessionPlacementDoc{OwnerSubject: "operator-device"}); err != nil {
		t.Fatal(err)
	}
	cfg := remoteChatConfig{Grants: map[string]map[string]string{client.PublicKey.Hex(): {"session-a": "operator-device"}}}
	daemon := &remoteChatDaemon{db: db, authorize: remoteChatAuthorizer(cfg, repo), transport: nostruntime.RemoteChatTransport{Keyer: server.Keyer, PubKey: server.PublicKey}}
	evt := nostr.Event{PubKey: client.PublicKey, Kind: nostruntime.KindRemoteChatInput, CreatedAt: nostr.Now(), Tags: nostr.Tags{{"p", server.PublicKey.Hex()}}, Content: `{"v":1,"message_id":"m-1","session":"session-a","text":"hi"}`}
	evt.ID = evt.GetID()
	return daemon, repo, evt, client.Keyer, path
}

func TestRemoteChatDuplicateIngress(t *testing.T) {
	d, _, evt, client, path := remoteChatFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	begun, finish := make(chan struct{}), make(chan struct{})
	calls := 0
	d.run = func(ctx context.Context, turn agent.Turn, _ func(string)) (agent.ProviderResult, error) {
		calls++
		if turn.UserText != "hi" || turn.SessionID != "session-a" || len(turn.Tools) != 0 || turn.Executor != nil || len(turn.History) != 0 {
			t.Errorf("unexpected turn: %+v", turn)
		}
		close(begun)
		select {
		case <-finish:
			return agent.ProviderResult{Text: "reply"}, nil
		case <-ctx.Done():
			return agent.ProviderResult{}, ctx.Err()
		}
	}
	var terminal nostr.Event
	transient := errors.New("relay OK false")
	d.publish = func(ctx context.Context, recipient nostr.PubKey, wrap nostr.Event) error {
		rumor, err := nip59.GiftUnwrap(wrap, func(other nostr.PubKey, ct string) (string, error) { return client.Decrypt(ctx, ct, other) })
		if err != nil {
			return err
		}
		if recipient != evt.PubKey || rumor.PubKey != d.transport.PubKey || rumor.Kind != nostruntime.KindRemoteChatRun {
			t.Errorf("unexpected output")
		}
		var run nostruntime.RemoteChatRun
		if err := json.Unmarshal([]byte(rumor.Content), &run); err != nil {
			return err
		}
		if run.State != "final" {
			return nil
		}
		if run.Text != "reply" || run.Sequence <= 1 || run.MessageID != "m-1" {
			t.Errorf("terminal: %+v", run)
		}
		terminal = wrap
		return transient
	}
	result := make(chan error, 1)
	go func() { result <- d.accept(ctx, evt) }()
	defer func() { cancel(); <-result }()
	select {
	case <-begun:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if err := d.accept(ctx, evt); err != nil {
		t.Fatal(err)
	}
	retry := evt
	retry.CreatedAt++
	retry.ID = retry.GetID()
	if err := d.accept(ctx, retry); err != nil {
		t.Fatal(err)
	}
	close(finish)
	err := <-result
	close(result)
	if !errors.Is(err, transient) {
		t.Fatalf("first delivery: %v", err)
	}
	if calls != 1 || !terminal.CheckID() {
		t.Fatalf("generation calls=%d, terminal id=%v", calls, terminal.ID)
	}
	if err := d.db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := openRemoteChatReceipts(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	d.db = reopened
	recovered := 0
	d.publish = func(_ context.Context, _ nostr.PubKey, out nostr.Event) error {
		if out.ID != terminal.ID {
			t.Errorf("recovery changed event id")
		}
		recovered++
		return nil
	}
	if err := d.recoverTerminals(ctx); err != nil {
		t.Fatal(err)
	}
	if err := d.recoverTerminals(ctx); err != nil {
		t.Fatal(err)
	}
	if err := d.accept(ctx, retry); err != nil {
		t.Fatal(err)
	}
	if calls != 1 || recovered != 1 {
		t.Fatalf("calls=%d recovery=%d", calls, recovered)
	}
}

func TestRemoteChatRecoveryLeavesAmbiguousRunPending(t *testing.T) {
	d, _, evt, _, path := remoteChatFixture(t)
	ctx := t.Context()
	_, err := d.db.Exec(`INSERT INTO relay_chat_v1 (rumor_id,sender,session,message_id,run_id,accepted) VALUES(?,?,?,?,?,?)`, evt.ID.Hex(), evt.PubKey.Hex(), "session-a", "m-1", "pending-run", time.Now().Unix())
	if err != nil {
		t.Fatal(err)
	}
	if err := d.db.Close(); err != nil {
		t.Fatal(err)
	}
	d.db, err = openRemoteChatReceipts(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.db.Close()
	// Neither runner nor publisher exists: this receipt cannot be retried or
	// projected as a terminal without authoritative output.
	if err := d.recoverTerminals(ctx); err != nil {
		t.Fatal(err)
	}
	if err := d.accept(ctx, evt); err != nil {
		t.Fatal(err)
	}
}

func TestRemoteChatRejectsUnauthorizedSender(t *testing.T) {
	d, repo, evt, _, _ := remoteChatFixture(t)
	ctx := t.Context()
	outsider := testutil.NewTestKeyPair(t)
	forged := evt
	forged.PubKey = outsider.PublicKey
	forged.ID = forged.GetID()
	if err := d.accept(ctx, forged); !errors.Is(err, errRemoteChatUnauthorized) {
		t.Fatalf("unpaired sender: %v", err)
	}
	if _, err := repo.PutSessionSharing(ctx, "session-a", state.SessionSharingDoc{OwnerSubject: "another-owner"}); err != nil {
		t.Fatal(err)
	}
	if err := d.accept(ctx, evt); !errors.Is(err, errRemoteChatUnauthorized) {
		t.Fatalf("paired but not owner: %v", err)
	}
	var count int
	if err := d.db.QueryRow(`SELECT COUNT(*) FROM relay_chat_v1`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("unauthorized acceptance count=%d err=%v", count, err)
	}
}
