package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestParseDescriptorArraySupportsTupleRows(t *testing.T) {
	raw := []byte(`
const CORE_GATEWAY_METHOD_SPECS = [
  ["health", "health", "operator.read", "<=2026.7"],
  [
    "models.authLogout",
    "models-auth-status",
    "operator.admin",
    "<=2026.7",
    { controlPlaneWrite: true },
  ],
  ["connect", "connect", "operator.admin", "<=2026.7", { advertise: false }],
] as const satisfies readonly CoreGatewayMethodSpecRow[];
`)

	got, err := parseDescriptorArray(raw, "const CORE_GATEWAY_METHOD_SPECS", true)
	if err != nil {
		t.Fatal(err)
	}
	want := []descriptor{
		{Name: "health", Advertised: true},
		{Name: "models.authLogout", Advertised: true},
		{Name: "connect", Advertised: false},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d descriptors, want %d: %#v", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("descriptor %d = %#v, want %#v", i, got[i], want[i])
		}
	}
}

func TestParseDescriptorArrayStillSupportsObjectRows(t *testing.T) {
	raw := []byte(`
const coreCliCommandCatalog = defineCommandDescriptorCatalog([
  { name: "gateway", description: "Gateway" },
  { name: "status", description: "Status" },
] as const);
`)

	got, err := parseDescriptorArray(raw, "const coreCliCommandCatalog", false)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Name != "gateway" || got[1].Name != "status" {
		t.Fatalf("unexpected descriptors: %#v", got)
	}
}

func TestPreserveGatewayNotesUsesExplicitTriageOverride(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gateway-method-parity.json")
	previous := gatewaySnapshot{Entries: []gatewayEntry{
		{Method: "health", Notes: "curated snapshot note"},
		{Method: "status", Notes: "old note"},
		{Method: "logs.tail"},
	}}
	raw, err := marshalJSON(previous)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}

	triage := triageConfig{MethodNotes: map[string]string{"status": "explicit triage note"}}
	if _, err := preserveGatewayMetadata(path, &triage); err != nil {
		t.Fatal(err)
	}
	if got := triage.MethodNotes["health"]; got != "curated snapshot note" {
		t.Fatalf("preserved note = %q", got)
	}
	if got := triage.MethodNotes["status"]; got != "explicit triage note" {
		t.Fatalf("explicit note overwritten: %q", got)
	}
	if _, ok := triage.MethodNotes["logs.tail"]; ok {
		t.Fatal("empty snapshot note should not create a triage note")
	}
}

func TestMarshalGatewaySnapshotKeepsExtensionBytes(t *testing.T) {
	for _, extensions := range []json.RawMessage{nil, json.RawMessage(`[{"method":"native.example", "notes":"a < b"}]`)} {
		raw, err := marshalGatewaySnapshot(gatewaySnapshot{}, extensions)
		if err != nil {
			t.Fatal(err)
		}
		var got struct {
			MetiqExtensions json.RawMessage `json:"metiq_extensions"`
		}
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got.MetiqExtensions, extensions) {
			t.Errorf("metiq_extensions = %q, want %q", got.MetiqExtensions, extensions)
		}
	}
}

func TestGatewayTriageMethodOverride(t *testing.T) {
	descriptors := []descriptor{{"sessions.fixtureDeferred", true}, {"chat.inject", false}, {"sessions.list", true}}
	cfg := triageConfig{
		CategoryValues:   []string{"implement", "defer", "accepted-deviation"},
		Groups:           []triageGroup{{ID: "sessions", Prefixes: []string{"sessions"}, Category: "implement", Rationale: "catalog"}},
		MethodCategories: map[string]string{"sessions.fixtureDeferred": "defer", "chat.inject": "accepted-deviation"},
		MethodNotes:      map[string]string{"sessions.fixtureDeferred": "no multi-session transaction", "chat.inject": "bypasses ingress"},
	}
	snapshot, _, err := buildGatewaySnapshot(descriptors, sourceMetadata{}, "", cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Entries) != 2 || snapshot.Entries[0].Triage != "defer" || snapshot.Entries[0].Status != "missing" || snapshot.Entries[1].Triage != "implement" {
		t.Fatalf("unexpected snapshot entries: %+v", snapshot.Entries)
	}
	cfg.MethodCategories["sessions.list"] = "defer"
	cfg.MethodNotes["sessions.list"] = "fixture"
	if _, _, err := buildGatewaySnapshot(descriptors, sourceMetadata{}, "", cfg); err == nil {
		t.Fatal("advertised method accepted a defer override")
	}
}

func TestDescriptorScannerIgnoresNestedAndQuotedNames(t *testing.T) {
	raw := []byte(`
// const rows = [{ name: "fake" }];
const rows = [
  { name: 'real', description: "escaped \" ] as const", nested: {name: "ignore", advertise: false} },
  /* nested ] as const */ { name: "hidden", advertise: false, note: 'it\'s hidden' },
];
`)
	got, err := parseDescriptorArray(raw, "const rows", true)
	if err != nil {
		t.Fatal(err)
	}
	want := []descriptor{{"real", true}, {"hidden", false}}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestScannerRejectsUnsupportedRows(t *testing.T) {
	for _, code := range []string{
		`const rows = [{name: "a"}, ...other];`,
		`const rows = [{name: "a", ...other}];`,
		`const rows = [{name: getName()}];`,
		`const rows = [{name: "a"}, {name: "a"}];`,
		`const rows = [{name: "a", advertise: condition()}];`,
		`const rows = [{name: "a", [getKey()]: false}];`,
		`const rows = [{name: "a"}].map(project);`,
		`const rows = [{name: "a"}]; const rows = [{name: "b"}];`,
		`const rows = [{name: "a"} /* unfinished`,
	} {
		if _, err := parseDescriptorArray([]byte(code), "const rows", true); err == nil {
			t.Errorf("accepted %s", code)
		}
	}
}

func TestGatewayPolicyStaticSpread(t *testing.T) {
	options, err := scan([]byte(`const HIDDEN = { advertise: false } as const;
const OTHER = { lifetime: "observation" } as const;
const HIDDEN_OTHER = { ...HIDDEN, ...OTHER } as const;`))
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct{ in, want string }{
		{"HIDDEN_OTHER", "false"},
		{"{ ...HIDDEN, advertise: true }", "true"},
		{"{ advertise: true, ...HIDDEN }", "false"},
		{"{ ...unknown }", "error"},
		{"{ ...makePolicy() }", "error"},
	} {
		tokens, _ := scan([]byte(test.in))
		got, err := advertise(tokens, options, 0)
		if err != nil {
			got = "error"
		}
		if got != test.want {
			t.Errorf("%s: got %q, want %q", test.in, got, test.want)
		}
	}
}

func TestOpenClawPinnedProjection(t *testing.T) {
	root := os.Getenv("OPENCLAW_ROOT")
	if root == "" {
		t.Skip("set OPENCLAW_ROOT to the frozen reference checkout")
	}
	src, err := resolveSource(root, "6462ce248aba93d1c858816d05a02969c28e2b1c")
	if err != nil {
		t.Fatal(err)
	}
	core, sub, _, err := src.cli()
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]string{}
	if err := readJSON("testdata/openclaw-6462ce248-cli.json", &want); err != nil {
		t.Fatal(err)
	}
	for key, rows := range map[string][]descriptor{"core": core, "subcli": sub} {
		names := make([]string, 0, len(rows))
		for _, row := range rows {
			names = append(names, row.Name)
		}
		if !slices.Equal(names, want[key]) {
			t.Errorf("%s = %v, want %v", key, names, want[key])
		}
	}
	gateway, _, err := src.gateway()
	if err != nil {
		t.Fatal(err)
	}
	hidden := 0
	for _, row := range gateway {
		if !row.Advertised {
			hidden++
		}
	}
	if len(gateway) != 589 || hidden != 27 {
		t.Errorf("gateway total/hidden = %d/%d, want 589/27", len(gateway), hidden)
	}
}

func TestRefreshPreservesMetiqExtensions(t *testing.T) {
	root := os.Getenv("OPENCLAW_ROOT")
	if root == "" {
		t.Skip("set OPENCLAW_ROOT to the frozen reference checkout")
	}

	repoRoot := filepath.Join("..", "..")
	const snapshot = "docs/parity/gateway-method-parity.json"
	var previous struct {
		Source          sourceMetadata  `json:"source"`
		MetiqExtensions json.RawMessage `json:"metiq_extensions"`
	}
	if err := readJSON(filepath.Join(repoRoot, snapshot), &previous); err != nil {
		t.Fatal(err)
	}
	if len(previous.MetiqExtensions) == 0 {
		t.Fatal("committed snapshot is missing metiq_extensions")
	}

	files, err := generate(repoRoot, root, previous.Source.Revision, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		if file.Path != filepath.Join(repoRoot, snapshot) {
			continue
		}
		var refreshed struct {
			MetiqExtensions json.RawMessage `json:"metiq_extensions"`
		}
		if err := json.Unmarshal(file.Data, &refreshed); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(refreshed.MetiqExtensions, previous.MetiqExtensions) {
			t.Fatal("refresh changed metiq_extensions")
		}
		return
	}
	t.Fatal("refresh did not generate a gateway snapshot")
}

func TestPinnedRefreshMatchesCommittedParity(t *testing.T) {
	root := os.Getenv("OPENCLAW_ROOT")
	if root == "" {
		t.Skip("set OPENCLAW_ROOT to the frozen reference checkout")
	}

	repoRoot := filepath.Join("..", "..")
	files, err := generate(repoRoot, root, "6462ce248aba93d1c858816d05a02969c28e2b1c", false)
	if err != nil {
		t.Fatal(err)
	}
	outputs := make(map[string][]byte, len(files))
	for _, file := range files {
		outputs[file.Path] = file.Data
	}
	for _, path := range []string{
		"docs/parity/gateway-method-parity.json",
		"docs/parity/cli-parity.json",
		"cmd/metiqd/testdata/parity/core_method_surface_deviations.json",
	} {
		t.Run(path, func(t *testing.T) {
			fullPath := filepath.Join(repoRoot, path)
			refreshed, ok := outputs[fullPath]
			if !ok {
				t.Fatal("refresh did not generate this file")
			}
			committed, err := os.ReadFile(fullPath)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(refreshed, committed) {
				t.Fatal("pinned refresh changed the committed bytes")
			}
		})
	}
}

func TestRevisionReaderIgnoresWorktreeAndMovingHead(t *testing.T) {
	root := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		if _, err := gitOutput(root, args...); err != nil {
			t.Fatal(err)
		}
	}
	git("init", "-q")
	write := func(value string) {
		t.Helper()
		path := filepath.Join(root, gatewayDescriptorPath)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(value), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(`const CORE_GATEWAY_METHOD_SPECS = [{name:"pinned"}];`)
	git("add", ".")
	git("-c", "user.name=test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "first")
	src, err := resolveSource(root, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	write(`const CORE_GATEWAY_METHOD_SPECS = [{name:"new"}];`)
	git("add", ".")
	git("-c", "user.name=test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "second")
	write("invalid dirty descriptor")
	got, _, err := src.gateway()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, []descriptor{{"pinned", true}}) {
		t.Fatalf("got %v", got)
	}
}

func TestOutputStagingFailureDoesNotReplaceEarlierOutput(t *testing.T) {
	root := t.TempDir()
	first := filepath.Join(root, "first")
	if err := os.WriteFile(first, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	err := replaceOutputs([]outputFile{{first, []byte("new")}, {filepath.Join(root, "missing", "next"), []byte("new")}})
	if err == nil {
		t.Fatal("expected staging error")
	}
	got, err := os.ReadFile(first)
	if err != nil || string(got) != "old" {
		t.Fatalf("first output changed: %q, %v", got, err)
	}
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) != 1 {
		t.Fatalf("staging cleanup: %v, %v", entries, err)
	}
}
