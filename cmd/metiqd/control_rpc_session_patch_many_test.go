package main

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"metiq/internal/gateway/methods"
	"metiq/internal/gateway/sessioncoord"
	nostruntime "metiq/internal/nostr/runtime"
	"metiq/internal/store/state"
)

func patchManyRepo(t *testing.T) *state.DocsRepository {
	t.Helper()
	relay := newLocalNostrRelay(t)
	t.Cleanup(relay.Close)
	keyer := newMainTestKeyer(t)
	store, err := state.NewNostrStore(keyer, []string{relay.URL()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	pub, err := keyer.GetPublicKey(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	repo := state.NewDocsRepository(store, pub.Hex())
	if err := repo.OpenSessionAuthority(context.Background(), filepath.Join(t.TempDir(), "sessions.sqlite")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := repo.CloseSessionAuthority(); err != nil {
			t.Error(err)
		}
	})
	for _, key := range []string{"a", "b"} {
		if _, err := repo.PutSession(context.Background(), key, state.SessionDoc{Version: 1, SessionID: key}); err != nil {
			t.Fatal(err)
		}
	}
	return repo
}

func TestPatchManyAtomicOnConflict(t *testing.T) {
	repo := patchManyRepo(t)
	caller := strings.Repeat("a", 64)
	cfg := minimalOpenCfg()
	cfg.Control.Admins = []state.ControlAdmin{{PubKey: caller}}
	h := newControlRPCHandler(controlRPCDeps{configState: newRuntimeConfigStore(cfg), docsRepo: repo, sessionCoordinator: sessioncoord.New(repo, nil)})
	ctx := principalCtx(context.Background(), "alice", "operator.write")
	run := func(a, b string) []sessionPatchOutcome {
		t.Helper()
		raw, err := json.Marshal(map[string]any{"targets": []map[string]string{{"key": "a", "expectedLifecycleRevision": a}, {"key": "b", "expectedLifecycleRevision": b}}, "patch": map[string]any{"label": "patched"}})
		if err != nil {
			t.Fatal(err)
		}
		result, err := h.Handle(ctx, nostruntime.ControlRPCInbound{Method: methods.MethodSessionsPatchMany, Params: raw, Authenticated: true, FromPubKey: caller})
		if err != nil {
			t.Fatal(err)
		}
		return result.Result.(map[string]any)["outcomes"].([]sessionPatchOutcome)
	}
	snapshot := func(key string) state.SessionDoc {
		t.Helper()
		doc, err := repo.GetSession(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
		return doc
	}
	a, b := snapshot("a"), snapshot("b")
	outcome := run(a.Revision, "stale")
	if outcome[0].OK || outcome[1].OK || outcome[0].Error == nil || outcome[1].Error == nil || outcome[1].Error.Details.(map[string]any)["reason"] != "session-changed" {
		t.Fatalf("outcomes = %+v", outcome)
	}
	if snapshot("a").Revision != a.Revision || snapshot("b").Revision != b.Revision {
		t.Fatal("conflict changed authoritative state")
	}
	if _, err := repo.PutSessionSharing(ctx, "b", state.SessionSharingDoc{SessionID: "b", OwnerSubject: "bob", Visibility: sessioncoord.VisibilityDraft}); err != nil {
		t.Fatal(err)
	}
	outcome = run(a.Revision, b.Revision)
	if outcome[0].OK || outcome[1].OK || outcome[1].Error == nil || outcome[1].Error.Details.(map[string]any)["reason"] != "forbidden" {
		t.Fatalf("outcomes = %+v", outcome)
	}
	if snapshot("a").Revision != a.Revision || snapshot("b").Revision != b.Revision {
		t.Fatal("authorization failure changed authoritative state")
	}
	if _, err := repo.PutSessionSharing(ctx, "b", state.SessionSharingDoc{SessionID: "b", OwnerSubject: "alice", Visibility: sessioncoord.VisibilityDraft}); err != nil {
		t.Fatal(err)
	}
	outcome = run(a.Revision, b.Revision)
	if !outcome[0].OK || !outcome[1].OK || snapshot("a").Meta["label"] != "patched" || snapshot("b").Meta["label"] != "patched" {
		t.Fatalf("outcomes = %+v", outcome)
	}
	if _, err := repo.PutSession(ctx, "a", a); !errors.Is(err, state.ErrSessionRevisionConflict) {
		t.Fatalf("stale single writer returned %v", err)
	}
}
