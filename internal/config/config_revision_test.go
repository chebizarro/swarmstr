package config

import (
	"bytes"
	"errors"
	"metiq/internal/store/state"
	"os"
	"path/filepath"
	"testing"
)

type faultConfigTemp struct {
	*os.File
	writeErr, syncErr error
}

func (f faultConfigTemp) Write(p []byte) (int, error) {
	if f.writeErr != nil {
		return 0, f.writeErr
	}
	return f.File.Write(p)
}
func (f faultConfigTemp) Sync() error {
	if f.syncErr != nil {
		return f.syncErr
	}
	return f.File.Sync()
}

func TestConfigRevisionCommitFailuresPreserveExactBytes(t *testing.T) {
	for _, stage := range []string{"create", "write", "fsync", "rename"} {
		t.Run(stage, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.json")
			initial := []byte(`{"providers":{"openai":{"api_key":"test-secret"}}}`)
			if err := os.WriteFile(path, initial, 0600); err != nil {
				t.Fatal(err)
			}
			fault := errors.New(stage)
			create := func(dir, pattern string) (configTempFile, error) {
				if stage == "create" {
					return nil, fault
				}
				f, err := os.CreateTemp(dir, pattern)
				if err != nil {
					return nil, err
				}
				temp := faultConfigTemp{File: f}
				if stage == "write" {
					temp.writeErr = fault
				}
				if stage == "fsync" {
					temp.syncErr = fault
				}
				return temp, nil
			}
			replace := func(from, to string) error {
				if stage == "rename" {
					return fault
				}
				return ReplaceSyncedFile(from, to)
			}
			err := writeConfigFileWith(path, map[string]any{"version": 2}, create, replace)
			if !errors.Is(err, fault) {
				t.Fatalf("commit: %v", err)
			}
			got, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(got, initial) {
				t.Fatalf("failed commit changed bytes: %v", err)
			}
			rows, err := os.ReadDir(filepath.Dir(path))
			if err != nil || len(rows) != 1 {
				t.Fatalf("temporary commit residue: %v %v", rows, err)
			}
		})
	}
}

func TestConfigRevisionReopensTypedPermissions(t *testing.T) {
	doc := state.ConfigDoc{Version: 42, Permissions: state.PermissionsConfig{
		Agents: map[string]state.AgentPermissions{"build": {AllowedTools: []string{"read"}, AllowCategories: []string{"filesystem"}}},
	}}
	for _, ext := range []string{".json", ".yaml"} {
		path := filepath.Join(t.TempDir(), "config"+ext)
		meta := Projection{Revision: "local-revision", Hash: doc.Hash(), State: "pending"}
		if err := WriteConfigRevision(path, doc, meta); err != nil {
			t.Fatal(err)
		}
		reopened, got, err := LoadConfigRevision(path)
		if err != nil || got != meta || reopened.Hash() != doc.Hash() {
			t.Fatalf("reload %s: %v", ext, err)
		}
	}
}
