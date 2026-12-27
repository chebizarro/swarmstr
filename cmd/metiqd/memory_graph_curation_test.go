package main

import (
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"metiq/internal/gateway/methods"
	"metiq/internal/memory"
	nostruntime "metiq/internal/nostr/runtime"
	"metiq/internal/store/state"
)

func TestGraphCurationConfig(t *testing.T) {
	for _, tc := range []struct {
		name          string
		extra         map[string]any
		want, invalid bool
	}{
		{"absent", nil, true, false},
		{"empty", map[string]any{"curation": map[string]any{}}, true, false},
		{"enabled", map[string]any{"curation": map[string]any{"enabled": true}}, true, false},
		{"disabled", map[string]any{"curation": map[string]any{"enabled": false}}, false, false},
		{"invalid switch", map[string]any{"curation": map[string]any{"enabled": "false"}}, false, true},
		{"invalid object", map[string]any{"curation": false}, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			enabled, err := graphCurationConfig(tc.extra)
			if enabled != tc.want || (err != nil) != tc.invalid {
				t.Fatalf("curation enabled=%t err=%v", enabled, err)
			}
		})
	}
}

func TestDoctorMemoryStatusReportsDisabledCuration(t *testing.T) {
	dir := t.TempDir()
	idx, err := memory.OpenIndex(filepath.Join(dir, "index.json"))
	if err != nil {
		t.Fatal(err)
	}
	store, backend, err := memory.OpenAuthorityStore(t.Context(), idx, "sqlite", filepath.Join(dir, "memory.sqlite"), "", memory.SQLiteRecoveryOptions{BackupEnabledSet: true, CurationDisabled: true})
	if err != nil {
		t.Fatal(err)
	}
	defer backend.Close()
	res, err := handleControlRPCRequest(t.Context(), nostruntime.ControlRPCInbound{
		FromPubKey: "caller",
		Method:     methods.MethodDoctorMemoryStatus,
		Params:     json.RawMessage(`{}`),
	}, nil, nil, nil, nil, nil, nil, nil, nil, store, newRuntimeConfigStore(state.ConfigDoc{}), nil, nil, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	wire, err := json.Marshal(res.Result)
	if err != nil {
		t.Fatal(err)
	}
	var payload struct {
		Graph struct {
			Curation struct {
				Disabled bool `json:"disabled"`
			} `json:"curation"`
		} `json:"graph"`
	}
	if err := json.Unmarshal(wire, &payload); err != nil || !payload.Graph.Curation.Disabled {
		t.Fatalf("expected disabled curation in doctor response: %s (%v)", wire, err)
	}
}
