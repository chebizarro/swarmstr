package memory

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"metiq/internal/store/state"
)

type forgetRelayFixture struct {
	inventory, deletes int
	fail               bool
	at                 int64
	sessions           []string
}

func (f *forgetRelayFixture) SessionMemoryAddresses(_ context.Context, sessions []string, _ int64) ([]string, error) {
	f.inventory++
	want := f.sessions
	if want == nil {
		want = []string{"physical", "session"}
	}
	if !reflect.DeepEqual(sessions, want) {
		return nil, errors.New("unexpected session alias inventory")
	}
	return []string{"metiq:mem:erase", "metiq:tx:session:message"}, nil
}
func (f *forgetRelayFixture) DeleteMemoryAddresses(_ context.Context, addresses []string, at int64) error {
	f.deletes++
	if len(addresses) != 2 || (f.at != 0 && f.at != at) {
		return errors.New("deletion manifest changed")
	}
	f.at = at
	if f.fail {
		return errors.New("fixture relay rejected deletion")
	}
	return nil
}

func TestSessionForgetRestartAndReplay(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	jsonPath, sqlPath := filepath.Join(dir, "index.json"), filepath.Join(dir, "index.sqlite")
	open := func() (*HybridIndex, *SQLiteBackend) {
		idx, err := OpenIndex(jsonPath)
		if err != nil {
			t.Fatal(err)
		}
		db, err := OpenSQLiteBackend(sqlPath)
		if err != nil {
			t.Fatal(err)
		}
		store := NewHybridIndex(idx, db)
		if err := RestoreSessionTombstones(store); err != nil {
			t.Fatal(err)
		}
		return store, db
	}
	store, db := open()
	doc := state.MemoryDoc{MemoryID: "erase", SessionID: "session", Text: "forgetneedle memory"}
	other := state.MemoryDoc{MemoryID: "keep", SessionID: "another-agent-session", Text: "forgetneedle remains"}
	addSQLiteFixtureDoc(t, store, doc)
	addSQLiteFixtureDoc(t, store, other)
	if err := store.Save(); err != nil {
		t.Fatal(err)
	}
	if hits := store.SearchSession("session", "forgetneedle", 10); len(hits) != 1 {
		t.Fatalf("before erase: %v", hits)
	}
	if err := db.StoreMemoryEmbedding(ctx, doc.MemoryID, EmbeddingProvider{ID: "fixture", Model: "fixture"}, []float32{1, 2}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.db.Exec(`INSERT INTO embedding_cache(provider,model,provider_key,hash,embedding) VALUES('provider','fixture','key',?,'[1,2]')`, contentHash(doc.Text)); err != nil {
		t.Fatal(err)
	}
	summaryPath, err := SessionMemoryFilePath(dir, "session")
	if err != nil {
		t.Fatal(err)
	}
	// Legacy backfill could attribute the same managed file to a different
	// session. The stable file record ID must also be purged from the JSON fallback.
	store.Index.Add(state.MemoryDoc{MemoryID: StableMemoryRecordID("session-summary", summaryPath), SessionID: "wrong-legacy-attribution", Text: doc.Text})
	if err := writeFileAtomic(summaryPath, []byte(doc.Text), 0600); err != nil {
		t.Fatal(err)
	}
	if n, err := IngestSessionMemoryFiles(sqliteFixtureContext(t, MemoryRecordScopeSession, "session"), store, dir, "session"); err != nil || n != 1 {
		t.Fatalf("summary %d: %v", n, err)
	}
	root := filepath.Join(dir, projectAgentMemoryDirName, "main")
	rec := MemoryRecordFromDoc(doc)
	rec.OriginClass = MemoryOriginOwner
	rec.SessionKind = MemorySessionInteractive
	durable, err := WriteDurableMemoryFile(root, rec)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.repairQueue.EnqueueAdd(doc); err != nil {
		t.Fatal(err)
	}
	req := ForgetSessionRequest{AgentID: "main", Owner: "owner", SessionID: "physical", Aliases: []string{"session"}, Workspaces: []string{dir}}
	relay := &forgetRelayFixture{fail: true}
	first, err := ForgetSession(ctx, store, req, relay)
	if err == nil || first.ID == "" || first.CompletedAt != 0 || relay.inventory != 1 || relay.deletes != 1 {
		t.Fatalf("initial receipt %+v err=%v", first, err)
	}
	for _, p := range []string{summaryPath, durable} {
		if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("artifact %s: %v", p, err)
		}
	}
	for _, table := range []string{"memory_embeddings", "embedding_cache"} {
		var n int
		if err := db.db.QueryRow("SELECT count(*) FROM " + table).Scan(&n); err != nil || n != 0 {
			t.Fatalf("%s count %d: %v", table, n, err)
		}
	}
	if n := store.repairQueue.len(); n != 0 {
		t.Fatalf("repair queue still has %d entries", n)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	store, db = open()
	defer db.Close()
	if !SessionForgotten(store, "session") || !SessionForgotten(db, "physical") {
		t.Fatal("tombstone did not survive restart")
	}
	// Live, duplicate, alias, SQLite migration/backfill and late vector writes.
	for i := 0; i < 2; i++ {
		if err := store.AddWithContext(sqliteFixtureContext(t, MemoryRecordScopeSession, "session"), doc); !errors.Is(err, ErrSessionForgotten) {
			t.Fatalf("forgotten replay: %v", err)
		}
	}
	alias := doc
	alias.SessionID = "physical"
	alias.MemoryID = "new-id"
	if err := store.AddWithContext(sqliteFixtureContext(t, MemoryRecordScopeSession, alias.SessionID), alias); !errors.Is(err, ErrSessionForgotten) {
		t.Fatalf("forgotten alias: %v", err)
	}
	if err := WithSessionSourceWrite(store, "session", func() error { t.Fatal("projected forgotten session"); return nil }); !errors.Is(err, ErrSessionForgotten) {
		t.Fatal(err)
	}
	if err := db.StoreMemoryEmbedding(ctx, doc.MemoryID, EmbeddingProvider{ID: "fixture", Model: "fixture"}, []float32{1, 2}); !errors.Is(err, ErrSessionForgotten) {
		t.Fatalf("late vector write: %v", err)
	}
	if err := writeFileAtomic(summaryPath, []byte(doc.Text), 0600); err != nil {
		t.Fatal(err)
	}
	if n, err := IngestSessionMemoryFiles(sqliteFixtureContext(t, MemoryRecordScopeSession, "session"), store, dir, "session"); err != nil || n != 0 {
		t.Fatalf("replayed summary %d: %v", n, err)
	}
	if n, err := db.BackfillUnifiedFromChunks(ctx); err != nil || n != 0 {
		t.Fatalf("backfill %d: %v", n, err)
	}
	if err := db.RebuildFTSIndex(); err != nil {
		t.Fatal(err)
	}
	if got := store.SearchSession("session", "forgetneedle", 20); len(got) != 0 {
		t.Fatalf("forgotten session search: %+v", got)
	}
	if got := store.Search("forgetneedle", 20); len(got) != 1 || got[0].MemoryID != "keep" {
		t.Fatalf("global search: %+v", got)
	}
	if _, found, err := GetMemoryRecord(ctx, store, "erase"); found || err != nil {
		t.Fatalf("exact read found=%v err=%v", found, err)
	}
	wrong := req
	wrong.Owner = "another-owner"
	if _, err := ForgetSession(ctx, store, wrong, relay); err == nil {
		t.Fatal("wrong owner retried receipt")
	}
	relay.fail = false
	done, err := ForgetSession(ctx, store, req, relay)
	if err != nil || done.ID != first.ID || done.CompletedAt == 0 || relay.inventory != 1 || relay.deletes != 2 {
		t.Fatalf("retry receipt %+v err=%v", done, err)
	}
	again, err := ForgetSession(ctx, store, req, relay)
	if err != nil || !reflect.DeepEqual(done, again) || relay.deletes != 2 {
		t.Fatalf("completed replay %+v err=%v", again, err)
	}
}

func TestSessionForgetLocalVector(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	index, err := OpenIndex(filepath.Join(dir, "index.json"))
	if err != nil {
		t.Fatal(err)
	}
	backend, err := OpenLanceDBBackendWithProvider(filepath.Join(dir, "vectors.json"), StaticMemoryEmbeddingProvider{})
	if err != nil {
		t.Fatal(err)
	}
	store := NewHybridIndex(index, backend)
	forgotten := state.MemoryDoc{MemoryID: "erase", SessionID: "session", Text: "vector old"}
	store.Add(forgotten)
	store.Add(state.MemoryDoc{MemoryID: "keep", SessionID: "other", Text: "vector keep"})
	if backend.Count() != 2 {
		t.Fatal("vector setup")
	}
	relay := &forgetRelayFixture{}
	receipt, err := ForgetSession(ctx, store, ForgetSessionRequest{SessionID: "physical", AgentID: "main", Owner: "owner", Aliases: []string{"session"}}, relay)
	if err != nil || receipt.CompletedAt == 0 {
		t.Fatalf("receipt %+v: %v", receipt, err)
	}
	store.Add(forgotten)
	reopened, err := OpenLanceDBBackendWithProvider(filepath.Join(dir, "vectors.json"), StaticMemoryEmbeddingProvider{})
	if err != nil {
		t.Fatal(err)
	}
	if reopened.Count() != 1 || len(reopened.ListSession("session", 10)) != 0 {
		t.Fatal("vector projection survived")
	}
}

func TestStandingIntentScopeAndAtomicClaim(t *testing.T) {
	path := filepath.Join(t.TempDir(), "index.json")
	idx, err := OpenIndex(path)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	scope := IntentScope{Agent: "main", Conversation: "dm", Sender: "owner"}
	if _, err := ArmStandingIntent(idx, scope, "reminder", "release notes", "Mention the checklist", now, time.Hour, time.Minute, 2); err != nil {
		t.Fatal(err)
	}
	for _, wrong := range []IntentScope{{"main", "dm", "other"}, {"main", "other", "owner"}, {"other", "dm", "owner"}} {
		if got, err := ClaimStandingIntents(idx, wrong, "evt", "release notes", now); err != nil || len(got) != 0 {
			t.Fatalf("scope leaked %v %v", got, err)
		}
	}
	claims := make(chan int, 16)
	for range cap(claims) {
		go func() {
			got, err := ClaimStandingIntents(idx, scope, "evt", "Release notes", now)
			if err != nil {
				t.Error(err)
			}
			claims <- len(got)
		}()
	}
	n := 0
	for range cap(claims) {
		n += <-claims
	}
	if n != 1 {
		t.Fatalf("concurrent fires=%d", n)
	}
	idx, err = OpenIndex(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, probe := range []struct {
		id   string
		at   time.Time
		want int
	}{
		{"cooldown", now.Add(30 * time.Second), 0}, {"evt", now.Add(time.Minute), 0},
		{"next", now.Add(time.Minute), 1}, {"exhausted", now.Add(2 * time.Minute), 0},
	} {
		if got, err := ClaimStandingIntents(idx, scope, probe.id, "release notes", probe.at); err != nil || len(got) != probe.want {
			t.Fatalf("%s = %v err=%v", probe.id, got, err)
		}
	}
	if _, err := ArmStandingIntent(idx, scope, "expired", "release", "Do not remind", now, time.Minute, time.Minute, 1); err != nil {
		t.Fatal(err)
	}
	if got, err := ClaimStandingIntents(idx, scope, "expired-turn", "release", now.Add(time.Minute)); err != nil || len(got) != 0 {
		t.Fatalf("expiry: %v %v", got, err)
	}
	if _, err := ArmStandingIntent(idx, scope, "cancel", "release", "Do not remind", now, time.Hour, time.Minute, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := CancelStandingIntent(idx, scope, "cancel"); err != nil {
		t.Fatal(err)
	}
	if got, err := ClaimStandingIntents(idx, scope, "cancelled-turn", "release", now.Add(2*time.Minute)); err != nil || len(got) != 0 {
		t.Fatalf("cancel: %v %v", got, err)
	}
}
