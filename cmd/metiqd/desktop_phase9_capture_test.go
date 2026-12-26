package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"metiq/internal/canvas"
	"metiq/internal/gateway/methods"
	"metiq/internal/gateway/protocol"
	"metiq/internal/gateway/sessioncoord"
	"metiq/internal/gateway/talk"
	terminal "metiq/internal/gateway/terminal"
	worktrees "metiq/internal/gateway/worktrees"
	ws "metiq/internal/gateway/ws"
	mcppkg "metiq/internal/mcp"
	"metiq/internal/memory"
	rt "metiq/internal/nostr/runtime"
	"metiq/internal/realtimevoice"
	"metiq/internal/store/state"
	"metiq/internal/tts"
	workspacepkg "metiq/internal/workspace"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

type phase9Event struct {
	name    string
	payload any
}
type phase9Emitter chan phase9Event

func (e phase9Emitter) EmitTo(_ string, name string, payload any) bool {
	select {
	case e <- phase9Event{name, payload}:
		return true
	default:
		return false
	}
}

type phase9Voice struct{}

func (phase9Voice) ID() string                                                    { return "fixture" }
func (phase9Voice) Name() string                                                  { return "Fixture" }
func (phase9Voice) Configured() bool                                              { return true }
func (phase9Voice) ListVoices(context.Context) ([]realtimevoice.VoiceInfo, error) { return nil, nil }
func (phase9Voice) Voices() []string                                              { return []string{"fixture"} }
func (phase9Voice) Convert(context.Context, string, string) ([]byte, string, error) {
	return []byte("fixture-bytes"), "wav", nil
}
func (phase9Voice) RelayAudioFormats() (realtimevoice.AudioFormat, realtimevoice.AudioFormat) {
	f := realtimevoice.AudioFormat{Encoding: "pcm16", SampleRate: 24000, Channels: 1}
	return f, f
}
func (phase9Voice) CreateBridge(_ context.Context, cfg realtimevoice.BridgeConfig) (realtimevoice.Bridge, error) {
	return &phase9Bridge{done: make(chan struct{}), cfg: cfg}, nil
}

type phase9Bridge struct {
	done chan struct{}
	cfg  realtimevoice.BridgeConfig
}

func (b *phase9Bridge) SendAudio(data []byte) error {
	b.cfg.OnAudio(data, "pcm16")
	b.cfg.OnTranscript("fixture transcript", "assistant")
	return nil
}
func (*phase9Bridge) SendText(string) error   { return nil }
func (*phase9Bridge) Interrupt() error        { return nil }
func (*phase9Bridge) CommitInput() error      { return nil }
func (b *phase9Bridge) Close() error          { close(b.done); return nil }
func (b *phase9Bridge) Done() <-chan struct{} { return b.done }

func TestDesktopPhase9TalkCapture(t *testing.T) {
	// The existing speech manager stages its result in os.TempDir. Keep the
	// fixture's byte canary in a test-owned directory and normalize its path.
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	t.Setenv("TEMP", tmp)
	t.Setenv("TMP", tmp)
	capture := desktopCaptureAt(t, os.Getenv("METIQ_DESKTOP_PHASE9_TALK_CAPTURE"), strings.NewReplacer(tmp, "/fixture/tts"))
	voice := realtimevoice.NewRegistry()
	if err := voice.Register(phase9Voice{}); err != nil {
		t.Fatal(err)
	}
	speech := tts.NewManager()
	speech.Register(phase9Voice{})
	emitter := make(phase9Emitter, 32)
	mgr := talk.NewSessionManager(voice, nil, nil, emitter)
	defer mgr.CloseConnection("fixture")
	h := newControlRPCHandler(controlRPCDeps{talkSessions: mgr, ops: newOperationsRegistry(), services: &daemonServices{handlers: handlerServices{ttsManager: speech}}})
	ctx := ws.ContextWithConnectionID(t.Context(), "fixture")
	for _, row := range []struct{ method, params string }{
		{methods.MethodTalkCatalog, `{}`}, {methods.MethodTalkConfig, `{}`},
		{methods.MethodWake, `{"source":"voice","agentId":"main","text":"fixture wake"}`},
		{methods.MethodTalkSpeak, `{"text":"Fixture","provider":"fixture","voice":"fixture"}`},
		{methods.MethodTalkSessionCreate, `{"sessionId":"fixture","mode":"realtime","transport":"gateway-relay","provider":"fixture"}`},
		{methods.MethodTalkSessionStartTurn, `{"sessionId":"fixture"}`},
		{methods.MethodTalkSessionAppendAudio, `{"sessionId":"fixture","audioBase64":"AAA="}`},
		{methods.MethodTalkSessionEndTurn, `{"sessionId":"fixture"}`},
		{methods.MethodTalkSessionCancelOutput, `{"sessionId":"fixture"}`},
		{methods.MethodTalkSessionClose, `{"sessionId":"fixture"}`},
	} {
		raw := json.RawMessage(row.params)
		in := rt.ControlRPCInbound{Method: row.method, Params: raw}
		out, handled, err := h.handleTalkRPC(ctx, in, row.method, state.ConfigDoc{})
		if !handled {
			out, handled, err = h.handleOpsRPC(ctx, in, row.method, state.ConfigDoc{})
		}
		if !handled || err != nil {
			t.Fatalf("%s handled=%t err=%v", row.method, handled, err)
		}
		if capture != nil {
			capture.record(row.method, raw, setupParams(t, out.Result), nil)
		}
		for len(emitter) > 0 {
			ev := <-emitter
			if capture != nil {
				capture.event(ev.name, setupParams(t, ev.payload))
			}
		}
	}
}

func TestDesktopTalkSpeakInlineNeverStagesAudio(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	t.Setenv("TEMP", tmp)
	t.Setenv("TMP", tmp)
	speech := tts.NewManager()
	speech.Register(phase9Voice{})
	h := newControlRPCHandler(controlRPCDeps{ops: newOperationsRegistry(),
		services: &daemonServices{handlers: handlerServices{ttsManager: speech}}})
	result, handled, err := h.handleTalkRPC(t.Context(), rt.ControlRPCInbound{
		Method: methods.MethodTalkSpeak,
		Params: json.RawMessage(`{"text":"Fixture","provider":"fixture","inlineOnly":true}`),
	}, methods.MethodTalkSpeak, state.ConfigDoc{})
	if err != nil || !handled {
		t.Fatalf("speak handled=%v: %v", handled, err)
	}
	reply, ok := result.Result.(talk.SpeakResult)
	if !ok || reply.AudioBase64 != "Zml4dHVyZS1ieXRlcw==" || reply.AudioPath != "" {
		t.Fatalf("unexpected inline result: %+v", reply)
	}
	entries, err := os.ReadDir(tmp)
	if err != nil || len(entries) != 0 {
		t.Fatalf("synthesis wrote files: %v (%v)", entries, err)
	}
}

func TestDesktopPhase9MCPGatewayCapture(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	const uri = "ui://phase9/view"
	const html = "<p>Phase 9 fixture</p>"
	server := mcpsdk.NewServer(&mcpsdk.Implementation{Name: "phase9", Version: "1"}, nil)
	server.AddResource(&mcpsdk.Resource{URI: uri, Name: "view", MIMEType: "text/html;profile=mcp-app"}, func(context.Context, *mcpsdk.ReadResourceRequest) (*mcpsdk.ReadResourceResult, error) {
		return &mcpsdk.ReadResourceResult{Contents: []*mcpsdk.ResourceContents{{URI: uri, MIMEType: "text/html;profile=mcp-app", Text: html}}}, nil
	})
	mcpsdk.AddTool(server, &mcpsdk.Tool{Name: "show"}, func(context.Context, *mcpsdk.CallToolRequest, struct{}) (*mcpsdk.CallToolResult, any, error) {
		return &mcpsdk.CallToolResult{Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: "rendered"}, &mcpsdk.ResourceLink{URI: uri, Name: "view", MIMEType: "text/html;profile=mcp-app"}}}, nil, nil
	})
	manager := mcppkg.NewManager()
	defer manager.Close()
	manager.SetConnectFunc(func(ctx context.Context, name string, _ mcppkg.ServerConfig) (*mcppkg.ServerConnection, error) {
		serverWire, clientWire := mcpsdk.NewInMemoryTransports()
		ss, err := server.Connect(ctx, serverWire, nil)
		if err != nil {
			return nil, err
		}
		t.Cleanup(func() { _ = ss.Close() })
		client := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "metiq-phase9", Version: "1"}, nil)
		session, err := client.Connect(ctx, clientWire, nil)
		if err != nil {
			return nil, err
		}
		tools, err := session.ListTools(ctx, nil)
		if err != nil {
			_ = session.Close()
			return nil, err
		}
		caps := session.InitializeResult().Capabilities
		return &mcppkg.ServerConnection{Name: name, Client: client, Session: session, Tools: tools.Tools,
			Capabilities: mcppkg.CapabilitySnapshot{Tools: caps.Tools != nil, Resources: caps.Resources != nil}}, nil
	})
	if err := manager.ConnectServer(ctx, "phase9", mcppkg.ServerConfig{}); err != nil {
		t.Fatal(err)
	}
	h, registry, mailboxes := newMcpAppTestHandler()
	h.deps.mcpOps = &mcpOpsController{manager: &manager}
	approvals := newExecApprovalsRegistry()
	h.deps.execApprovals = approvals
	approvals.onWaitRegistered = func(id string) {
		pending, err := approvals.GetApproval(id)
		if err != nil || pending.Status != "pending" || pending.AllowAlwaysAvailable || pending.Command != `MCP app tool "show" on "phase9"` {
			t.Fatalf("MCP app approval: %+v, %v", pending, err)
		}
		if _, err := approvals.Resolve(methods.ExecApprovalResolveRequest{ID: id, Decision: "approve"}); err != nil {
			t.Fatal(err)
		}
	}
	seed, err := manager.CallTool(ctx, "phase9", "show", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	view, ok := registry.ObserveToolResult("sess", "phase9", "show", "call", map[string]any{}, seed, nil)
	if !ok {
		t.Fatal("app view was not minted")
	}
	mailbox := mailboxes.Get("sess")
	capture := desktopCaptureAt(t, os.Getenv("METIQ_DESKTOP_PHASE9_MCP_CAPTURE"), strings.NewReplacer(view.ViewID, "view_fixture"))
	for _, row := range []struct{ method, extra string }{
		{methods.MethodMcpAppView, ""}, {methods.MethodMcpAppListTools, ""}, {methods.MethodMcpAppListResources, ""}, {methods.MethodMcpAppListResourceTpls, ""},
		{methods.MethodMcpAppReadResource, `,"uri":"ui://phase9/view"`},
		{methods.MethodMcpAppCallTool, `,"toolName":"show","arguments":{}`},
		{methods.MethodMcpAppUpdateModelContext, `,"content":[{"type":"text","text":"fixture selection"}]`},
	} {
		params := fmt.Sprintf(`{"sessionKey":"sess","viewId":%q%s}`, view.ViewID, row.extra)
		out, err := workspaceSurfaceCall(t, h, row.method, params)
		if err != nil {
			t.Fatal(err)
		}
		if row.method == methods.MethodMcpAppView && out.Result.(map[string]any)["html"] != html {
			t.Fatal("MCP app HTML was not fetched")
		}
		if capture != nil {
			capture.record(row.method, json.RawMessage(params), setupParams(t, out.Result), nil)
		}
	}
	if queued := mailbox.Drain(); len(queued) != 1 || !strings.Contains(queued[0].Text, "fixture selection") {
		t.Fatalf("context=%+v", queued)
	}
}

func TestDesktopPhase9BoardCapture(t *testing.T) {
	h, _ := newBoardPluginSurfaceHandler(t)
	ticket := mintGrantedTicket(t, h, "chart", `{"tools":["prompt","dash.stats","dash.refresh"]}`)
	capture := desktopCaptureAt(t, os.Getenv("METIQ_DESKTOP_PHASE9_BOARD_CAPTURE"), strings.NewReplacer(ticket, "fixture-ticket"))
	for _, row := range []struct{ method, fields string }{
		{methods.MethodBoardPromptAuthorize, ""},
		{methods.MethodBoardDataRead, `,"bindingId":"dash.stats","params":{"range":"7d"}`},
		{methods.MethodBoardAction, `,"action":"dash.refresh"`},
		{methods.MethodBoardEvent, `,"payload":{"clicked":true}`},
	} {
		params := fmt.Sprintf(`{"ticket":%q%s}`, ticket, row.fields)
		out, err := workspaceSurfaceCall(t, h, row.method, params)
		if err != nil {
			t.Fatal(err)
		}
		if capture != nil {
			capture.record(row.method, json.RawMessage(params), setupParams(t, out.Result), nil)
		}
	}
}

func TestDesktopPhase9WorktreeCapture(t *testing.T) {
	path := os.Getenv("METIQ_DESKTOP_PHASE9_WORKTREE_CAPTURE")
	if path == "" {
		t.Skip("set METIQ_DESKTOP_PHASE9_WORKTREE_CAPTURE to capture a disposable Git lifecycle")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", root)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	repo := filepath.Join(root, "repo")
	if err := os.Mkdir(repo, 0700); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"init", "-b", "main"}, {"-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "--allow-empty", "-m", "Fixture base"}} {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %s: %v", args, out, err)
		}
	}
	h := newControlRPCHandler(controlRPCDeps{worktrees: worktrees.NewService(filepath.Join(root, "managed"))})
	capture := desktopCaptureAt(t, path, strings.NewReplacer(root, "/fixture/worktree"))
	call := func(method string, params any) any {
		t.Helper()
		raw := setupParams(t, params)
		out, handled, err := h.handleWorkspaceSurfaceRPC(ctx, rt.ControlRPCInbound{Method: method, Params: raw}, method, state.ConfigDoc{})
		if !handled || err != nil {
			t.Fatalf("%s handled=%t err=%v", method, handled, err)
		}
		capture.record(method, raw, setupParams(t, out.Result), nil)
		return out.Result
	}
	call(methods.MethodWorktreesBranches, map[string]any{"repoRoot": repo, "includeRepositoryStatus": true})
	created := call(methods.MethodWorktreesCreate, map[string]any{"repoRoot": repo, "name": "review"}).(map[string]any)
	call(methods.MethodWorktreesList, map[string]any{})
	id := map[string]any{"id": created["id"]}
	call(methods.MethodWorktreesRemove, id)
	call(methods.MethodWorktreesRestore, id)
	call(methods.MethodWorktreesRemove, id)
	call(methods.MethodWorktreesGc, map[string]any{})
}

func TestDesktopPhase9HandlerCapture(t *testing.T) {
	root := t.TempDir()
	t.Setenv("METIQ_WORKSPACE", root)
	t.Setenv("SHELL", "/bin/sh")
	t.Setenv("ENV", "")
	t.Setenv("HOME", root)
	_, docs, transcripts, store, filesRoot := seedSessionFileCatalog(t)
	capture := desktopCaptureAt(t, os.Getenv("METIQ_DESKTOP_PHASE9_CAPTURE"), strings.NewReplacer(root, "/fixture/workspace", filesRoot, "/fixture/session"))
	emitter := make(phase9Emitter, 32)
	tm := terminal.NewManager(terminal.Options{Emitter: emitter, NewID: func() string { return "term_fixture" }})
	defer tm.Shutdown()
	idx, err := memory.OpenIndex(root + "/memory.json")
	if err != nil {
		t.Fatal(err)
	}
	h, registry, _ := newMcpAppTestHandler()
	view := mintTestView(registry, "sess")
	h.deps.terminalManager = tm
	h.deps.canvasHost = canvas.NewHost()
	h.deps.worktrees = worktrees.NewService(root + "/worktrees")
	h.deps.docsRepo, h.deps.transcriptRepo, h.deps.sessionStore = docs, transcripts, store
	h.deps.memoryIndex = idx
	h.deps.memoryProjection = catalogMemoryProjection{}
	h.deps.sessionCoordinator = sessioncoord.New(docs, store)
	pub := strings.Repeat("1", 64)
	entry, _ := store.Get("session-a")
	entry.LastChannel, entry.LastTo = "nostr", pub
	if err := store.Put("session-a", entry); err != nil {
		t.Fatal(err)
	}
	ctx := ws.ContextWithConnectionID(context.Background(), "phase9-fixture")
	ctx = ws.ContextWithControlPrincipal(ctx, ws.ControlPrincipal{Authenticated: true, Role: "operator", Subject: "phase9-fixture", PubKey: pub, Scopes: []string{protocol.MethodScopeOperatorAdmin, protocol.MethodScopeOperatorRead}})
	cfg := state.ConfigDoc{}
	type dispatch func(context.Context, rt.ControlRPCInbound, string, state.ConfigDoc) (rt.ControlRPCResult, bool, error)
	record := func(handler dispatch, method, params string) {
		t.Helper()
		raw := json.RawMessage(params)
		out, handled, err := handler(ctx, rt.ControlRPCInbound{Method: method, Params: raw}, method, cfg)
		if err != nil || !handled {
			t.Fatalf("%s: handled=%t err=%v", method, handled, err)
		}
		if capture != nil {
			capture.record(method, raw, setupParams(t, out.Result), nil)
		}
	}
	workspace := h.handleWorkspaceSurfaceRPC
	record(workspace, methods.MethodTerminalOpen, `{"agentId":"main","cols":80,"rows":24}`)
	record(workspace, methods.MethodTerminalResize, `{"sessionId":"term_fixture","cols":100,"rows":30}`)
	record(workspace, methods.MethodTerminalInput, `{"sessionId":"term_fixture","data":"printf 'phase9-%s' marker\n"}`)
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	var seen strings.Builder
	for !strings.Contains(seen.String(), "phase9-marker") {
		select {
		case ev := <-emitter:
			if ev.name != terminal.EventData {
				t.Fatalf("unexpected PTY event %s", ev.name)
			}
			seen.WriteString(ev.payload.(terminal.DataEvent).Data)
			if capture != nil {
				capture.event(ev.name, setupParams(t, ev.payload))
			}
		case <-deadline.C:
			t.Fatal("PTY did not produce fixture marker")
		}
	}
	for _, step := range []struct{ method, params string }{
		{methods.MethodTerminalList, `{}`},
		{methods.MethodTerminalAttach, `{"sessionId":"term_fixture"}`},
		{methods.MethodTerminalText, `{"sessionId":"term_fixture"}`},
		{methods.MethodTerminalUpload, `{"sessionId":"term_fixture","name":"note.txt","contentBase64":"aGVsbG8="}`},
		{methods.MethodTerminalClose, `{"sessionId":"term_fixture"}`},
		{methods.MethodWorktreesList, `{}`},
		{methods.MethodMcpAppView, fmt.Sprintf(`{"sessionKey":"sess","viewId":%q}`, view.ViewID)},
	} {
		record(workspace, step.method, step.params)
	}
	for {
		select {
		case ev := <-emitter:
			if ev.name == terminal.EventExit {
				if capture != nil {
					capture.event(ev.name, setupParams(t, ev.payload))
				}
				goto terminalDone
			}
		case <-deadline.C:
			t.Fatal("PTY did not emit exit")
		}
	}
terminalDone:
	canvasRPC := func(ctx context.Context, in rt.ControlRPCInbound, method string, _ state.ConfigDoc) (rt.ControlRPCResult, bool, error) {
		return h.handleNodeRPC(ctx, in, method)
	}
	record(canvasRPC, methods.MethodCanvasUpdate, `{"id":"fixture","content_type":"markdown","data":"# Fixture"}`)
	record(canvasRPC, methods.MethodCanvasList, `{}`)
	record(canvasRPC, methods.MethodCanvasGet, `{"id":"fixture"}`)
	record(canvasRPC, methods.MethodCanvasDelete, `{"id":"fixture"}`)
	record(h.handleTalkRPC, methods.MethodTalkCatalog, `{}`)
	record(h.handleOpsRPC, methods.MethodTalkConfig, `{}`)
	if err := memory.WriteMemoryRecord(ctx, idx, memory.MemoryRecord{ID: "fixture-fact", Type: memory.MemoryRecordTypeFact, Scope: memory.MemoryRecordScopeSession, Text: "phase9 fixture", Source: memory.MemorySource{SessionID: "session-a", Kind: memory.MemorySourceKindManual}, CreatedAt: time.Now(), UpdatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	record(h.handleOpsRPC, methods.MethodMemorySearch, `{"query":"phase9","limit":5}`)
	record(h.handleOpsRPC, methods.MethodMemoryGet, `{"agentId":"main","reference":{"providerId":"metiq","id":"fixture-fact"}}`)
	record(h.handleOpsRPC, methods.MethodMemoryStatus, `{}`)
	record(h.handleOpsRPC, methods.MethodMemoryIntentArm, `{"agentId":"main","sessionKey":"session-a","sessionId":"session-a","id":"fixture","trigger":"fixture phrase","reminder":"fixture reminder","ttlSeconds":3600}`)
	record(h.handleOpsRPC, methods.MethodMemoryIntentCancel, `{"agentId":"main","sessionKey":"session-a","sessionId":"session-a","id":"fixture"}`)
	record(h.handleOpsRPC, methods.MethodMemoryForget, `{"agentId":"main","sessionKey":"session-a","sessionId":"session-a"}`)
	record(h.handleSessionRPC, methods.MethodSessionsFilesList, `{"sessionKey":"session-a"}`)
	record(h.handleSessionRPC, methods.MethodSessionsFilesGet, `{"sessionKey":"session-a","path":"note.txt"}`)
	// Use the real reveal handler and containment logic without opening Finder.
	oldFiles := sessionFileService
	sessionFileService = workspacepkg.NewFileService(func(context.Context, string) error { return nil })
	t.Cleanup(func() { sessionFileService = oldFiles })
	record(h.handleSessionRPC, methods.MethodSessionsFilesReveal, `{"key":"session-a"}`)
}
