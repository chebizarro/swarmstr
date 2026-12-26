package workspace

import (
	"reflect"
	"testing"

	"metiq/internal/store/state"
)

func TestConfiguredMemoryWorkspaces(t *testing.T) {
	t.Setenv("METIQ_WORKSPACE", "/shared")
	cfg := state.ConfigDoc{Agents: state.AgentsConfig{
		{ID: "main"}, {ID: "Other"}, {ID: "Build", WorkspaceDir: "/explicit"}, {ID: "Test", WorkspaceDir: "/explicit"},
	}}
	want := []ConfiguredMemoryWorkspace{{Path: "/shared"}, {AgentID: "Build", Path: "/explicit"}, {AgentID: "Test", Path: "/explicit"}}
	if got := ConfiguredMemoryWorkspaces(cfg); !reflect.DeepEqual(got, want) {
		t.Fatalf("workspaces = %+v; want %+v", got, want)
	}
	if got := ConfiguredMemoryWorkspaceForAgent(cfg, "Other"); got != want[0] {
		t.Fatalf("shared slot = %+v", got)
	}
	if got := ConfiguredMemoryWorkspaceForAgent(cfg, "Build"); got != want[1] {
		t.Fatalf("explicit slot = %+v", got)
	}
}
