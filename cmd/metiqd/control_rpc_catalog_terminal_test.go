package main

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"metiq/internal/gateway/methods"
	"metiq/internal/store/state"
)

func testCatalogTerminalCLI(t *testing.T) (string, string, string) {
	t.Helper()
	tmp := t.TempDir()
	root, err := filepath.EvalSymlinks(tmp)
	if err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(root, "home")
	if err := os.Mkdir(home, 0700); err != nil {
		t.Fatal(err)
	}
	cmd := filepath.Join(root, "fixture-cli")
	if err := os.WriteFile(cmd, []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	return root, home, cmd
}

func TestCatalogTerminalPlanPreservesLiteralPromptAndWorkspace(t *testing.T) {
	root, home, cmd := testCatalogTerminalCLI(t)
	t.Setenv("METIQ_WORKSPACE", root)
	t.Setenv("CATALOG_SECRET_TEST", "never")
	cfg := state.ConfigDoc{Extra: map[string]any{"gateway": map[string]any{
		"cliAgents": map[string]any{"enabled": true, "catalogs": map[string]any{"codex": map[string]any{"executable": cmd, "home": home}}},
		"terminal":  map[string]any{"enabled": true, "allowUnconfinedCatalog": true},
	}}}
	msg := "--flag; literal"
	req := methods.CatalogStartTerminalRequest{CatalogID: "codex", AgentID: "main", Cwd: root, InitialMessage: &msg}
	plan, err := resolveCatalogTerminalPlan(cfg, req)
	if err != nil || plan.Cwd != root || plan.Shell != cmd || !plan.IsolatedEnv || !reflect.DeepEqual(plan.Args, []string{"--", msg}) || strings.Contains(strings.Join(plan.Env, " "), "CATALOG_SECRET_TEST") {
		t.Fatalf("plan=%+v error=%v", plan, err)
	}
	req.Cwd = filepath.Dir(root)
	if _, err := resolveCatalogTerminalPlan(cfg, req); err == nil {
		t.Fatal("outside workspace accepted")
	}
	req.Cwd = root
	host := "node:fixture"
	req.HostID = &host
	if _, err := resolveCatalogTerminalPlan(cfg, req); err == nil {
		t.Fatal("remote target fell back to local")
	}
}
