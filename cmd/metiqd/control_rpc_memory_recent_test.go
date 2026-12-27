package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"metiq/internal/gateway/methods"
	"metiq/internal/gateway/protocol"
	"metiq/internal/gateway/sessioncoord"
	gatewayws "metiq/internal/gateway/ws"
	"metiq/internal/memory"
	nostruntime "metiq/internal/nostr/runtime"
	"metiq/internal/store/state"
)

func seedEditorRecord(t *testing.T, b *memory.HybridIndex, owner, agent, id string, updated time.Time, expires *time.Time) {
	t.Helper()
	r := memory.MemoryRecord{ID: id, Scope: "agent", Text: "first line\nsecond line", CreatedAt: updated, UpdatedAt: updated, ValidUntil: expires}
	key, err := (memory.PartitionBinding{OwnerPubKey: owner, AgentID: agent}).Key(r.Scope)
	if err != nil {
		t.Fatal(err)
	}
	actor := memory.GraphActor{ID: "agent:" + agent, AgentID: agent, PartitionKey: key}
	if err := b.WriteMemoryRecord(memory.WithMemoryWriteActor(t.Context(), actor), r); err != nil {
		t.Fatal(err)
	}
}

func TestMemoryRecentPinsWorkspaceBeforeLivePageProof(t *testing.T) {
	graphBackends(t, func(t *testing.T, engine string) {
		h, store, p := memoryEditorFixture(t, engine)
		now := time.Now()
		ctx := gatewayws.ContextWithConnectionID(gatewayws.ContextWithControlPrincipal(t.Context(), p), "recent-workspace")
		ctx = context.WithValue(ctx, memoryRecentCacheKey{}, newMemoryRecentCache(time.Now))
		seedEditorRecord(t, store, p.PubKey, "main", "workspace-record", now, nil)
		row, found, err := store.GetMemoryRecord(ctx, "workspace-record")
		if err != nil || !found {
			t.Fatalf("seed record: found=%v err=%v", found, err)
		}
		in := nostruntime.ControlRPCInbound{Params: []byte(`{"agentId":"main","order":"recent","limit":1}`)}
		checks := 0
		out, err := h.handleMemoryListWithWorkspace(ctx, in, func(cfg state.ConfigDoc, id string) string {
			checks++
			if checks == 2 {
				actor := memory.GraphActor{ID: "operator:fixture", Admin: true, ManualOperator: true, AgentID: id}
				_, retired, err := memory.ForgetMemoryVersion(ctx, store, h.gatewayMemoryAccess(ctx, p, id), actor, row.ID, row.TextRevision())
				if err != nil || !retired {
					t.Fatalf("forget did not retire the head: %v, %v", retired, err)
				}
			}
			return h.memoryWorkspaceID(cfg, id)
		})
		if checks != 2 || out.Result != nil || !errors.Is(err, errMemoryCursorStale) {
			t.Fatalf("stale recent response: checks=%d, payload type=%T, error=%v", checks, out.Result, err)
		}
	})
}

func TestMemoryRecentSnapshot(t *testing.T) {
	for _, name := range []string{"sqlite", "json-fts"} {
		t.Run(name, func(t *testing.T) {
			h, b, admin := memoryEditorFixture(t, name)
			now := time.Now()
			cache := newMemoryRecentCache(func() time.Time { return now })
			ctx := gatewayws.ContextWithConnectionID(context.WithValue(t.Context(), memoryRecentCacheKey{}, cache), "recent")
			oldTime, newTime := now.Add(-time.Hour), now.Add(-time.Minute)
			seedEditorRecord(t, b, admin.PubKey, "main", "oldest", oldTime, nil)
			seedEditorRecord(t, b, admin.PubKey, "main", "tied-1", newTime, nil)
			seedEditorRecord(t, b, admin.PubKey, "main", "tied-2", newTime, nil)
			seedEditorRecord(t, b, admin.PubKey, "other", "invisible", now, nil)
			list := func(c context.Context, p gatewayws.ControlPrincipal, raw string) methods.MemoryListResult {
				t.Helper()
				r, err := memoryEditorCall(c, h, p, methods.MethodMemoryList, raw)
				if err != nil {
					t.Fatal(err)
				}
				return r.(methods.MemoryListResult)
			}
			stale := func(c context.Context, p gatewayws.ControlPrincipal, raw string) {
				t.Helper()
				if _, err := memoryEditorCall(c, h, p, methods.MethodMemoryList, raw); !errors.Is(err, errMemoryCursorStale) {
					t.Fatalf("want stale cursor, got %v", err)
				}
			}
			const firstArgs = `{"agentId":"main","order":"recent","limit":1}`
			args := func(cursor string) string {
				return fmt.Sprintf(`{"agentId":"main","order":"recent","cursor":%q,"limit":1}`, cursor)
			}
			first := list(ctx, admin, firstArgs)
			if len(first.Records) != 1 || first.NextCursor == "" || first.Truncated {
				t.Fatalf("first: %+v", first)
			}
			next := args(first.NextCursor)
			stale(gatewayws.ContextWithConnectionID(ctx, "different"), admin, next)
			otherCaller := admin
			otherCaller.DeviceCredentialID = "different"
			if _, err := memoryEditorCall(ctx, h, otherCaller, methods.MethodMemoryList, next); err == nil || !strings.Contains(err.Error(), "lacks method scope admission") {
				t.Fatalf("a synthetic device principal must not stand in for live scope admission: %v", err)
			}
			// Independently exercise the cursor credential binding after admission.
			in := gatewayControlRPCInbound(otherCaller, protocol.RequestFrame{Method: methods.MethodMemoryList, Params: []byte(next)})
			if _, err := h.handleMemoryList(gatewayws.ContextWithControlPrincipal(ctx, otherCaller), in); !errors.Is(err, errMemoryCursorStale) {
				t.Fatalf("want stale cursor for a different credential, got %v", err)
			}
			stale(ctx, admin, strings.Replace(next, `"recent"`, `"lineage"`, 1))
			stale(ctx, admin, strings.Replace(next, `"main"`, `"other"`, 1))
			second := list(ctx, admin, next)
			third := list(ctx, admin, args(second.NextCursor))
			if len(second.Records) != 1 || len(third.Records) != 1 || third.NextCursor != "" || third.Records[0].ID != "oldest" ||
				first.Records[0].LineageID >= second.Records[0].LineageID || !first.Records[0].UpdatedAt.Equal(second.Records[0].UpdatedAt) ||
				!first.Records[0].UpdatedAt.After(third.Records[0].UpdatedAt) {
				t.Fatalf("recent order: first=%+v second=%+v third=%+v", first, second, third)
			}
			// Cursor stamps observe changes by other producers, not just RPCs.
			seedEditorRecord(t, b, admin.PubKey, "main", "newest", now, nil)
			stale(ctx, admin, next)
			first = list(ctx, admin, firstArgs)
			if len(first.Records) != 1 || first.Records[0].ID != "newest" {
				t.Fatalf("new snapshot did not pick up mutation: %+v", first)
			}
			for i := 0; i < memoryRecentSnapshots; i++ {
				second = list(ctx, admin, firstArgs)
			}
			stale(ctx, admin, args(first.NextCursor))
			_ = list(ctx, admin, args(second.NextCursor))
			now = now.Add(memoryRecentTTL)
			stale(ctx, admin, args(second.NextCursor))

			reader := admin
			reader.Scopes = []string{protocol.MethodScopeOperatorRead}
			first = list(ctx, reader, firstArgs)
			if _, err := h.deps.userProfiles.EnsureForIdentity(strings.Repeat("b", 64)); err != nil {
				t.Fatal(err)
			}
			stale(ctx, reader, args(first.NextCursor))
		})
	}
}

func TestMemoryRecentHiddenCommitsDoNotRefuseCursor(t *testing.T) {
	for _, backend := range []string{"sqlite", "json-fts"} {
		t.Run(backend, func(t *testing.T) {
			h, store, admin := memoryEditorFixture(t, backend)
			reader := admin
			reader.Scopes = []string{protocol.MethodScopeOperatorRead}
			cache := newMemoryRecentCache(time.Now)
			ctx := gatewayws.ContextWithConnectionID(context.WithValue(t.Context(), memoryRecentCacheKey{}, cache), "privacy")
			repo := state.NewDocsRepository(newTestStore(), "memory-recent-privacy")
			const denied = "restricted-session"
			if _, err := repo.PutSession(ctx, denied, state.SessionDoc{Version: 1, SessionID: denied}); err != nil {
				t.Fatal(err)
			}
			if _, err := repo.PutSessionSharing(ctx, denied, state.SessionSharingDoc{SessionID: denied, OwnerSubject: "different-owner", Visibility: sessioncoord.VisibilityDraft}); err != nil {
				t.Fatal(err)
			}
			h.deps.sessionCoordinator = sessioncoord.New(repo, nil)
			now := time.Now().Truncate(time.Second)
			seedEditorRecord(t, store, reader.PubKey, "main", "older", now.Add(-time.Hour), nil)
			seedEditorRecord(t, store, reader.PubKey, "main", "newer", now.Add(-time.Minute), nil)
			const args = `{"agentId":"main","order":"recent","limit":1}`
			first, err := memoryEditorCall(ctx, h, reader, methods.MethodMemoryList, args)
			if err != nil {
				t.Fatal(err)
			}
			token := first.(methods.MemoryListResult).NextCursor
			if token == "" {
				t.Fatal("missing recent cursor")
			}
			next := fmt.Sprintf(`{"agentId":"main","order":"recent","limit":1,"cursor":%q}`, token)
			checkContinues := func(label string) {
				t.Helper()
				r, err := memoryEditorCall(ctx, h, reader, methods.MethodMemoryList, next)
				if err != nil {
					t.Fatalf("%s refused the cursor: %v", label, err)
				}
				page := r.(methods.MemoryListResult)
				if len(page.Records) != 1 || page.Records[0].ID != "older" || page.NextCursor != "" {
					t.Fatalf("%s changed the visible page: %+v", label, page)
				}
			}
			seedEditorRecord(t, store, reader.PubKey, "other", "hidden-partition", now, nil)
			checkContinues("unreadable partition")
			partition, err := (memory.PartitionBinding{OwnerPubKey: reader.PubKey, AgentID: "main"}).Key(memory.MemoryRecordScopeAgent)
			if err != nil {
				t.Fatal(err)
			}
			actor := memory.GraphActor{ID: "agent:main", AgentID: "main", PartitionKey: partition, SessionID: denied}
			if err := store.WriteMemoryRecord(memory.WithMemoryWriteActor(ctx, actor), memory.MemoryRecord{ID: "hidden-record", Text: "restricted", UpdatedAt: now}); err != nil {
				t.Fatal(err)
			}
			stored, ok, err := store.GetMemoryRecord(ctx, "hidden-record")
			if err != nil || !ok || stored.PartitionKey != partition || stored.Source.SessionID != denied {
				t.Fatalf("restricted record fixture: found=%v record=%+v err=%v", ok, stored, err)
			}
			checkContinues("unreadable record in readable partition")

			pinned, err := memoryEditorCall(ctx, h, admin, methods.MethodMemoryPut, `{"agentId":"main","id":"older","text":"first line\nsecond line","pinned":true}`)
			if err != nil || pinned.(methods.MemoryPutResult).Record.ID != "older" || !pinned.(methods.MemoryPutResult).Record.Pinned {
				t.Fatalf("pin fixture must change the record without minting a new ID: %+v, %v", pinned, err)
			}
			if _, err := memoryEditorCall(ctx, h, reader, methods.MethodMemoryList, next); !errors.Is(err, errMemoryCursorStale) {
				t.Fatalf("visible pin should refuse cursor, got %v", err)
			}
			first, err = memoryEditorCall(ctx, h, reader, methods.MethodMemoryList, args)
			if err != nil {
				t.Fatal(err)
			}
			next = fmt.Sprintf(`{"agentId":"main","order":"recent","limit":1,"cursor":%q}`, first.(methods.MemoryListResult).NextCursor)
			seedEditorRecord(t, store, reader.PubKey, "main", "visible-mutation", now, nil)
			if _, err := memoryEditorCall(ctx, h, reader, methods.MethodMemoryList, next); !errors.Is(err, errMemoryCursorStale) {
				t.Fatalf("visible mutation should refuse cursor, got %v", err)
			}
		})
	}
}

func TestMemoryRecentRechecksOutgoingGrant(t *testing.T) {
	h, b, _ := memoryEditorFixture(t, "sqlite")
	cache := newMemoryRecentCache(time.Now)
	ctx := context.WithValue(t.Context(), memoryRecentCacheKey{}, cache)
	base := time.Now().Add(-time.Hour).Truncate(time.Second)
	for i, session := range []string{"tail", "middle", "first"} {
		key, err := (memory.PartitionBinding{SessionID: session}).Key("session")
		if err != nil {
			t.Fatal(err)
		}
		when := base.Add(time.Duration(i) * time.Second)
		record := memory.MemoryRecord{ID: session, Scope: "session", CreatedAt: when, UpdatedAt: when, Text: session, Source: memory.MemorySource{SessionID: session}}
		actor := memory.GraphActor{ID: "agent:main", AgentID: "main", SessionID: session, PartitionKey: key}
		if err := b.WriteMemoryRecord(memory.WithMemoryWriteActor(ctx, actor), record); err != nil {
			t.Fatal(err)
		}
	}
	var revokeOnTail, middleRevoked bool
	access := memory.NewMemoryAccess(memory.AccessBinding{PartitionBinding: memory.PartitionBinding{AgentID: "main"},
		Operator: true, Agents: []string{"main"}, SessionAgent: func(string) string { return "main" },
		SessionAllows: func(_ context.Context, id string) bool {
			if id == "tail" && revokeOnTail {
				middleRevoked = true
			}
			return id != "middle" || !middleRevoked
		}})
	codec, err := memoryCursorCipher()
	if err != nil {
		t.Fatal(err)
	}
	key := []byte("bound to the test socket and caller")
	first, err := h.listRecentMemory(ctx, "fixture", codec, key, nil, 1, memory.GraphRecordFilter{}, access, func() bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	p := first.Result.(methods.MemoryListResult)
	if len(p.Records) != 1 || p.Records[0].ID != "first" || p.NextCursor == "" {
		t.Fatalf("snapshot setup: %+v", p)
	}
	revokeOnTail = true
	if _, err := h.listRecentMemory(ctx, "fixture", codec, key, &p.NextCursor, 1, memory.GraphRecordFilter{}, access, func() bool { return true }); !middleRevoked || !errors.Is(err, errMemoryCursorStale) {
		t.Fatalf("a later authorization check revoked the outgoing grant: revoked=%v err=%v", middleRevoked, err)
	}
}

func seedRecentSQLiteLineages(t *testing.T, path, owner string, start time.Time) {
	t.Helper()
	partition, err := (memory.PartitionBinding{OwnerPubKey: owner, AgentID: "main"}).Key(memory.MemoryRecordScopeAgent)
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	// Populate real current heads in one transaction. The FTS insert trigger
	// still runs, but setup doesn't flush FTS or rebuild the legacy index per row.
	const seq = `WITH RECURSIVE seq(i) AS (VALUES(0) UNION ALL SELECT i+1 FROM seq WHERE i<?1) `
	if _, err := tx.ExecContext(t.Context(), seq+`INSERT INTO memory_lineages(id, partition_key, head_record_id, created_at)
		SELECT printf('lineage-%04d',i), ?2, printf('record-%04d',i), (?3+i)*1000 FROM seq`, memoryRecentEntries, partition, start.Unix()); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(t.Context(), seq+`INSERT INTO memory_records
		(id, lineage_id, partition_key, agent_id, type, scope, text, created_at, updated_at, valid_from)
		SELECT printf('record-%04d',i), printf('lineage-%04d',i), ?2, 'main', 'fact', 'agent', ?4, ?3+i, ?3+i, ?3+i FROM seq`,
		memoryRecentEntries, partition, start.Unix(), "first line\nsecond line"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func TestMemoryRecentTruncatesVisibleLineages(t *testing.T) {
	dir := t.TempDir()
	h, b, admin := memoryEditorFixtureAt(t, "sqlite", dir)
	cache := newMemoryRecentCache(time.Now)
	ctx := gatewayws.ContextWithConnectionID(context.WithValue(t.Context(), memoryRecentCacheKey{}, cache), "large")
	start := time.Now().Add(-time.Hour).Truncate(time.Second)
	seedRecentSQLiteLineages(t, filepath.Join(dir, "backend"), admin.PubKey, start)
	out, err := memoryEditorCall(ctx, h, admin, methods.MethodMemoryList, `{"agentId":"main","order":"recent","limit":2}`)
	if err != nil {
		t.Fatal(err)
	}
	page := out.(methods.MemoryListResult)
	if !page.Truncated || len(page.Records) != 2 || page.NextCursor == "" || page.Records[0].ID != "record-2000" || page.Records[1].ID != "record-1999" {
		t.Fatalf("bounded recent page: %+v", page)
	}
	snapshots := cache.byConn["large"]
	if len(snapshots) != 1 || len(snapshots[0].entries) != 2000 || slices.ContainsFunc(snapshots[0].entries, func(e memoryRecentEntry) bool { return e.version == "record-0000" }) {
		t.Fatalf("snapshot did not keep exactly the newest 2000 visible lineages")
	}
	seedEditorRecord(t, b, admin.PubKey, "main", "new-visible-tail", start.Add(-time.Minute), nil)
	next := fmt.Sprintf(`{"agentId":"main","order":"recent","cursor":%q}`, page.NextCursor)
	if _, err := memoryEditorCall(ctx, h, admin, methods.MethodMemoryList, next); !errors.Is(err, errMemoryCursorStale) {
		t.Fatalf("visible mutation past the paging cap should refuse cursor, got %v", err)
	}
}

func TestMemoryGetHistory(t *testing.T) {
	for _, name := range []string{"sqlite", "json-fts"} {
		t.Run(name, func(t *testing.T) {
			h, b, admin := memoryEditorFixture(t, name)
			ctx := gatewayws.ContextWithConnectionID(t.Context(), "history")
			put := func(raw string) methods.MemoryPutResult {
				t.Helper()
				r, err := memoryEditorCall(ctx, h, admin, methods.MethodMemoryPut, raw)
				if err != nil {
					t.Fatal(err)
				}
				return r.(methods.MemoryPutResult)
			}
			get := func(agent, id, rev string, history bool) map[string]any {
				t.Helper()
				r, err := memoryEditorCall(ctx, h, admin, methods.MethodMemoryGet, fmt.Sprintf(`{"agentId":%q,"reference":{"providerId":"metiq","id":%q,"revision":%q},"from":2,"lines":1,"history":%t}`, agent, id, rev, history))
				if err != nil {
					t.Fatal(err)
				}
				return r.(map[string]any)
			}
			old := put(`{"agentId":"main","text":"first line\nsecond line"}`)
			head := put(fmt.Sprintf(`{"agentId":"main","id":%q,"text":"replacement"}`, old.Record.ID))
			if r := get("main", old.Record.ID, old.Record.Reference.Revision, false); r["status"] != "not_found" {
				t.Fatalf("default read returned superseded body: %v", r)
			}
			if r := get("main", old.Record.ID, old.Record.Reference.Revision, true); r["status"] != "ok" || r["text"] != "second line" {
				t.Fatalf("history did not resolve the exact version and range: %v", r)
			}
			for _, r := range []map[string]any{get("other", old.Record.ID, old.Record.Reference.Revision, true), get("main", old.Record.ID, "stale", true)} {
				if r["status"] != "not_found" {
					t.Fatalf("history leaked invisible/mismatched reference: %v", r)
				}
			}
			expiredAt := time.Now().Add(-time.Hour).Truncate(time.Second)
			seedEditorRecord(t, b, admin.PubKey, "main", "expired", expiredAt.Add(-time.Hour), &expiredAt)
			expired, found, err := b.GetMemoryRecord(ctx, "expired")
			if err != nil || !found {
				t.Fatalf("expired record setup: %v, %v", found, err)
			}
			if curr := get("main", expired.ID, methods.MemoryRecordReference(expired).Revision, false); curr["status"] != "not_found" {
				t.Fatalf("default got expired record: %v", curr)
			}
			if prev := get("main", expired.ID, methods.MemoryRecordReference(expired).Revision, true); prev["status"] != "ok" || prev["text"] != "second line" {
				t.Fatalf("history did not resolve expired record: %v", prev)
			}
			stored, found, err := b.GetMemoryRecord(ctx, head.Record.ID)
			if err != nil || !found {
				t.Fatalf("read head before forget: %v, %v", found, err)
			}
			actor := memory.GraphActor{ID: "operator:fixture", AgentID: "main", Admin: true, PartitionKey: stored.PartitionKey}
			if found, err := b.ForgetMemoryRecord(memory.WithMemoryWriteActor(ctx, actor), head.Record.ID, "local_only"); err != nil || !found {
				t.Fatalf("forget head: %v, %v", found, err)
			}
			if r := get("main", old.Record.ID, old.Record.Reference.Revision, true); r["status"] != "not_found" {
				t.Fatalf("history resurrected forgotten lineage: %v", r)
			}
			h.deps.memoryIndex = nil
			_, err = memoryEditorCall(ctx, h, admin, methods.MethodMemoryGet, `{"agentId":"main","reference":{"providerId":"metiq","id":"old"},"history":true}`)
			if !errors.Is(err, errMemoryEditorUnavailable) || mapGatewayWSError(err).Code != protocol.ErrorCodeUnavailable {
				t.Fatalf("history without authority: %v", err)
			}
		})
	}
}

func TestMemoryEditorTypedWSErrors(t *testing.T) {
	for _, tc := range []struct {
		err          error
		code, detail string
	}{
		{invalidMemoryRequest{errors.New("forbidden text in malformed input")}, protocol.ErrorCodeInvalidRequest, ""},
		{errMemoryEditorForbidden, protocol.ErrorCodeInvalidRequest, "MEMORY_FORBIDDEN"},
		{errMemoryEditorNotFound, protocol.ErrorCodeInvalidRequest, "MEMORY_NOT_FOUND"},
		{errMemoryCursorStale, protocol.ErrorCodeInvalidRequest, "MEMORY_CURSOR_STALE"},
		{errMemoryResourceLimit, protocol.ErrorCodeInvalidRequest, "MEMORY_RESOURCE_LIMIT"},
		{errMemoryEditorUnavailable, protocol.ErrorCodeUnavailable, ""},
	} {
		shape := mapGatewayWSError(fmt.Errorf("wrapped: %w", tc.err))
		if shape.Code != tc.code {
			t.Fatalf("%v: %+v", tc.err, shape)
		}
		details, _ := shape.Details.(map[string]any)
		if tc.detail == "" && shape.Details != nil || tc.detail != "" && details["code"] != tc.detail {
			t.Fatalf("%v: %+v", tc.err, shape)
		}
	}
	shape := mapGatewayWSError(&methods.PreconditionConflictError{Resource: "memory.record", ExpectedEvent: "old", CurrentEvent: "new"})
	details, _ := shape.Details.(map[string]any)
	if shape.Code != protocol.ErrorCodeInvalidRequest || details["resource"] != "memory.record" || details["expected_event"] != "old" || details["current_event"] != "new" {
		t.Fatalf("wrong expected-head conflict details: %+v", shape)
	}
}
