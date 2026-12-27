package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"metiq/internal/canvas"
	"metiq/internal/gateway/methods"
	"metiq/internal/gateway/protocol"
	"metiq/internal/gateway/userprofiles"
	gatewayws "metiq/internal/gateway/ws"
	"metiq/internal/memory"
	nostruntime "metiq/internal/nostr/runtime"
	"metiq/internal/store/state"
	"metiq/pkg/metiqclient"
)

func memoryEditorFixture(t *testing.T, name string) (controlRPCHandler, *memory.HybridIndex, gatewayws.ControlPrincipal) {
	t.Helper()
	return memoryEditorFixtureAt(t, name, t.TempDir())
}

func memoryEditorFixtureAt(t *testing.T, name, dir string) (controlRPCHandler, *memory.HybridIndex, gatewayws.ControlPrincipal) {
	t.Helper()
	idx, err := memory.OpenIndex(filepath.Join(dir, "index.json"))
	if err != nil {
		t.Fatal(err)
	}
	store, backend, err := memory.OpenAuthorityStore(t.Context(), idx, name, filepath.Join(dir, "backend"), filepath.Join(dir, "graph.json"), memory.SQLiteRecoveryOptions{BackupEnabledSet: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := store.ClosePortableAuthority(); err != nil {
			t.Error(err)
		}
		if err := backend.Close(); err != nil {
			t.Error(err)
		}
	})

	owner := strings.Repeat("a", 64)
	profiles := userprofiles.NewManager()
	if _, err := profiles.EnsureForIdentity(owner); err != nil {
		t.Fatal(err)
	}
	cfg := minimalOpenCfg()
	cfg.Agents = state.AgentsConfig{{ID: "main"}, {ID: "other"}}
	h := newControlRPCHandler(controlRPCDeps{configState: newRuntimeConfigStore(cfg), userProfiles: profiles, memoryIndex: store})
	p := gatewayws.ControlPrincipal{Authenticated: true, Role: "operator", Method: "nip98", Subject: owner, PubKey: owner, ScopesEnforced: true,
		Scopes: []string{protocol.MethodScopeOperatorRead, protocol.MethodScopeOperatorAdmin}}
	return h, store, p
}

func memoryEditorCall(ctx context.Context, h controlRPCHandler, p gatewayws.ControlPrincipal, method, params string) (any, error) {
	out, err := h.Handle(gatewayws.ContextWithControlPrincipal(ctx, p), gatewayControlRPCInbound(p, protocol.RequestFrame{Method: method, Params: json.RawMessage(params)}))
	return out.Result, err
}

func TestMemoryPutSupersedes(t *testing.T) {
	for _, backend := range []string{"sqlite", "json-fts"} {
		t.Run(backend, func(t *testing.T) { testMemoryPutSupersedes(t, backend) })
	}
}

func testMemoryPutSupersedes(t *testing.T, name string) {
	h, backend, admin := memoryEditorFixture(t, name)
	ctx := gatewayws.ContextWithConnectionID(t.Context(), "editor")
	call := func(raw string) methods.MemoryPutResult {
		t.Helper()
		out, err := memoryEditorCall(ctx, h, admin, methods.MethodMemoryPut, raw)
		if err != nil {
			t.Fatal(err)
		}
		return out.(methods.MemoryPutResult)
	}
	base := call(`{"agentId":"other","text":"First version","tags":["keep"],"durable":true}`)
	initial, found, err := backend.GetMemoryRecord(ctx, base.Record.ID)
	if err != nil || !found || initial.Scope != "agent" || initial.Type != "fact" || initial.Confidence != .75 || initial.Source.Kind != memory.MemorySourceKindManual || initial.Source.Ref != "operator:nip98:"+admin.PubKey {
		t.Fatalf("create: %+v, %t, %v", initial, found, err)
	}
	if base.PreviousID != "" || base.Record.LineageID == "" || base.Record.Confidence != .75 || base.Record.Pinned || !base.Record.Durable || base.Record.Origin != string(memory.MemoryOriginOwner) || base.Record.SourceKind != memory.MemorySourceKindManual || base.Record.Tainted {
		t.Fatalf("create result: %+v", base)
	}
	patch := fmt.Sprintf(`{"agentId":"other","id":%q,"text":"Second version","confidence":0}`, base.Record.ID)
	editor := admin
	editor.Method, editor.Subject, editor.PubKey = "device-token", "editor-device", "editor-device"
	revised, err := memoryEditorCall(ctx, h, editor, methods.MethodMemoryPut, patch)
	if err != nil {
		t.Fatal(err)
	}
	next := revised.(methods.MemoryPutResult)
	if next.PreviousID != base.Record.ID || next.Record.ID == base.Record.ID || next.Record.LineageID != base.Record.LineageID ||
		next.Record.Reference.Revision == base.Record.Reference.Revision || next.Record.Summary != "Second version" || !slices.Equal(next.Record.Tags, []string{"keep"}) {
		t.Fatalf("revision result: %+v", next)
	}
	old, found, err := backend.GetMemoryRecord(ctx, base.Record.ID)
	if err != nil || !found || old.Text != "First version" || old.Source != initial.Source || old.SupersededBy != next.Record.ID {
		t.Fatalf("rewrote predecessor: %+v %t %v", old, found, err)
	}
	pinned := call(fmt.Sprintf(`{"agentId":"other","id":%q,"text":"Second version","pinned":true}`, next.Record.ID))
	head, found, err := backend.GetMemoryRecord(ctx, next.Record.ID)
	if err != nil || !found || pinned.PreviousID != "" || pinned.Record.ID != next.Record.ID || !pinned.Record.Pinned || !pinned.Record.Durable || !head.Pinned || head.Confidence != 0 || head.Metadata["durable"] != true ||
		head.Source.Kind != memory.MemorySourceKindManual || head.Source.Ref != "operator:device-token:editor-device" || !slices.Equal(head.Supersedes, []string{old.ID}) {
		t.Fatalf("pin/provenance: %+v %+v %t %v", pinned, head, found, err)
	}
	_, err = memoryEditorCall(ctx, h, admin, methods.MethodMemoryPut, patch)
	var conflict *methods.PreconditionConflictError
	if !errors.As(err, &conflict) || conflict.Resource != "memory.record" || conflict.ExpectedEvent != old.ID || conflict.CurrentEvent != head.ID {
		t.Fatalf("stale expected version: %v", err)
	}
	for _, raw := range []string{
		fmt.Sprintf(`{"agentId":"main","id":%q,"text":"Denied"}`, head.ID),
		`{"agentId":"other","id":"missing","text":"Denied"}`,
	} {
		if _, err := memoryEditorCall(ctx, h, admin, methods.MethodMemoryPut, raw); !errors.Is(err, errMemoryEditorNotFound) {
			t.Fatalf("invisible target: %v", err)
		}
	}
	if _, err := memoryEditorCall(ctx, h, admin, methods.MethodMemoryPut, `{"agentId":"other","scope":"session","text":"Denied"}`); !errors.Is(err, errMemoryEditorForbidden) {
		t.Fatalf("unbound session create: %v", err)
	}
	if _, err := memoryEditorCall(ctx, h, admin, methods.MethodMemoryPut, fmt.Sprintf(`{"agentId":"other","id":%q,"scope":"user","text":"Denied"}`, head.ID)); !errors.Is(err, memory.ErrGraphInvalid) {
		t.Fatalf("partition mutation: %v", err)
	}
	read := admin
	read.Scopes = []string{protocol.MethodScopeOperatorRead}
	read.ScopesEnforced = false // Handler check still applies.
	if _, err := memoryEditorCall(ctx, h, read, methods.MethodMemoryPut, patch); !errors.Is(err, errMemoryEditorForbidden) {
		t.Fatalf("non-admin write: %v", err)
	}
}

func TestMemoryListHonoursPrivateScope(t *testing.T) {
	for _, backend := range []string{"sqlite", "json-fts"} {
		t.Run(backend, func(t *testing.T) { testMemoryListHonoursPrivateScope(t, backend) })
	}
}

func testMemoryListHonoursPrivateScope(t *testing.T, name string) {
	h, b, admin := memoryEditorFixture(t, name)
	ctx := gatewayws.ContextWithConnectionID(t.Context(), "browser")
	reader := admin
	reader.Scopes = []string{protocol.MethodScopeOperatorRead}
	put := func(raw string) methods.MemoryPutResult {
		t.Helper()
		out, err := memoryEditorCall(ctx, h, admin, methods.MethodMemoryPut, raw)
		if err != nil {
			t.Fatal(err)
		}
		return out.(methods.MemoryPutResult)
	}
	list := func(ctx context.Context, p gatewayws.ControlPrincipal, raw string) methods.MemoryListResult {
		t.Helper()
		out, err := memoryEditorCall(ctx, h, p, methods.MethodMemoryList, raw)
		if err != nil {
			t.Fatal(err)
		}
		return out.(methods.MemoryListResult)
	}
	a := put(`{"agentId":"main","text":"Public to resident A","tags":["chosen"]}`)
	z := put(`{"agentId":"main","text":"Public to resident Z","tags":["chosen"]}`)
	put(`{"agentId":"main","text":"Filtered by type","type":"decision","tags":["chosen"]}`)
	put(`{"agentId":"other","text":"Other agent","tags":["chosen"]}`)
	formerResident := memory.MemoryRecord{ID: "former-resident", Scope: "agent", Text: "Different resident partition", Tags: []string{"chosen"}}
	const formerPubKey = "79be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798"
	key, err := (memory.PartitionBinding{OwnerPubKey: formerPubKey, AgentID: "main"}).Key(formerResident.Scope)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.WriteMemoryRecord(memory.WithMemoryWriteActor(ctx, memory.GraphActor{ID: "agent:main", PartitionKey: key}), formerResident); err != nil {
		t.Fatal(err)
	}
	getParams := `{"agentId":"main","reference":{"providerId":"metiq","id":"former-resident"}}`
	got, err := memoryEditorCall(ctx, h, reader, methods.MethodMemoryGet, getParams)
	if err != nil || got.(map[string]any)["status"] != "not_found" {
		t.Fatalf("exact get disclosed a different resident partition: %v %v", got, err)
	}
	session := memory.MemoryRecord{ID: "session-only", Scope: "session", Text: "Session-derived", Tags: []string{"chosen"}}
	partition, err := (memory.PartitionBinding{SessionID: "private-session"}).Key(session.Scope)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.WriteMemoryRecord(memory.WithMemoryWriteActor(ctx, memory.GraphActor{ID: "agent:main", PartitionKey: partition}), session); err != nil {
		t.Fatal(err)
	}
	first := list(ctx, reader, `{"agentId":"main","limit":1,"tags":[" CHOSEN ","chosen"],"types":["fact"]}`)
	if len(first.Records) != 1 || first.NextCursor == "" {
		t.Fatalf("first page: %+v", first)
	}
	if a.Record.LineageID > z.Record.LineageID {
		a, z = z, a
	}
	if first.Records[0].ID != a.Record.ID {
		t.Fatalf("not in lineage order: %+v", first)
	}
	// Both lineages retain their positions after editing. The second page
	// resolves the current head, not a version captured on the first call.
	put(fmt.Sprintf(`{"agentId":"main","id":%q,"text":"Edited anchor"}`, a.Record.ID))
	newZ := put(fmt.Sprintf(`{"agentId":"main","id":%q,"text":"Edited next"}`, z.Record.ID))
	nextParams := fmt.Sprintf(`{"agentId":"main","tags":["chosen"],"types":["fact"],"cursor":%q}`, first.NextCursor)
	second := list(ctx, reader, nextParams)
	if len(second.Records) != 1 || second.Records[0].ID != newZ.Record.ID || second.NextCursor != "" {
		t.Fatalf("second page: %+v", second)
	}
	if all := list(ctx, admin, `{"agentId":"main","scopes":["session"]}`); len(all.Records) != 1 || all.Records[0].ID != session.ID {
		t.Fatalf("admin session override: %+v", all)
	}
	for _, req := range []struct {
		ctx context.Context
		raw string
	}{
		{gatewayws.ContextWithConnectionID(t.Context(), "other-connection"), nextParams},
		{ctx, fmt.Sprintf(`{"agentId":"other","cursor":%q}`, first.NextCursor)},
		{ctx, fmt.Sprintf(`{"agentId":"main","tags":["changed"],"types":["fact"],"cursor":%q}`, first.NextCursor)},
	} {
		if _, err := memoryEditorCall(req.ctx, h, reader, methods.MethodMemoryList, req.raw); !errors.Is(err, errMemoryCursorStale) {
			t.Fatalf("cursor binding: %v", err)
		}
	}
	if _, err := h.deps.userProfiles.EnsureForIdentity(strings.Repeat("b", 64)); err != nil {
		t.Fatal(err)
	}
	if shared := list(ctx, reader, `{"agentId":"main"}`); len(shared.Records) != 0 || shared.NextCursor != "" {
		t.Fatalf("shared private scope leaked: %+v", shared)
	}
	if _, err := memoryEditorCall(ctx, h, reader, methods.MethodMemoryList, nextParams); !errors.Is(err, errMemoryCursorStale) {
		t.Fatalf("lost admission: %v", err)
	}
	reader.Authenticated = false
	if _, err := memoryEditorCall(ctx, h, reader, methods.MethodMemoryList, `{"agentId":"main"}`); err == nil {
		t.Fatal("anonymous list admitted")
	}
}

func TestMemoryEditorAdvertisementRequiresAuthority(t *testing.T) {
	h, _, _ := memoryEditorFixture(t, "sqlite")
	portable, _, _ := memoryEditorFixture(t, "json-fts")
	dir := t.TempDir()
	idx, err := memory.OpenIndex(filepath.Join(dir, "index.json"))
	if err != nil {
		t.Fatal(err)
	}
	failed, _, err := memory.OpenAuthorityStore(t.Context(), idx, "sqlite", dir, filepath.Join(dir, "graph.json"), memory.SQLiteRecoveryOptions{BackupEnabledSet: true})
	if err == nil {
		t.Fatal("expected SQLite open failure")
	}
	cfg := h.deps.configState.Get()
	cfg.Extra = map[string]any{"extensions": map[string]any{"entries": map[string]any{"fixture": map[string]any{
		"gatewayMethods": []string{methods.MethodMemoryList, methods.MethodMemoryPut, "fixture.extra"},
	}}}}
	if names := extensionGatewayMethods(cfg); !slices.Equal(names, []string{"fixture.extra"}) {
		t.Fatalf("extensions must not advertise reserved memory editor names: %v", names)
	}
	for _, tc := range []struct {
		store      memory.Store
		advertised bool
	}{{nil, false}, {failed, false}, {h.deps.memoryIndex, true}, {portable.deps.memoryIndex, true}} {
		store := tc.store
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		names := memoryEditorGatewayMethods(gatewayWSMethods(cfg), store)
		rt, err := gatewayws.Start(ctx, gatewayws.RuntimeOptions{Addr: "127.0.0.1:0", Token: "memory-editor-test", Methods: names, MethodDescriptors: methods.MethodDescriptors(names), MemoryHistory: memory.MemoryEditorAuthority(store) != nil})
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		c, err := metiqclient.Dial(ctx, metiqclient.Options{Endpoint: "ws://" + rt.Addr() + "/ws", Role: "operator", Scopes: []string{protocol.MethodScopeOperatorRead}, DeviceSigner: bootstrapFixtureSigner(19),
			Client: metiqclient.ClientMetadata{ID: "memory-editor-test", Version: "test", Mode: "cli", Platform: "test"},
			Credentials: func(context.Context) (metiqclient.Credentials, error) {
				return metiqclient.Credentials{Token: "memory-editor-test"}, nil
			}})
		if err != nil {
			cancel()
			rt.Shutdown(context.Background())
			t.Fatal(err)
		}
		features := c.Features()
		if !slices.Contains(features.Methods, methods.MethodMemoryGet) || features.MemoryHistory != tc.advertised {
			t.Errorf("wrong memory.get/history advertisement with %T: get=%v history=%v", store, slices.Contains(features.Methods, methods.MethodMemoryGet), features.MemoryHistory)
		}
		for _, name := range methods.WithMemoryEditorMethods(nil) {
			if slices.Contains(c.Features().Methods, name) != tc.advertised {
				t.Errorf("unexpected advertisement for %s with %T", name, store)
			}
		}
		c.Close()
		cancel()
		rt.Shutdown(context.Background())
	}
}

func TestCanvasDeleteEmitsEvent(t *testing.T) {
	host := canvas.NewHost()
	if err := host.UpdateCanvas("board", "markdown", "canvas contents"); err != nil {
		t.Fatal(err)
	}
	var events []string
	previous := controlWsEmitter
	setControlWSEmitter(runtimeEventEmitterFunc(func(event string, payload any) {
		if host.GetCanvas("board") != nil {
			t.Error("delete event emitted before removal")
		}
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Error(err)
		}
		events = append(events, event+":"+string(raw))
	}))
	t.Cleanup(func() { setControlWSEmitter(previous) })
	h := newControlRPCHandler(controlRPCDeps{canvasHost: host})
	for _, removed := range []bool{true, false} {
		out, handled, err := h.handleNodeRPC(t.Context(), nostruntime.ControlRPCInbound{Params: json.RawMessage(`{"id":"board"}`)}, methods.MethodCanvasDelete)
		if !handled || err != nil || out.Result.(map[string]any)["removed"] != removed {
			t.Fatalf("delete: %+v %t %v", out, handled, err)
		}
	}
	if !slices.Equal(events, []string{`canvas.deleted:{"id":"board"}`}) {
		t.Fatalf("delete events: %v", events)
	}
}

func TestMemoryAuthorityStatusPublicDoesNotExposeDiagnostics(t *testing.T) {
	for _, tc := range []struct{ backend, authority string }{{"sqlite", "sqlite"}, {"json-fts", "json"}} {
		t.Run(tc.backend, func(t *testing.T) {
			h, _, principal := memoryEditorFixture(t, tc.backend)
			result, err := memoryEditorCall(t.Context(), h, principal, methods.MethodMemoryStatus, `{"agentId":"main"}`)
			if err != nil {
				t.Fatal(err)
			}
			public := result.(map[string]any)
			if public["authority"] != tc.authority || public["status"] != "ready" || len(public) != 5 {
				t.Fatalf("public status: %+v", public)
			}
		})
	}
}
