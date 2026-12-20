package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestMCPServeStdioChild(t *testing.T) {
	workspace := os.Getenv("METIQ_TEST_W3_SKILLS_MCP_WORKSPACE")
	if workspace == "" {
		return
	}
	if err := runMCP([]string{"serve", "--stdio", "--workspace", workspace, "--allow", "readme.md"}); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

func TestMCPServeStdio(t *testing.T) {
	workspace := t.TempDir()
	if err := os.WriteFile(filepath.Join(workspace, "readme.md"), []byte("stdio text"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestMCPServeStdioChild$")
	cmd.Env = append(os.Environ(), "METIQ_TEST_W3_SKILLS_MCP_WORKSPACE="+workspace)
	cmd.Stderr = io.Discard
	client := sdk.NewClient(&sdk.Implementation{Name: "stdio-test", Version: "1"}, nil)
	cs, err := client.Connect(ctx, &sdk.CommandTransport{Command: cmd}, nil)
	if err != nil {
		t.Fatal(err)
	}
	result, callErr := cs.CallTool(ctx, &sdk.CallToolParams{Name: "read_file", Arguments: map[string]any{"path": "readme.md"}})
	closeErr := cs.Close()
	if callErr != nil || result.IsError || result.Content[0].(*sdk.TextContent).Text != "stdio text" {
		t.Fatalf("stdio read failed: %+v %v", result, callErr)
	}
	if closeErr != nil || cmd.ProcessState == nil || !cmd.ProcessState.Success() {
		t.Fatalf("stdio child shutdown: %v %v", closeErr, cmd.ProcessState)
	}
}
