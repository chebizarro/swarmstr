package mcp

import (
	"os"
	"path/filepath"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"metiq/internal/policy"
)

func TestWorkspaceServerOnlyReadsAllowlistedText(t *testing.T) {
	root := t.TempDir()
	elsewhere := t.TempDir()
	for p, text := range map[string]string{filepath.Join(root, "public.md"): "published", filepath.Join(root, "private.md"): "private", filepath.Join(elsewhere, "outside.md"): "outside"} {
		if err := os.WriteFile(p, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(elsewhere, "outside.md"), filepath.Join(root, "escape.md")); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"../outside.md", "escape.md", ".git/config"} {
		if _, err := NewWorkspaceServer(WorkspaceServerOptions{Workspace: root, Paths: []string{path}}); err == nil {
			t.Fatalf("accepted %s", path)
		}
	}
	if _, err := NewWorkspaceServer(WorkspaceServerOptions{Workspace: root, Paths: []string{"public.md"}, Policy: policy.ToolPolicy{DefaultAction: policy.ToolPolicyAsk}}); err == nil {
		t.Fatal("unattended workspace read bypassed ask policy")
	}
	server, err := NewWorkspaceServer(WorkspaceServerOptions{Workspace: root, Paths: []string{"public.md"}})
	if err != nil {
		t.Fatal(err)
	}
	serverWire, clientWire := sdk.NewInMemoryTransports()
	ss, err := server.Connect(t.Context(), serverWire, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()
	client := sdk.NewClient(&sdk.Implementation{Name: "workspace-test", Version: "1"}, nil)
	cs, err := client.Connect(t.Context(), clientWire, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	tools, err := cs.ListTools(t.Context(), nil)
	if err != nil || len(tools.Tools) != 1 || tools.Tools[0].Name != "read_file" {
		t.Fatalf("unexpected tools: %+v %v", tools, err)
	}
	resources, err := cs.ListResources(t.Context(), nil)
	if err != nil || len(resources.Resources) != 1 {
		t.Fatalf("unexpected resources: %+v %v", resources, err)
	}
	file, err := cs.ReadResource(t.Context(), &sdk.ReadResourceParams{URI: resources.Resources[0].URI})
	if err != nil || file.Contents[0].Text != "published" {
		t.Fatalf("unexpected resource: %+v %v", file, err)
	}
	for _, path := range []string{"private.md", "./public.md", "escape.md"} {
		result, err := cs.CallTool(t.Context(), &sdk.CallToolParams{Name: "read_file", Arguments: map[string]any{"path": path}})
		if err == nil && !result.IsError {
			t.Fatalf("tool read unallowlisted path %q", path)
		}
	}
}
