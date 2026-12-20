package main

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

type cliParitySnapshot struct {
	SchemaVersion int `json:"schema_version"`
	Reference     struct {
		Revision string `json:"revision"`
	} `json:"reference"`
	Summary struct {
		OpenClawCommandCount int            `json:"openclaw_command_count"`
		StatusCounts         map[string]int `json:"status_counts"`
	} `json:"summary"`
	Groups []cliParityEntry `json:"groups"`
}

type cliParityEntry struct {
	Name            string `json:"name"`
	ReferenceSource string `json:"reference_source"`
	Status          string `json:"status"`
	MetiqCommand    string `json:"metiq_command"`
	MetiqEntry      string `json:"metiq_entry"`
	Rationale       string `json:"rationale"`
}

type cliClassificationSource struct {
	StatusValues    []string                     `json:"status_values"`
	Classifications map[string]cliClassification `json:"classifications"`
}

type cliClassification struct {
	Status       string `json:"status"`
	MetiqCommand string `json:"metiq_command"`
	MetiqEntry   string `json:"metiq_entry"`
	Rationale    string `json:"rationale"`
}

func TestCLIParityCatalogMatchesClassificationsAndRegistry(t *testing.T) {
	docsPath := filepath.Join("..", "..", "docs", "parity")
	var snap cliParitySnapshot
	readCLIParityJSON(t, filepath.Join(docsPath, "cli-parity.json"), &snap)
	if snap.SchemaVersion != 2 {
		t.Fatalf("unexpected CLI parity schema version: %d", snap.SchemaVersion)
	}
	// This is the upstream projection, not a count of Metiq commands. Local
	// additions change classifications, not the frozen command set.
	const frozenCommandCount = 72
	if snap.Summary.OpenClawCommandCount != frozenCommandCount || len(snap.Groups) != frozenCommandCount {
		t.Fatalf("CLI command summary mismatch: summary=%d groups=%d", snap.Summary.OpenClawCommandCount, len(snap.Groups))
	}

	var baseline struct {
		OpenClaw struct {
			Commit string `json:"commit"`
		} `json:"openclaw"`
	}
	readCLIParityJSON(t, filepath.Join(docsPath, "baseline.json"), &baseline)
	if baseline.OpenClaw.Commit == "" || snap.Reference.Revision != baseline.OpenClaw.Commit {
		t.Fatalf("CLI catalog revision %q does not match frozen revision %q", snap.Reference.Revision, baseline.OpenClaw.Commit)
	}
	var projected map[string][]string
	readCLIParityJSON(t, filepath.Join("..", "paritygen", "testdata", "openclaw-6462ce248-cli.json"), &projected)
	var source cliClassificationSource
	readCLIParityJSON(t, filepath.Join(docsPath, "cli-classifications.json"), &source)
	actual := map[string][]string{}
	registry := newCommandRegistry("")
	seen := map[string]struct{}{}
	statusCounts := map[string]int{}
	for _, entry := range snap.Groups {
		if _, ok := seen[entry.Name]; ok {
			t.Fatalf("duplicate CLI parity entry %q", entry.Name)
		}
		seen[entry.Name] = struct{}{}
		if !slices.Contains(source.StatusValues, entry.Status) {
			t.Fatalf("CLI entry %q has unknown status %q", entry.Name, entry.Status)
		}
		if entry.ReferenceSource != "core" && entry.ReferenceSource != "subcli" {
			t.Fatalf("CLI entry %q has invalid reference source %q", entry.Name, entry.ReferenceSource)
		}
		if entry.Status != "implemented" && entry.Rationale == "" {
			t.Fatalf("CLI entry %q requires a rationale for status %q", entry.Name, entry.Status)
		}
		actual[entry.ReferenceSource] = append(actual[entry.ReferenceSource], entry.Name)
		classification := cliClassification{entry.Status, entry.MetiqCommand, entry.MetiqEntry, entry.Rationale}
		if want, ok := source.Classifications[entry.Name]; !ok || classification != want {
			t.Fatalf("CLI entry %q classification = %+v, want %+v (present: %t)", entry.Name, classification, want, ok)
		}
		statusCounts[entry.Status]++

		target := entry.MetiqCommand
		if target == "" && entry.Status == "implemented" {
			target = entry.Name
		}
		if target != "" {
			command, ok := registry.byName[target]
			if !ok {
				t.Fatalf("CLI entry %q maps to unregistered Metiq command %q", entry.Name, target)
			}
			if _, err := command.handler(); err != nil {
				t.Fatalf("CLI entry %q maps to Metiq command %q without a loadable handler: %v", entry.Name, target, err)
			}
		}
	}
	if !maps.Equal(statusCounts, snap.Summary.StatusCounts) {
		t.Fatalf("CLI status summary drift: got=%v summary=%v", statusCounts, snap.Summary.StatusCounts)
	}
	for name := range source.Classifications {
		if _, ok := seen[name]; !ok {
			t.Fatalf("CLI classification %q has no catalog entry", name)
		}
	}
	for _, group := range []string{"core", "subcli"} {
		if len(projected[group]) == 0 || !slices.Equal(actual[group], projected[group]) {
			t.Fatalf("CLI %s projection drift: catalog=%v frozen=%v", group, actual[group], projected[group])
		}
	}
}

func readCLIParityJSON(t *testing.T, path string, out any) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if err := json.Unmarshal(raw, out); err != nil {
		t.Fatalf("decode %s: %v", path, err)
	}
}
