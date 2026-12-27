package main

import (
	"path/filepath"
	"testing"

	"metiq/internal/agent"
	"metiq/internal/memory"
	"metiq/internal/policy"
	"metiq/internal/store/state"
)

func TestMemoryGraphToolProfilesAndPolicy(t *testing.T) {
	tools := agent.NewToolRegistry()
	ids := []string{"memory_graph", "memory_link_put", "memory_link_remove"}
	registerMemoryGraphTools(tools, nil)
	catalog := func(profile string) map[string]bool {
		return agent.AllowedToolIDs(buildToolCatalogGroups(state.ConfigDoc{}, tools, nil, nil), profile)
	}
	for _, id := range ids {
		if catalog("full")[id] {
			t.Fatalf("unavailable tool advertised: %s", id)
		}
		if _, ok := tools.Descriptor(id); ok {
			t.Fatalf("unavailable tool registered: %s", id)
		}
	}
	b, err := memory.OpenSQLiteBackendWithRecoveryOptions(filepath.Join(t.TempDir(), "graph.sqlite"), memory.SQLiteRecoveryOptions{BackupEnabledSet: true})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	registerMemoryGraphTools(tools, b)
	coding, full, minimal, messaging := catalog("coding"), catalog("full"), catalog("minimal"), catalog("messaging")
	p := policy.ToolPolicy{Rules: []policy.ToolPolicyRule{{Group: "memory", Action: policy.ToolPolicyDeny}}}
	for _, id := range ids {
		if _, ok := tools.Descriptor(id); !ok || !coding[id] || !full[id] || minimal[id] || messaging[id] {
			t.Fatalf("incorrect registration/profile for %s", id)
		}
		if got := p.Evaluate(policy.ToolPolicyRequest{ToolName: id}); got.Action != policy.ToolPolicyDeny {
			t.Fatalf("%s did not match memory policy: %+v", id, got)
		}
	}
}
