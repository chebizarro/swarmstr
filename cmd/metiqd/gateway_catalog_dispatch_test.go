package main

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"metiq/internal/agent"
	"metiq/internal/canvas"
	"metiq/internal/gateway/methods"
	"metiq/internal/gateway/protocol"
	"metiq/internal/gateway/sessioncoord"
	"metiq/internal/gateway/terminal"
	userprofilespkg "metiq/internal/gateway/userprofiles"
	gatewayws "metiq/internal/gateway/ws"
	mcppkg "metiq/internal/mcp"
	"metiq/internal/memory"
	secretspkg "metiq/internal/secrets"
	"metiq/internal/skills"
	"metiq/internal/store/state"
	"metiq/pkg/metiqclient"
)

type catalogDeviceSigner ed25519.PrivateKey

func (s catalogDeviceSigner) PublicKey(context.Context) (ed25519.PublicKey, error) {
	return ed25519.PrivateKey(s).Public().(ed25519.PublicKey), nil
}
func (s catalogDeviceSigner) Sign(_ context.Context, payload []byte) ([]byte, error) {
	return ed25519.Sign(ed25519.PrivateKey(s), payload), nil
}

func TestAdvertisedMethodsDispatchWithScopes(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	signer := catalogDeviceSigner(ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize)))
	pub, err := signer.PublicKey(ctx)
	if err != nil {
		t.Fatal(err)
	}
	id := sha256.Sum256(pub)
	cfg := minimalOpenCfg()
	cfg.Control.Admins = []state.ControlAdmin{{PubKey: hex.EncodeToString(id[:])}}
	store := newTestStore()
	repo := state.NewDocsRepository(store, "catalog-fixture")
	cfg.Extra = map[string]any{"mcp": map[string]any{"enabled": true, "servers": map[string]any{
		"remote": map[string]any{"type": "http", "url": "https://example.invalid/mcp", "enabled": true, "oauth": map[string]any{"enabled": true, "client_id": "fixture", "authorize_url": "https://example.invalid/authorize", "token_url": "https://example.invalid/token"}},
	}}}
	secrets := secretspkg.NewStore(nil)
	secrets.SetBackend(nil)
	secrets.SetMCPAuthPath(filepath.Join(t.TempDir(), "mcp-auth.json"))
	remote := mcppkg.ResolveConfigDoc(cfg).Servers["remote"]
	if err := secrets.PutMCPCredential(mcppkg.CredentialKey(remote.ServerConfig), secretspkg.MCPAuthCredential{AccessToken: "fixture-token-never-return"}); err != nil {
		t.Fatal(err)
	}
	profiles, err := userprofilespkg.NewManagerAt(filepath.Join(t.TempDir(), "profiles.json"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := profiles.EnsureForIdentity(hex.EncodeToString(id[:])); err != nil {
		t.Fatal(err)
	}
	mem, err := memory.OpenIndex(filepath.Join(t.TempDir(), "memory.json"))
	if err != nil {
		t.Fatal(err)
	}
	mem.Add(state.MemoryDoc{MemoryID: "catalog-record", Text: "catalog memory"})
	cfg.Extra["gateway"] = map[string]any{"sessionControl": map[string]any{"steeringEnabled": true}}
	workspaceDir, cliHome, cliBinary := testCatalogTerminalCLI(t)
	t.Setenv("METIQ_WORKSPACE", workspaceDir)
	if err := os.WriteFile(filepath.Join(workspaceDir, "note.html"), []byte("<p>fixture</p>"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg.Extra["workspace"] = map[string]any{"dir": workspaceDir}
	g := cfg.Extra["gateway"].(map[string]any)
	g["cliAgents"] = map[string]any{"enabled": true, "catalogs": map[string]any{"codex": map[string]any{"executable": cliBinary, "home": cliHome}}}
	g["terminal"] = map[string]any{"enabled": true, "allowUnconfinedCatalog": true}
	terminalManager := terminal.NewManager(terminal.Options{})
	t.Cleanup(terminalManager.Shutdown)
	cfg.Extra["extensions"] = map[string]any{"installs": map[string]any{"fixture-plugin": map[string]any{"source": "path", "installPath": workspaceDir, "version": "1.0.0"}}}
	fixtureSkill := "---\nname: Catalog fixture\ndescription: Tests a fixture skill.\n---\n\nA catalog fixture skill.\n"
	sourceDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(sourceDir, "SKILL.md"), []byte(fixtureSkill), 0600); err != nil {
		t.Fatal(err)
	}
	treeDigest, err := skills.SnapshotSkillTree(sourceDir, "")
	if err != nil {
		t.Fatal(err)
	}
	cfg.Extra["skills"] = map[string]any{"libraryImports": map[string]any{"catalog-source": map[string]any{
		"version": "1.0.0", "origin": "https://example.invalid", "mirrorDir": sourceDir, "sha256": treeDigest,
	}}}
	configState := newRuntimeConfigStore(cfg)
	sessions, err := state.NewSessionStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := sessions.Put("catalog-forget", state.SessionEntry{SessionID: "catalog-forget-id", AgentID: "main"}); err != nil {
		t.Fatal(err)
	}
	if err := sessions.Put("catalog-steer", state.SessionEntry{SessionID: "physical"}); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.PutSession(ctx, "catalog-steer", state.SessionDoc{SessionID: "catalog-steer"}); err != nil {
		t.Fatal(err)
	}
	sharing := sessioncoord.New(repo, sessions)
	if _, err := repo.PutSession(ctx, "catalog-move", state.SessionDoc{SessionID: "catalog-move"}); err != nil {
		t.Fatal(err)
	}
	if err := sessions.Put("catalog-move", state.SessionEntry{SessionID: "move-physical"}); err != nil {
		t.Fatal(err)
	}
	if _, err := sharing.Dispatch(ctx, sessioncoord.DispatchRequest{Key: "catalog-move", Backend: "fixture-backend", ConnectionID: "fixture-owner"}); err != nil {
		t.Fatal(err)
	}
	runs := newChatAbortRegistry()
	steer := targetedSteering{runs: runs, sessions: sessions, sharing: sharing, docs: repo, config: configState}
	var turn agent.Turn
	defer steer.bind(ctx, &turn, "catalog-steer", "physical", "live-run", "main")()
	if err := steer.save(ctx, "catalog-steer", "physical", []targetedSteeringInput{
		{ID: "queued", RunID: "live-run", Incarnation: runs.projected["catalog-steer"]["live-run"].incarnation, Profile: hex.EncodeToString(id[:]), Text: "queued", State: "queued", AcceptedAt: 1},
		{ID: "retired", RunID: "past-run", Profile: hex.EncodeToString(id[:]), Text: "only mine", State: "queued", AcceptedAt: 2},
		{ID: "discard", RunID: "past-run", Profile: hex.EncodeToString(id[:]), Text: "obsolete", State: "queued", AcceptedAt: 3},
	}); err != nil {
		t.Fatal(err)
	}
	transcripts := state.NewTranscriptRepository(store, "catalog-fixture")
	if _, err := transcripts.PutEntry(ctx, state.TranscriptEntryDoc{SessionID: "physical", EntryID: "reaction-message", Role: "user", Text: "hello"}); err != nil {
		t.Fatal(err)
	}
	cronJobs := newCronRegistry()
	cronJob := cronJobs.Add(methods.CronAddRequest{ID: "catalog-cron", Method: methods.MethodAgent})
	cronRun := cronRunRecord{RunID: "catalog-run", JobID: cronJob.ID, Status: "error", Started: 123, SessionKey: "catalog-chat", TranscriptID: "catalog-transcript"}
	if _, err := transcripts.PutEntry(ctx, state.TranscriptEntryDoc{SessionID: cronRun.TranscriptID, EntryID: "input", Role: "user", Text: "catalog cron"}); err != nil {
		t.Fatal(err)
	}
	if err := cronJobs.retainRun(ctx, repo, cronJob, cronRun); err != nil {
		t.Fatal(err)
	}
	companionRuntime, err := agent.NewProviderRuntime(agent.EchoProvider{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	profileID := hex.EncodeToString(id[:])
	lib := sessionSkillLibrary(sessions)
	fixture, err := lib.Save(ctx, skills.LibraryActor{Profile: profileID, Authority: func() error { return nil }}, skills.LibrarySaveRequest{Slug: "catalog-skill", Content: fixtureSkill}, nil)
	if err != nil {
		t.Fatal(err)
	}
	libraryID, libraryRevision := fixture.Entry.ID, fixture.Entry.Revision
	saveParams, _ := json.Marshal(map[string]any{"slug": "catalog-saved", "content": fixtureSkill, "expectedRevision": nil})
	paritySuccess := map[string]struct {
		params, field string
		value         any
	}{
		methods.MethodChatSteerNow:                 {`{"sessionKey":"catalog-steer","sessionId":"physical","runId":"queued"}`, "status", "idle"},
		methods.MethodChatPendingInputsOwn:         {`{"sessionKey":"catalog-steer","inputId":"retired"}`, "text", "only mine"},
		methods.MethodChatPendingInputsDismiss:     {`{"sessionKey":"catalog-steer","sessionId":"physical","inputIds":["discard"]}`, "dismissedIds", []any{"discard"}},
		methods.MethodSessionsSteerTarget:          {`{"sessionKey":"catalog-steer"}`, "target", map[string]any{"sessionId": "physical", "runId": "live-run"}},
		methods.MethodSessionsSteerActive:          {`{"sessionKey":"catalog-steer","sessionId":"physical","runId":"live-run","message":"steer","idempotencyKey":"new-input"}`, "status", "accepted"},
		methods.MethodCronHistory:                  {`{"id":"catalog-cron","runId":"catalog-run"}`, "messages.0.content", "catalog cron"},
		methods.MethodCronAcknowledgeFailure:       {`{"id":"catalog-cron","failedAtMs":123}`, "acknowledgedAtMs", float64(123)},
		methods.MethodSessionReactionsList:         {`{"sessionKey":"catalog-steer"}`, "sessionId", "physical"},
		methods.MethodSessionReactionsSet:          {`{"sessionKey":"catalog-steer","messageId":"reaction-message","emoji":"👍"}`, "messageId", "reaction-message"},
		methods.MethodSessionsMove:                 {`{"key":"catalog-move","expected":{"generation":1,"environmentId":"fixture-backend","ownerEpoch":1},"target":{"kind":"gateway"}}`, "sessionId", "move-physical"},
		methods.MethodSessionsCatalogStartTerminal: {fmt.Sprintf(`{"catalogId":"codex","agentId":"main","cwd":%q,"initialMessage":"fixture"}`, workspaceDir), "title", "codex"},
		methods.MethodSessionsFilesStat:            {`{"sessionKey":"catalog-steer","files":[{"path":"note.html"}]}`, "sessionKey", "catalog-steer"},
		methods.MethodSessionsFilesAssets:          {`{"sessionKey":"catalog-steer","path":"note.html","refs":[]}`, "assets", []any{}},
		methods.MethodSessionsFilesDownload:        {`{"sessionKey":"catalog-steer","path":"note.html"}`, "filename", "note.html"},
		methods.MethodSessionsFilesPreview:         {`{"sessionKey":"catalog-steer","path":"note.html","html":"<p>fixture</p>","allowScripts":false}`, "status", "ready"},
		methods.MethodSessionsFilesPreviewRelease:  {`{"sessionKey":"catalog-steer","path":"note.html","previewId":"not-owned"}`, "released", false},
		methods.MethodPluginsInspect:               {`{"pluginId":"fixture-plugin"}`, "ok", true},
		methods.MethodSessionsCompanionAsk:         {`{"sessionKey":"catalog-steer","question":"fixture?"}`, "answer", "ack: fixture?"},
		methods.MethodSessionsCompanionState:       {`{"sessionKey":"catalog-steer"}`, "defaultModel", nil},
		methods.MethodSessionsCompanionReset:       {`{"sessionKey":"catalog-steer"}`, "ok", true},
		methods.MethodSkillsLibraryList:            {`{}`, "profileId", profileID},
		methods.MethodSkillsLibraryRead:            {fmt.Sprintf(`{"skillId":%q,"revision":%q}`, libraryID, libraryRevision), "content", fixtureSkill},
		methods.MethodSkillsLibrarySave:            {string(saveParams), "state", "published"},
		methods.MethodSkillsLibraryMutate:          {fmt.Sprintf(`{"skillId":%q,"expectedRevision":%q,"action":"share"}`, libraryID, libraryRevision), "state", "published"},
		methods.MethodSkillsLibraryActivate:        {fmt.Sprintf(`{"sessionKey":"catalog-steer","skillId":%q,"revision":%q,"action":"attach"}`, libraryID, libraryRevision), "sessionActivation", "next-turn"},
		methods.MethodSkillsLibraryImport:          {`{"slug":"catalog-imported","source":{"kind":"clawhub","slug":"catalog-source","version":"1.0.0"}}`, "state", "published"},
		methods.MethodSkillsLibraryUpload:          {fmt.Sprintf(`{"action":"begin","slug":"catalog-upload","sizeBytes":1,"sha256":%q}`, treeDigest), "offset", float64(0)},
		methods.MethodMemoryGet:                    {`{"reference":{"providerId":"metiq","id":"catalog-record"}}`, "text", "catalog memory"},
		methods.MethodMemoryForget:                 {`{"agentId":"main","sessionKey":"catalog-forget","sessionId":"catalog-forget-id"}`, "status", "complete"},
		methods.MethodMemoryStatus:                 {`{}`, "status", "unavailable"},
	}
	h := newControlRPCHandler(controlRPCDeps{agentRuntime: companionRuntime, terminalManager: terminalManager, cronJobs: cronJobs, sessionCoordinator: sharing, sessionStore: sessions, chatCancels: runs, memoryIndex: mem, memoryProjection: catalogMemoryProjection{}, userProfiles: profiles, mcpAuth: newMCPAuthController(nil, nil, secrets, nil), configState: configState, docsRepo: repo, transcriptRepo: transcripts, canvasHost: canvas.NewHost()})
	names := gatewayWSMethods(cfg)
	descriptors := methods.MethodDescriptors(names)
	var dispatched atomic.Int64
	serve := nativeNodeGateway(newNodeInvocationRegistry(), configState, gatewayWSControlHandler(h.Handle))
	rt, err := gatewayws.Start(ctx, gatewayws.RuntimeOptions{Addr: "127.0.0.1:0", Token: "catalog-test-token", Methods: names, MethodDescriptors: descriptors, UnauthorizedBurstMax: len(descriptors) + 1,
		HandleRequest: func(ctx context.Context, req protocol.RequestFrame) (payload any, shape *protocol.ErrorShape) {
			// Report miswiring as a test failure instead of losing the connection and the rest of the sweep.
			defer func() {
				if p := recover(); p != nil {
					shape = protocol.NewError(protocol.ErrorCodeUnavailable, fmt.Sprintf("catalog test handler panic: %v", p), nil)
				}
			}()
			dispatched.Add(1)
			return serve(ctx, req)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := rt.Shutdown(context.Background()); err != nil {
			t.Error(err)
		}
	})
	dial := func(tb *testing.T, role, scope string, additional ...string) *metiqclient.Client {
		tb.Helper()
		c, err := metiqclient.Dial(ctx, metiqclient.Options{Endpoint: "ws://" + rt.Addr() + "/ws", Client: metiqclient.ClientMetadata{ID: "metiq-catalog-test", Version: "test", Mode: "cli", Platform: "test"}, Role: role, Scopes: append([]string{scope}, additional...), DeviceSigner: signer, Credentials: func(context.Context) (metiqclient.Credentials, error) {
			return metiqclient.Credentials{Token: "catalog-test-token"}, nil
		}})
		if err != nil {
			tb.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		return c
	}
	wrong := dial(t, "operator", "operator.catalog-fixture-unassigned")
	node := dial(t, "node", protocol.MethodScopeNode)
	clients := map[string]*metiqclient.Client{protocol.MethodScopeNode: node, protocol.MethodScopeDynamic: wrong}
	expected := map[string]protocol.MethodDescriptor{}
	for _, d := range descriptors {
		expected[d.Name] = d
	}
	for _, name := range []string{methods.MethodPoll, methods.MethodSoulFactoryProvision, methods.MethodSoulFactorySuspend, "chat.inject", "exec.approvals.native.commit"} {
		if _, isAdvertised := expected[name]; isAdvertised {
			t.Errorf("unwired or deferred method %q is advertised", name)
		}
	}
	features := wrong.Features()
	if len(features.Methods) != len(expected) || len(features.MethodDescriptors) != len(expected) {
		t.Fatal("incomplete advertised catalog")
	}
	t.Logf("checking %d advertised WebSocket methods", len(features.MethodDescriptors))
	namesSeen := map[string]bool{}
	for _, name := range features.Methods {
		namesSeen[name] = true
	}
	seen := map[string]bool{}
	for _, d := range features.MethodDescriptors {
		want, ok := expected[d.Name]
		if !ok || seen[d.Name] || !namesSeen[d.Name] || d.Scope != want.Scope {
			t.Fatalf("unexpected advertised descriptor: %+v", d)
		}
		seen[d.Name] = true
		t.Run(d.Name, func(t *testing.T) {
			client := clients[d.Scope]
			if client == nil {
				client = dial(t, "operator", d.Scope)
				clients[d.Scope] = client
			}
			denied := wrong
			denial := "METHOD_SCOPE_REQUIRED"
			if d.Scope == protocol.MethodScopeNode {
				denial = "METHOD_NODE_ROLE_REQUIRED"
			}
			if d.Name == methods.MethodSessionsMove {
				client = dial(t, "operator", protocol.MethodScopeOperatorAdmin, protocol.MethodScopeOperatorWrite)
			} else if d.Name == methods.MethodSessionsPatchMany {
				client = dial(t, "operator", protocol.MethodScopeOperatorWrite)
			} else if d.Scope == protocol.MethodScopeDynamic {
				denied = node
				denial = "METHOD_OPERATOR_ROLE_REQUIRED"
			}
			// A scalar intentionally fails method-level schema validation. The sweep
			// proves admission and handler reachability; family tests prove mutations.
			params := json.RawMessage(`"catalog-probe"`)
			before := dispatched.Load()
			_, err := denied.Call(ctx, d.Name, params)
			if got := dispatched.Load(); got != before {
				t.Fatal("wrong scope/role reached daemon dispatch")
			}
			var rejection *metiqclient.GatewayError
			if !errors.As(err, &rejection) || !strings.Contains(string(rejection.Details), denial) {
				t.Fatalf("wrong scope/role: %v (%+v)", err, rejection)
			}
			payload, err := client.Call(ctx, d.Name, params)
			if d.Name == methods.MethodSessionsPatchMany {
				var invalid *metiqclient.GatewayError
				if !errors.As(err, &invalid) || invalid.Code != string(protocol.ErrorCodeInvalidRequest) || dispatched.Load() != before+1 {
					t.Fatalf("patchMany malformed request: %s, %v", payload, err)
				}
				_, err = client.Call(ctx, d.Name, json.RawMessage(`{"targets":[{"key":"a"}],"patch":{"sandboxMode":"off"}}`))
				var forbidden *metiqclient.GatewayError
				if !errors.As(err, &forbidden) || !strings.Contains(string(forbidden.Details), "METHOD_SCOPE_REQUIRED") || dispatched.Load() != before+1 {
					t.Fatalf("privileged patch admitted: %v", err)
				}
				_, err = client.Call(ctx, d.Name, json.RawMessage(`{"targets":[{"key":"a"}],"patch":{"label":"renamed"}}`))
				if err == nil || !strings.Contains(err.Error(), state.ErrSessionTransactionsUnsupported.Error()) || dispatched.Load() != before+2 {
					t.Fatalf("relay-only fixture should fail closed: %v", err)
				}
				return
			}
			if success, ok := paritySuccess[d.Name]; ok {
				var invalid *metiqclient.GatewayError
				if !errors.As(err, &invalid) || invalid.Code != string(protocol.ErrorCodeInvalidRequest) || dispatched.Load() != before+1 {
					t.Fatalf("malformed request: %s, %v", payload, err)
				}
				payload, err = client.Call(ctx, d.Name, json.RawMessage(success.params))
				var result map[string]any
				decodeErr := json.Unmarshal(payload, &result)
				actual := result[success.field]
				if success.field == "messages.0.content" {
					if msgs, ok := result["messages"].([]any); ok && len(msgs) == 1 {
						if msg, ok := msgs[0].(map[string]any); ok {
							actual = msg["content"]
						}
					}
				}
				if err != nil || decodeErr != nil || !reflect.DeepEqual(actual, success.value) || dispatched.Load() != before+2 {
					t.Fatalf("success: %s, %v", payload, err)
				}
				return
			}
			if d.Name == methods.MethodMCPAuthStatus {
				if err == nil || !strings.Contains(err.Error(), "accepts only empty params") || dispatched.Load() != before+1 {
					t.Fatalf("invalid MCP status params: %s, %v", payload, err)
				}
				payload, err := client.Call(ctx, d.Name, json.RawMessage(`{}`))
				if err != nil || string(payload) != `{"servers":[{"serverName":"remote","state":"authorized"}]}` || dispatched.Load() != before+2 {
					t.Fatalf("MCP status response did not match the redacted fixture: %v", err)
				}
				return
			}
			if d.Name == methods.MethodDiagnosticsCapabilities {
				if err == nil || !strings.Contains(err.Error(), "accepts only empty params") || dispatched.Load() != before+1 {
					t.Fatalf("invalid diagnostics params: %s, %v", payload, err)
				}
				payload, err := client.Call(ctx, d.Name, json.RawMessage(`{}`))
				var report struct {
					SchemaVersion int `json:"schemaVersion"`
					Process       struct {
						Kind string `json:"kind"`
					} `json:"process"`
					Capabilities map[string]struct {
						State string `json:"state"`
					} `json:"capabilities"`
				}
				if err != nil || json.Unmarshal(payload, &report) != nil || report.SchemaVersion != 1 || report.Process.Kind != "go" || report.Capabilities["executableMemory"].State != "unknown" || report.Capabilities["cpuProfiling"].State != "unavailable" || dispatched.Load() != before+2 {
					t.Fatalf("diagnostics report: %s, %v", payload, err)
				}
				return
			}
			switch d.Name {
			case gatewayws.MethodEventsList, gatewayws.MethodSessionsSubscribe, gatewayws.MethodSessionsUnsubscribe:
				if dispatched.Load() != before || err != nil || len(payload) == 0 || string(payload) == "null" {
					t.Fatalf("WebSocket-owned route did not return its payload: %s, %v", payload, err)
				}
				return
			case gatewayws.MethodEventsSubscribe, gatewayws.MethodEventsUnsubscribe, gatewayws.MethodSessionsViewersSet,
				gatewayws.MethodSessionsMessagesSubscribe, gatewayws.MethodSessionsMessagesUnsubscribe,
				methods.MethodOperatorInputList, methods.MethodOperatorInputResolve:
				var invalid *metiqclient.GatewayError
				if dispatched.Load() != before || !errors.As(err, &invalid) || invalid.Code != string(protocol.ErrorCodeInvalidRequest) {
					t.Fatalf("WebSocket-owned route did not reject malformed params: %v", err)
				}
				return
			}
			if got := dispatched.Load(); got != before+1 {
				t.Fatalf("declared scope reached daemon dispatch %d times, want 1: %v", got-before, err)
			}
			if err == nil {
				if len(payload) == 0 || string(payload) == "null" {
					t.Fatal("handler returned an empty success")
				}
				return
			}
			if !errors.As(err, &rejection) || strings.Contains(string(rejection.Details), "METHOD_") || strings.Contains(err.Error(), "catalog test handler panic") || strings.Contains(err.Error(), fmt.Sprintf("unknown method %q", d.Name)) || strings.Contains(err.Error(), "not implemented") || strings.Contains(err.Error(), "unsupported method") {
				t.Fatalf("declared scope did not reach a usable handler: %v", err)
			}
		})
	}
}

type catalogMemoryProjection struct{}

func (catalogMemoryProjection) SessionMemoryAddresses(context.Context, []string, int64) ([]string, error) {
	return nil, nil
}
func (catalogMemoryProjection) DeleteMemoryAddresses(context.Context, []string, int64) error {
	return nil
}
