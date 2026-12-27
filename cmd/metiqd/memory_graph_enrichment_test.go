package main

import (
	"testing"

	"metiq/internal/gateway/methods"
	"metiq/internal/gateway/protocol"
)

func TestGraphEnrichmentConfig(t *testing.T) {
	for _, tc := range []struct {
		extra   map[string]any
		enabled bool
		calls   int
		invalid bool
	}{
		{nil, true, 24, false},
		{map[string]any{"graph_model_enabled": false}, false, 24, false},
		{map[string]any{"graph_model_calls_per_hour": float64(120)}, true, 120, false},
		{map[string]any{"graph_model_calls_per_hour": 1}, true, 1, false},
		{map[string]any{"graph_model_calls_per_hour": 0}, false, 0, true},
		{map[string]any{"graph_model_calls_per_hour": 120.1}, false, 0, true},
		{map[string]any{"graph_model_enabled": "false"}, false, 0, true},
	} {
		on, n, err := graphEnrichmentConfig(tc.extra)
		if on != tc.enabled || n != tc.calls || (err != nil) != tc.invalid {
			t.Fatalf("%v: %v %d %v", tc.extra, on, n, err)
		}
	}
}

func TestMemoryEnrichmentRetryRequiresAdmin(t *testing.T) {
	f := startGraphDaemon(t, "sqlite", 1<<20)
	agentID := "main"
	req := methods.MemoryEnrichmentRetryRequest{VersionID: "unknown", AgentID: &agentID}
	denied := f.dial(protocol.MethodScopeOperatorRead).call(methods.MethodMemoryEnrichmentRetry, req)
	if denied.Error == nil {
		t.Fatal("read-scope operator could retry enrichment")
	}
	admitted := graphPayload[methods.MemoryEnrichmentRetryResult](t, f.dial(protocol.MethodScopeOperatorAdmin).call(methods.MethodMemoryEnrichmentRetry, req))
	if admitted.Requeued {
		t.Fatal("missing version was requeued")
	}
}
