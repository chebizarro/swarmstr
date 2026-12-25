package contract

import (
	"bufio"
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"metiq/internal/gateway/protocol"
)

const repoRoot = "../../../.."

func TestDesktopFeatureRegistryMatchesDescriptors(t *testing.T) {
	out, err := Outputs(repoRoot)
	if err != nil {
		t.Fatal(err)
	}
	for path, want := range out {
		t.Run(path, func(t *testing.T) {
			got, err := os.ReadFile(filepath.Join(repoRoot, path))
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, want) {
				t.Fatal("generated file is stale: run go run ./internal/gateway/protocol/contract/cmd/desktop-features from the repository root")
			}
		})
	}
}

func TestDesktopPhase9CaptureInventory(t *testing.T) {
	dir := filepath.Join(repoRoot, desktopSchemaDir, "traces", "desktop-w9.1")
	seen := map[string]bool{}
	for _, name := range []string{"handlers.jsonl", "talk-handlers.jsonl", "worktree-handlers.jsonl", "mcp-handlers.jsonl", "board-handlers.jsonl", "preview-handlers.jsonl"} {
		readCaptureSuccess(t, filepath.Join(dir, name), seen)
	}
	for _, method := range []string{
		"terminal.open", "terminal.input", "terminal.resize", "terminal.attach", "terminal.list", "terminal.upload", "terminal.close",
		"talk.config", "talk.catalog", "talk.speak", "talk.session.create", "talk.session.startTurn", "talk.session.appendAudio", "talk.session.endTurn", "talk.session.cancelOutput", "talk.session.close", "wake",
		"worktrees.branches", "worktrees.create", "worktrees.list", "worktrees.remove", "worktrees.restore", "worktrees.gc",
		"canvas.get", "canvas.list", "canvas.update", "canvas.delete",
		"mcp.app.view", "mcp.app.listTools", "mcp.app.listResources", "mcp.app.listResourceTemplates", "mcp.app.readResource", "mcp.app.callTool", "mcp.app.updateModelContext",
		"board.prompt.authorize", "board.data.read", "board.action", "board.event",
		"memory.search", "memory.get", "memory.status", "memory.intents.arm", "memory.intents.cancel", "memory.forget",
		"sessions.files.list", "sessions.files.get", "sessions.files.reveal", "sessions.files.preview", "sessions.files.preview.release",
	} {
		if !seen[method] {
			t.Errorf("missing handler capture for %s", method)
		}
	}
}

func TestDesktopBaselineHasSuccessfulRPCs(t *testing.T) {
	tables, err := loadTables(repoRoot)
	if err != nil {
		t.Fatal(err)
	}
	for _, revision := range []string{"previous", "current"} {
		t.Run(revision, func(t *testing.T) {
			dir := filepath.Join(repoRoot, desktopSchemaDir, "traces", "desktop-w1.1", revision)
			files, err := filepath.Glob(filepath.Join(dir, "*.jsonl"))
			if err != nil || len(files) == 0 {
				t.Fatalf("no captures: %v", err)
			}
			success := map[string]bool{}
			for _, path := range files {
				readCaptureSuccess(t, path, success)
			}
			if revision == "current" {
				for _, method := range []string{"mcp.auth.start", "mcp.auth.refresh", "sessions.messages.subscribe"} {
					if !success[method] {
						t.Errorf("no successful current capture for %s", method)
					}
				}
			}
			for _, feature := range tables.Features {
				if feature.Status != "baseline" {
					continue
				}
				for _, method := range feature.Methods {
					if !success[method] {
						t.Errorf("%s: no successful capture for baseline method %s", feature.ID, method)
					}
				}
			}
		})
	}
}

func readCaptureSuccess(t *testing.T, path string, success map[string]bool) {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	ids := map[string]string{}
	scan := bufio.NewScanner(f)
	scan.Buffer(make([]byte, 4096), 2<<20)
	for scan.Scan() {
		var step struct {
			Op, ID, Method, Error string
			Payload               json.RawMessage
		}
		if err := json.Unmarshal(scan.Bytes(), &step); err != nil {
			t.Fatal(err)
		}
		switch step.Op {
		case "expect":
			ids[step.ID] = step.Method
		case "reply":
			if method := ids[step.ID]; method != "" && step.Error == "" && len(step.Payload) > 0 {
				success[method] = true
			}
			delete(ids, step.ID)
		}
	}
	if err := scan.Err(); err != nil {
		t.Fatal(err)
	}
}

func TestDesktopRepresentativeBindings(t *testing.T) {
	tables, err := loadTables(repoRoot)
	if err != nil {
		t.Fatal(err)
	}
	methods := map[string]methodRow{}
	for _, m := range tables.Methods {
		methods[m.Name] = m
	}
	if got := methods["chat.history"]; got.Scope != protocol.MethodScopeOperatorRead || got.RequestDef != "ChatHistory" || got.ResultDef != "HistoryResult" || !got.ParamsRequired {
		t.Fatalf("history binding: %+v", got)
	}
	if got := methods["config.desktopSetCredential"]; got.Scope != protocol.MethodScopeOperatorAdmin || got.RequestDef != "DesktopSetCredentialParams" || got.ResultDef != "DesktopConfigPatchResult" || !got.ParamsRequired {
		t.Fatalf("desktop credential binding: %+v", got)
	}
	if got := methods["config.desktopPatch"]; got.Scope != protocol.MethodScopeOperatorAdmin || got.RequestDef != "DesktopConfigPatchParams" || got.ResultDef != "DesktopConfigPatchResult" || !got.ParamsRequired {
		t.Fatalf("desktop config patch binding: %+v", got)
	}
	for name, result := range map[string]string{"config.desktopGet": "DesktopConfigGetResult", "config.desktopSchema": "DesktopConfigSchemaResult"} {
		if got := methods[name]; got.Scope != protocol.MethodScopeOperatorRead || got.RequestDef != "DesktopConfigReadParams" || got.ResultDef != result || got.ParamsRequired {
			t.Fatalf("desktop config read binding: %+v", got)
		}
	}
	if got := methods["diagnostics.doctor"]; got.Registration != "core" || got.Scope != protocol.MethodScopeOperatorAdmin || got.RequestDef != "DiagnosticsDoctorParams" || got.ResultDef != "DiagnosticsDoctorResult" || got.ParamsRequired {
		t.Fatalf("doctor binding: %+v", got)
	}
	for _, name := range tables.PlannedMethods {
		if got := methods[name]; got.Registration != "planned" || got.Scope != "" {
			t.Fatalf("planned binding: %+v", got)
		}
	}
}

func TestDesktopManifestRejectsInvalidReferences(t *testing.T) {
	schema, err := os.ReadFile(filepath.Join(repoRoot, desktopSchemaDir, "gateway.schema.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, want string
		edit       func(*tables)
	}{
		{"unknown-method", "not in the daemon registry", func(t *tables) { t.Features[0].Methods = []string{"desktop.fake"} }},
		{"unknown-event", "not in the daemon catalog", func(t *tables) { t.Features[0].Events = []string{"desktop.fake"} }},
		{"unknown-result", "unknown gateway schema definition", func(t *tables) { t.ResultDefs["chat.history"] = "Missing" }},
		{"planned-build", "invalid disabled build gate", func(t *tables) {
			t.PlannedMethods = append(t.PlannedMethods, "desktop.future")
			t.Features = append(t.Features, feature{
				ID: "future-feature", Route: t.Routes[0], Methods: []string{"desktop.future"}, Events: []string{},
				Status: "planned", GrantPredicate: "operator", OfflineMode: "online", MinimumDaemonBuild: &t.PriorBaseline,
				PlatformExceptions: map[string]string{},
			})
		}},
		{"identifier-collision", "identifier collision", func(t *tables) { t.Routes = append(t.Routes, "bad.route", "bad-route") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input, err := loadTables(repoRoot)
			if err != nil {
				t.Fatal(err)
			}
			candidate := tables{manifest: input.manifest}
			tc.edit(&candidate)
			err = populateTables(&candidate, schema)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
		})
	}
}
