package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"
	"metiq/internal/config"
	"metiq/internal/gateway/methods"
	"metiq/internal/nostr/relaypool"
	nostruntime "metiq/internal/nostr/runtime"
	"metiq/internal/store/state"
)

type projectionLink struct{ up bool }
type projectionOutcome struct {
	id                 string
	accepted, rejected bool
}
type projectionFixture struct {
	links    chan projectionLink
	heads    chan error
	outcomes chan projectionOutcome
	sent     chan state.ConfigDoc
}

const projectionFixtureRelay = "wss://relay.example"

func (f projectionFixture) WatchConfigRelays(ctx context.Context, signal func(string, bool)) {
	for {
		select {
		case <-ctx.Done():
			return
		case link := <-f.links:
			signal(projectionFixtureRelay, link.up)
		}
	}
}
func (f projectionFixture) ConfigProjectionHead(ctx context.Context, _ string) (state.ConfigDoc, state.Event, error) {
	select {
	case err := <-f.heads:
		return state.ConfigDoc{}, state.Event{}, err
	case <-ctx.Done():
		return state.ConfigDoc{}, state.Event{}, ctx.Err()
	}
}
func (f projectionFixture) PublishConfigProjection(ctx context.Context, doc state.ConfigDoc, _ []string, _ int64, progress func(state.Event, bool) bool) (state.Event, bool, bool, error) {
	if !progress(state.Event{ID: "in-flight", CreatedAt: 10}, false) {
		return state.Event{}, false, false, nil
	}
	select {
	case f.sent <- doc:
	case <-ctx.Done():
		return state.Event{}, false, false, ctx.Err()
	}
	select {
	case outcome := <-f.outcomes:
		var err error
		if outcome.rejected {
			err = errors.New("blocked: fixture rejection")
		}
		event := state.Event{ID: outcome.id, CreatedAt: 10}
		if outcome.accepted {
			progress(event, true)
		}
		return event, outcome.accepted, outcome.rejected, err
	case <-ctx.Done():
		return state.Event{}, false, false, ctx.Err()
	}
}

func sendProjectionTest[T any](t *testing.T, ctx context.Context, ch chan<- T, v T) {
	t.Helper()
	select {
	case ch <- v:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}
func TestConfigAuthorityDoesNotExposeUnsavedAcceptance(t *testing.T) {
	h, _, path := desktopPatchFixture(t)
	a := h.deps.configState.authority
	revision, err := a.commit(h.deps.configState.Get())
	if err != nil {
		t.Fatal(err)
	}
	event := state.Event{ID: "relay-accepted", CreatedAt: 10}
	if !a.updateProjection(revision, event, configPending) {
		t.Fatal("could not record pending event ID")
	}
	if err := os.Remove(a.projectionPath()); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(a.projectionPath(), 0700); err != nil {
		t.Fatal(err)
	}
	if a.updateProjection(revision, event, configAccepted) || a.current.State != configPending || a.current.EventID != event.ID {
		t.Fatalf("failed receipt write changed projection: %+v", a.current)
	}
	if err := os.Remove(a.projectionPath()); err != nil {
		t.Fatal(err)
	}
	if !a.updateProjection(revision, event, configAccepted) {
		t.Fatal("could not save acceptance after recovery")
	}
	doc, meta, err := config.LoadConfigRevision(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := newConfigAuthority(path, doc, meta, "author").current; got.State != configAccepted || got.EventID != event.ID {
		t.Fatalf("acceptance did not survive restart: %+v", got)
	}
}

func TestConfigAuthorityFencesLegacyEventAcrossCrashAndReconnect(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	h, _, path := desktopPatchFixture(t)
	local := h.deps.configState
	initial := local.Get()
	old, err := local.authority.commit(initial)
	if err != nil {
		t.Fatal(err)
	}
	old.State, old.EventID = configAccepted, "legacy-event"
	local.authority.current = old
	if err := writeJSONAtomic0600(local.authority.projectionPath(), old); err != nil {
		t.Fatal(err)
	}
	const change = `[{"path":"storage.encrypt","value":false}]`
	res, err := submitDesktopPatch(h, initial.Hash(), "defer", change)
	if err != nil || !res.Result.(methods.ConfigDesktopPatchResult).OK {
		t.Fatalf("desktop commit: %v", err)
	}
	next := local.Get()
	if next.Hash() == initial.Hash() {
		t.Fatal("desktop edit did not commit")
	}
	// Restart after the config rename, before any publish. The sidecar still
	// belongs to the previous generation and cannot re-authorize its ID.
	loaded, metadata, err := config.LoadConfigRevision(path)
	if err != nil || loaded.Hash() != next.Hash() || metadata.Revision == old.Revision {
		t.Fatalf("reopen committed config: %v", err)
	}
	local.authority = newConfigAuthority(path, loaded, metadata, "author")
	a := local.authority
	legacy := func(id string) error {
		body, _ := json.Marshal(map[string]any{"config": initial, "expected_event": id})
		_, err := h.Handle(ctx, nostruntime.ControlRPCInbound{Internal: true, Method: methods.MethodConfigPut, Params: body})
		return err
	}
	conflict := func(id, want string) {
		t.Helper()
		err := legacy(id)
		var p *methods.PreconditionConflictError
		if !errors.As(err, &p) || want != "" && !strings.Contains(err.Error(), want) || local.Get().Hash() != next.Hash() {
			t.Fatalf("legacy precondition: %v", err)
		}
	}
	conflict(old.EventID, "pending")
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		t.Fatal(err)
	}
	defer watcher.Close()
	if err := watcher.Add(filepath.Dir(path)); err != nil {
		t.Fatal(err)
	}
	awaitState := func(want string) {
		t.Helper()
		for {
			select {
			case event := <-watcher.Events:
				if event.Name != a.projectionPath() {
					continue
				}
				runtimeConfigCommitMu.Lock()
				got := a.current
				runtimeConfigCommitMu.Unlock()
				if got.State == want {
					return
				}
			case <-ctx.Done():
				t.Fatalf("missing projection state %s: %v", want, ctx.Err())
			}
		}
	}
	f := projectionFixture{make(chan projectionLink), make(chan error), make(chan projectionOutcome), make(chan state.ConfigDoc)}
	done := make(chan struct{})
	go func() { defer close(done); a.run(ctx, f) }()
	defer func() { cancel(); <-done }()
	sendProjectionTest(t, ctx, f.links, projectionLink{true})
	sendProjectionTest(t, ctx, f.heads, error(&relaypool.RelayClosedError{Reason: "restricted: fixture"}))
	conflict(old.EventID, "pending")
	// A new generation after CLOSED triggers EOSE/backfill and a new publish.
	sendProjectionTest(t, ctx, f.links, projectionLink{false})
	sendProjectionTest(t, ctx, f.links, projectionLink{true})
	sendProjectionTest(t, ctx, f.heads, state.ErrNotFound)
	requireSent := func() {
		t.Helper()
		select {
		case doc := <-f.sent:
			if doc.Hash() != next.Hash() {
				t.Fatal("projection changed config or secrets")
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	requireSent()
	sendProjectionTest(t, ctx, f.outcomes, projectionOutcome{id: "rejected-event", rejected: true})
	awaitState(configRejected)
	conflict(old.EventID, "rejected")
	if got := readConfigFileDoc(t, path); got.Hash() != next.Hash() {
		t.Fatal("rejection rolled back authority")
	}
	sendProjectionTest(t, ctx, f.links, projectionLink{false})
	sendProjectionTest(t, ctx, f.links, projectionLink{true})
	sendProjectionTest(t, ctx, f.heads, state.ErrNotFound)
	requireSent()
	sendProjectionTest(t, ctx, f.outcomes, projectionOutcome{id: "accepted-event", accepted: true})
	awaitState(configAccepted)
	conflict(old.EventID, "")
	if err := legacy("accepted-event"); err != nil {
		t.Fatalf("matching accepted event failed: %v", err)
	}
	if got := readConfigFileDoc(t, path); got.Hash() != initial.Hash() {
		t.Fatal("matching conditional write did not commit")
	}
}

func TestConfigPutDoesNotOverwriteAnUnobservedExternalEdit(t *testing.T) {
	h, _, path := desktopPatchFixture(t)
	old := h.deps.configState.Get()
	external := old
	external.DM.Policy = "disabled"
	if err := config.WriteConfigFile(path, external); err != nil {
		t.Fatal(err)
	}
	_, err := submitDesktopPatch(h, old.Hash(), "defer", `[{"path":"storage.encrypt","value":false}]`)
	if !errors.Is(err, methods.ErrConfigConflict) || readConfigFileDoc(t, path).Hash() != external.Hash() {
		t.Fatalf("saved file edit was not fenced: %v", err)
	}
	if err := reloadRuntimeConfigFile(t.Context(), path, h.deps.docsRepo, h.deps.configState, normalizeAndValidateRuntimeConfigDoc); err != nil {
		t.Fatal(err)
	}
	if h.deps.configState.Get().Hash() != external.Hash() {
		t.Fatal("external revision not applied")
	}
}

func TestConfigPostRenameSyncErrorDoesNotClaimUnchanged(t *testing.T) {
	h, _, path := desktopPatchFixture(t)
	a := h.deps.configState.authority
	write := a.write
	a.write = func(path string, doc state.ConfigDoc, p config.Projection) error {
		if err := write(path, doc, p); err != nil {
			return err
		}
		return &config.DirectorySyncError{Err: errors.New("fixture fsync failure after rename")}
	}
	old := h.deps.configState.Get()
	res, err := submitDesktopPatch(h, old.Hash(), "defer", `[{"path":"storage.encrypt","value":false}]`)
	if err != nil || readConfigFileDoc(t, path).Hash() != res.Result.(methods.ConfigDesktopPatchResult).Hash || a.current.Hash == old.Hash() {
		t.Fatalf("post-rename outcome: %+v %v", res, err)
	}
}
