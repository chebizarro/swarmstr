package config

import (
	"path/filepath"
	"strings"
	"testing"

	"metiq/internal/store/state"
)

func TestMemoryTeamsValidation(t *testing.T) {
	teamList := []any{
		map[string]any{"team_id": " Red ", "agents": []string{"main", "Missing"}, "operators": []string{strings.Repeat("z", 64), strings.Repeat("f", 64)}},
		map[string]any{"team_id": "Red", "agents": []string{"main"}},
	}
	doc := state.ConfigDoc{Extra: map[string]any{"memory": map[string]any{"teams": teamList}}}
	teams, err := MemoryTeamsFromConfig(doc)
	if err == nil || teams.Allows("Red", "main", "") {
		t.Fatal("invalid config yielded usable team membership")
	}
	for _, text := range []string{`unknown agent ID "Missing"`, `operators[0]: malformed`, `operators[1]: malformed`, `duplicate team ID "Red"`} {
		if !strings.Contains(err.Error(), text) {
			t.Errorf("missing %q in %v", text, err)
		}
	}
	if errs := ValidateConfigDoc(doc); len(errs) == 0 {
		t.Fatal("semantic validation accepted invalid memory teams")
	}
}

func TestMemoryTeamsConfigLoad(t *testing.T) {
	doc, err := ParseConfigBytes([]byte("memory:\n  teams:\n    - team_id: Red\n      agents: [main]\n"), "config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "config.json")
	if err := WriteConfigFile(path, doc); err != nil {
		t.Fatal(err)
	}
	doc, err = LoadConfigFile(path)
	if err != nil {
		t.Fatal(err)
	}
	teams, err := MemoryTeamsFromConfig(doc)
	if err != nil || !teams.Allows("Red", "main", "") {
		t.Fatalf("membership did not survive load: %v", err)
	}
	for _, raw := range []string{
		`{"memory":{"teams":[{"team_id":"Red"},{"team_id":" Red "}]}}`,
		`{"extra":{"memory":{"teams":[{"team_id":"Red","agents":["missing"]}]}}}`,
		`{"memory":{"teams":null}}`,
		`{"memory":{"teams":[{"team_id":"Red","operator":["anything"]}]}}`,
	} {
		if _, err := ParseConfigBytes([]byte(raw), "config.json"); err == nil {
			t.Errorf("invalid teams loaded: %s", raw)
		}
		if _, _, err := ParseConfigRevision([]byte(raw), "config.json"); err == nil {
			t.Errorf("invalid teams revision loaded: %s", raw)
		}
	}
}
